package plugins

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	maxManifestBytes = 256 * 1024
	maxSkillBytes    = 256 * 1024
)

var (
	// SemVer 2.0.0 strict grammar (no leading "v", no leading zeros on numeric identifiers).
	semverPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*)?(?:\+[0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*)?$`)

	// Agent Plugins 1.1.0 / 1.0.0 portable plugin name grammar.
	pluginNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$`)

	// Local identifiers for doro private commands and sidebar views.
	localIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

	// Standard top-level plugin.json keys by specification version.
	knownTopLevel100 = map[string]bool{
		"$schema":     true,
		"name":        true,
		"version":     true,
		"description": true,
		"author":      true,
		"homepage":    true,
		"repository":  true,
		"license":     true,
		"keywords":    true,
		"extensions":  true,
	}
	knownTopLevel110 = map[string]bool{
		"$schema":           true,
		"name":              true,
		"displayName":       true,
		"version":           true,
		"description":       true,
		"author":            true,
		"homepage":          true,
		"repository":        true,
		"license":           true,
		"privacyPolicyUrl":  true,
		"termsOfServiceUrl": true,
		"keywords":          true,
		"extensions":        true,
	}

	knownHookEvents = map[string]bool{
		"SessionStart":     true,
		"UserPromptSubmit": true,
		"Stop":             true,
		"PreToolUse":       true,
		"PostToolUse":      true,
	}
)

// SourceRoot defines one directory scanned for Agent Plugin packages.
type SourceRoot struct {
	Label string
	Dir   string
}

// DiscoveryResult contains all plugins discovered across roots plus top-level diagnostics.
// One invalid plugin never aborts loading other valid plugins.
type DiscoveryResult struct {
	Plugins     []*Plugin
	Diagnostics []Diagnostic
}

// Discover scans multiple filesystem roots and optional preloaded (e.g. bundled) plugins.
// Duplicate plugin IDs are isolated: the first valid plugin wins and later duplicates
// are marked invalid with a duplicate_plugin_id diagnostic.
func Discover(preloaded []*Plugin, roots ...SourceRoot) DiscoveryResult {
	var out DiscoveryResult
	seen := map[string]string{}

	add := func(p *Plugin) {
		if p == nil {
			return
		}
		if p.Valid && p.ID != "" {
			if first, dup := seen[p.ID]; dup {
				p.Valid = false
				p.Diagnostics = append(p.Diagnostics, Diagnostic{
					PluginID: p.ID,
					Source:   p.Source,
					Code:     "duplicate_plugin_id",
					Severity: SeverityError,
					Field:    "name",
					Message:  fmt.Sprintf("duplicate plugin id %q (already loaded from %s)", p.ID, first),
				})
			} else {
				seen[p.ID] = p.Source
			}
		}
		out.Plugins = append(out.Plugins, p)
		out.Diagnostics = append(out.Diagnostics, p.Diagnostics...)
	}

	for _, p := range preloaded {
		add(p)
	}

	for _, root := range roots {
		if strings.TrimSpace(root.Dir) == "" {
			continue
		}
		entries, err := os.ReadDir(root.Dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				out.Diagnostics = append(out.Diagnostics, Diagnostic{
					Source:   root.Dir,
					Code:     "root_read_error",
					Severity: SeverityWarning,
					Message:  fmt.Sprintf("unable to read plugin root %s: %v", root.Dir, err),
				})
			}
			continue
		}
		slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			candidate := filepath.Join(root.Dir, entry.Name())
			info, err := os.Stat(candidate)
			if err != nil || !info.IsDir() {
				continue
			}
			if _, err := os.Lstat(filepath.Join(candidate, "plugin.json")); err != nil {
				continue
			}
			source := candidate
			if root.Label != "" {
				source = root.Label + ":" + entry.Name()
			}
			add(LoadDir(candidate, source))
		}
	}

	return out
}

// LoadDir loads and validates a single Agent Plugin package from a filesystem directory.
// It performs pure read-only inspection and never executes code or elevates privileges.
func LoadDir(dir, source string) *Plugin {
	if source == "" {
		source = dir
	}
	p := &Plugin{Source: source, RootDir: dir}
	realRoot, err := ResolvePluginRoot(dir)
	if err != nil {
		p.addErr("invalid_root", "", fmt.Sprintf("invalid plugin directory: %v", err))
		return p
	}
	p.RootDir = realRoot

	// §4.1: If plugin.json does not resolve within the plugin root, reject the entire plugin.
	manifestPath, err := ContainExistingFile(realRoot, "plugin.json")
	if err != nil {
		code := "manifest_missing"
		if errors.Is(err, ErrPathOutsideRoot) {
			code = "path_traversal"
		}
		p.addErr(code, "plugin.json", fmt.Sprintf("plugin.json failed containment check: %v", err))
		return p
	}
	data, err := readLimitedFile(manifestPath, maxManifestBytes)
	if err != nil {
		p.addErr("manifest_read_error", "plugin.json", fmt.Sprintf("failed reading plugin.json: %v", err))
		return p
	}
	parseAndValidateManifest(p, data, realRoot, nil)
	if !p.Valid {
		return p
	}
	inspectDirCapabilities(p, realRoot)
	return p
}

// LoadFS loads and validates a single Agent Plugin package from a read-only fs.FS (e.g. embedded sample).
func LoadFS(fsys fs.FS, subdir, source string, bundled bool) *Plugin {
	p := &Plugin{Source: source, Bundled: bundled}
	sub, err := fs.Sub(fsys, subdir)
	if err != nil {
		p.addErr("invalid_root", "", fmt.Sprintf("invalid embedded plugin root: %v", err))
		return p
	}
	data, err := readLimitedFS(sub, "plugin.json", maxManifestBytes)
	if err != nil {
		p.addErr("manifest_read_error", "plugin.json", fmt.Sprintf("failed reading plugin.json: %v", err))
		return p
	}
	parseAndValidateManifest(p, data, "", sub)
	if !p.Valid {
		return p
	}
	inspectFSCapabilities(p, sub)
	return p
}

func (p *Plugin) addErr(code, field, msg string) {
	p.Valid = false
	p.Diagnostics = append(p.Diagnostics, Diagnostic{
		PluginID: p.ID,
		Source:   p.Source,
		Code:     code,
		Severity: SeverityError,
		Field:    field,
		Message:  msg,
	})
}

func (p *Plugin) addWarn(code, field, msg string) {
	p.Diagnostics = append(p.Diagnostics, Diagnostic{
		PluginID: p.ID,
		Source:   p.Source,
		Code:     code,
		Severity: SeverityWarning,
		Field:    field,
		Message:  msg,
	})
}

func decodeNonNullString(raw json.RawMessage) (string, bool) {
	if isJSONNull(raw) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func parseAndValidateManifest(p *Plugin, data []byte, rootDir string, fsys fs.FS) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		p.addErr("invalid_json", "plugin.json", fmt.Sprintf("plugin.json is not a valid JSON object: %v", err))
		return
	}

	p.Valid = true

	// 1. Validate required $schema and determine specification version.
	schemaRaw, ok := raw["$schema"]
	if !ok {
		p.addErr("missing_required_field", "$schema", "missing required $schema field")
	} else if schema, ok := decodeNonNullString(schemaRaw); !ok {
		p.addErr("invalid_field_type", "$schema", "$schema must be a string")
	} else {
		p.Manifest.Schema = schema
		switch schema {
		case PluginSchema110:
			p.Manifest.SpecVersion = SpecVersion110
		case PluginSchema100:
			p.Manifest.SpecVersion = SpecVersion100
		default:
			p.addErr("unsupported_schema_version", "$schema", fmt.Sprintf("unsupported Agent Plugins schema %q (expected 1.0.0 or 1.1.0)", schema))
		}
	}

	// 2. Validate required name.
	nameRaw, ok := raw["name"]
	if !ok {
		p.addErr("missing_required_field", "name", "missing required name field")
	} else if name, ok := decodeNonNullString(nameRaw); !ok {
		p.addErr("invalid_field_type", "name", "name must be a string")
	} else if !ValidPluginName(name) {
		p.addErr("invalid_plugin_name", "name", fmt.Sprintf("invalid plugin name %q (must be 1..64 lowercase alphanumeric with single '-' or '.')", name))
	} else {
		p.Manifest.Name = name
		p.ID = name
	}

	// 3. Report and ignore unrecognized top-level properties per Agent Plugins 1.1.0 schema $comment.
	known := knownTopLevel110
	if p.Manifest.SpecVersion == SpecVersion100 {
		known = knownTopLevel100
	}
	var unknownTop []string
	for key := range raw {
		if !known[key] {
			unknownTop = append(unknownTop, key)
		}
	}
	slices.Sort(unknownTop)
	if len(unknownTop) > 0 {
		p.Manifest.UnknownTopLevel = unknownTop
		for _, key := range unknownTop {
			p.addWarn("unknown_top_level_property", key, fmt.Sprintf("unrecognized top-level property %q ignored per Agent Plugins specification", key))
		}
	}

	// 4. Validate optional standard string fields (rejecting JSON null).
	decodeOptString := func(field string, dst *string) bool {
		v, exists := raw[field]
		if !exists || !known[field] {
			return false
		}
		s, ok := decodeNonNullString(v)
		if !ok {
			p.addErr("invalid_field_type", field, fmt.Sprintf("%s must be a string", field))
			return false
		}
		*dst = s
		return true
	}
	hasVersion := decodeOptString("version", &p.Manifest.Version)
	decodeOptString("displayName", &p.Manifest.DisplayName)
	decodeOptString("description", &p.Manifest.Description)
	decodeOptString("homepage", &p.Manifest.Homepage)
	decodeOptString("repository", &p.Manifest.Repository)
	decodeOptString("license", &p.Manifest.License)
	decodeOptString("privacyPolicyUrl", &p.Manifest.PrivacyPolicyURL)
	decodeOptString("termsOfServiceUrl", &p.Manifest.TermsOfServiceURL)

	if hasVersion && !ValidSemVer(p.Manifest.Version) {
		p.addErr("invalid_version", "version", fmt.Sprintf("invalid semver version %q", p.Manifest.Version))
	}

	// 5. Validate optional author object (additionalProperties: false).
	if authorRaw, exists := raw["author"]; exists {
		var authorMap map[string]json.RawMessage
		if isJSONNull(authorRaw) || json.Unmarshal(authorRaw, &authorMap) != nil || authorMap == nil {
			p.addErr("invalid_field_type", "author", "author must be an object")
		} else {
			a := &Author{}
			for k, v := range authorMap {
				switch k {
				case "name":
					if s, ok := decodeNonNullString(v); !ok {
						p.addErr("invalid_field_type", "author.name", "author.name must be a string")
					} else {
						a.Name = s
					}
				case "email":
					if s, ok := decodeNonNullString(v); !ok {
						p.addErr("invalid_field_type", "author.email", "author.email must be a string")
					} else {
						a.Email = s
					}
				case "url":
					if s, ok := decodeNonNullString(v); !ok {
						p.addErr("invalid_field_type", "author.url", "author.url must be a string")
					} else {
						a.URL = s
					}
				default:
					p.addErr("invalid_author_property", "author."+k, fmt.Sprintf("unexpected author property %q", k))
				}
			}
			p.Manifest.Author = a
		}
	}

	// 6. Validate optional keywords string array (no null array or null elements).
	if kwRaw, exists := raw["keywords"]; exists {
		var kwElems []json.RawMessage
		if isJSONNull(kwRaw) || json.Unmarshal(kwRaw, &kwElems) != nil || kwElems == nil {
			p.addErr("invalid_field_type", "keywords", "keywords must be an array of strings")
		} else {
			keywords := make([]string, 0, len(kwElems))
			for idx, elem := range kwElems {
				s, ok := decodeNonNullString(elem)
				if !ok {
					p.addErr("invalid_field_type", fmt.Sprintf("keywords[%d]", idx), fmt.Sprintf("keywords[%d] must be a string", idx))
					continue
				}
				keywords = append(keywords, s)
			}
			p.Manifest.Keywords = keywords
		}
	}

	// 7. Validate optional extensions map and separate doro-private extension from unknown namespaces.
	if extRaw, exists := raw["extensions"]; exists {
		var extMap map[string]json.RawMessage
		if isJSONNull(extRaw) || json.Unmarshal(extRaw, &extMap) != nil || extMap == nil {
			p.addErr("invalid_field_type", "extensions", "extensions must be an object keyed by reverse-domain namespace")
		} else {
			p.Manifest.RawExtensions = extMap
			var unknownNS []string
			for ns, val := range extMap {
				var obj map[string]json.RawMessage
				if isJSONNull(val) || json.Unmarshal(val, &obj) != nil || obj == nil {
					p.addErr("invalid_extension_value", "extensions."+ns, fmt.Sprintf("extension namespace %q must be a JSON object", ns))
					continue
				}
				if ns == DoroExtensionNamespace {
					parseDoroExtension(p, val, rootDir, fsys)
				} else {
					unknownNS = append(unknownNS, ns)
				}
			}
			slices.Sort(unknownNS)
			p.Manifest.UnknownExtensions = unknownNS
		}
	}
}

func parseDoroExtension(p *Plugin, raw json.RawMessage, rootDir string, fsys fs.FS) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var ext DoroExtension
	if err := dec.Decode(&ext); err != nil {
		p.addErr("invalid_doro_extension", "extensions."+DoroExtensionNamespace, fmt.Sprintf("invalid doro private extension: %v", err))
		return
	}
	if ext.APIVersion != DoroExtensionAPIVersion {
		p.addErr("unsupported_doro_api_version", "extensions."+DoroExtensionNamespace+".apiVersion", fmt.Sprintf("unsupported doro extension apiVersion %q (expected %q)", ext.APIVersion, DoroExtensionAPIVersion))
		return
	}

	// Validate plugin-relative resources strictly stay within plugin root.
	for i, res := range ext.Resources {
		field := fmt.Sprintf("extensions.%s.resources[%d]", DoroExtensionNamespace, i)
		resolved, err := ContainPath(rootDir, res, true)
		if err != nil {
			p.addErr("path_traversal", field, fmt.Sprintf("resource path %q rejected: %v", res, err))
			continue
		}
		if rootDir != "" {
			if _, err := os.Stat(resolved); err != nil {
				p.addWarn("missing_resource", field, fmt.Sprintf("declared resource %q not found", res))
			}
		} else if fsys != nil {
			if _, err := fs.Stat(fsys, resolved); err != nil {
				p.addWarn("missing_resource", field, fmt.Sprintf("declared resource %q not found", res))
			}
		}
	}

	// Validate commands (unique IDs, whitelisted host actions only).
	cmdIDs := map[string]bool{}
	for i, cmd := range ext.Commands {
		field := fmt.Sprintf("extensions.%s.commands[%d]", DoroExtensionNamespace, i)
		if !localIDPattern.MatchString(cmd.ID) {
			p.addErr("invalid_command_id", field+".id", fmt.Sprintf("invalid command id %q", cmd.ID))
			continue
		}
		if cmdIDs[cmd.ID] {
			p.addErr("duplicate_command_id", field+".id", fmt.Sprintf("duplicate command id %q", cmd.ID))
			continue
		}
		cmdIDs[cmd.ID] = true
		if strings.TrimSpace(cmd.Title) == "" {
			p.addErr("missing_command_title", field+".title", fmt.Sprintf("command %q requires a title", cmd.ID))
		}
		switch cmd.Action {
		case ActionDraftInsert:
			if strings.TrimSpace(cmd.Text) == "" {
				p.addErr("missing_command_text", field+".text", fmt.Sprintf("draft.insert command %q requires non-empty text", cmd.ID))
			}
			switch cmd.Target {
			case "", "current", "js", "ai":
			default:
				p.addErr("invalid_command_target", field+".target", fmt.Sprintf("unsupported draft target %q", cmd.Target))
			}
		case ActionClipboardCopy:
			if strings.TrimSpace(cmd.Text) == "" {
				p.addErr("missing_command_text", field+".text", fmt.Sprintf("clipboard.copy command %q requires non-empty text", cmd.ID))
			}
		case ActionOpenInspector, ActionOpenDetails, ActionOpenPlugins:
		default:
			p.addErr("unsupported_command_action", field+".action", fmt.Sprintf("unsupported host action %q", cmd.Action))
		}
	}

	// Validate declarative sidebar views.
	viewIDs := map[string]bool{}
	for i := range ext.SidebarViews {
		v := &ext.SidebarViews[i]
		field := fmt.Sprintf("extensions.%s.sidebarViews[%d]", DoroExtensionNamespace, i)
		if !localIDPattern.MatchString(v.ID) {
			p.addErr("invalid_view_id", field+".id", fmt.Sprintf("invalid sidebar view id %q", v.ID))
			continue
		}
		if viewIDs[v.ID] {
			p.addErr("duplicate_view_id", field+".id", fmt.Sprintf("duplicate sidebar view id %q", v.ID))
			continue
		}
		viewIDs[v.ID] = true
		if strings.TrimSpace(v.Title) == "" {
			p.addErr("missing_view_title", field+".title", fmt.Sprintf("sidebar view %q requires a title", v.ID))
		}
		if v.Icon == "" {
			v.Icon = "blocks"
		} else if !AllowedIcons[v.Icon] {
			p.addWarn("unknown_icon_token", field+".icon", fmt.Sprintf("unknown semantic icon %q; falling back to blocks", v.Icon))
			v.Icon = "blocks"
		}
		if len(v.Sections) == 0 {
			p.addErr("empty_view_sections", field+".sections", fmt.Sprintf("sidebar view %q must declare at least one section", v.ID))
		}
		for j := range v.Sections {
			sec := &v.Sections[j]
			sfield := fmt.Sprintf("%s.sections[%d]", field, j)
			switch sec.Kind {
			case SectionText, SectionCallout:
				if strings.TrimSpace(sec.Body) == "" {
					p.addErr("empty_section_body", sfield+".body", fmt.Sprintf("section %q requires non-empty body", sec.Kind))
				}
			case SectionKV:
				if len(sec.Items) == 0 {
					p.addErr("empty_section_items", sfield+".items", "kv section requires at least one item")
				}
				seenKeys := map[string]bool{}
				for kIdx, it := range sec.Items {
					ifield := fmt.Sprintf("%s.items[%d].label", sfield, kIdx)
					if strings.TrimSpace(it.Label) == "" {
						p.addErr("empty_kv_label", ifield, "kv item requires a non-empty label")
						continue
					}
					if seenKeys[it.Label] {
						p.addErr("duplicate_kv_label", ifield, fmt.Sprintf("duplicate kv label %q in section", it.Label))
						continue
					}
					seenKeys[it.Label] = true
				}
			case SectionMetrics:
				if len(sec.Items) == 0 {
					p.addErr("empty_section_items", sfield+".items", "metrics section requires at least one item")
				}
				for kIdx, it := range sec.Items {
					if strings.TrimSpace(it.Label) == "" {
						p.addErr("empty_metric_label", fmt.Sprintf("%s.items[%d].label", sfield, kIdx), "metric item requires a non-empty label")
					}
				}
			case SectionList:
				if len(sec.List) == 0 {
					p.addErr("empty_section_list", sfield+".list", "list section requires at least one entry")
				}
			case SectionTable:
				if len(sec.Columns) == 0 {
					p.addErr("empty_table_columns", sfield+".columns", "table section requires at least one column")
				}
				for cIdx, col := range sec.Columns {
					if strings.TrimSpace(col) == "" {
						p.addErr("empty_table_column", fmt.Sprintf("%s.columns[%d]", sfield, cIdx), "table column title cannot be empty")
					}
				}
				for rIdx, row := range sec.Rows {
					if len(row) != len(sec.Columns) {
						p.addErr("table_column_mismatch", fmt.Sprintf("%s.rows[%d]", sfield, rIdx), "table row length must match columns length")
					}
				}
			case SectionActions:
				if len(sec.Actions) == 0 {
					p.addErr("empty_section_actions", sfield+".actions", "actions section requires at least one action")
				}
				for aIdx := range sec.Actions {
					act := &sec.Actions[aIdx]
					afield := fmt.Sprintf("%s.actions[%d]", sfield, aIdx)
					if !cmdIDs[act.Command] {
						p.addErr("unknown_action_command", afield+".command", fmt.Sprintf("action references undeclared command %q", act.Command))
					}
					if strings.TrimSpace(act.Label) == "" {
						p.addErr("missing_action_label", afield+".label", "action requires a label")
					}
					if act.Icon != "" && !AllowedIcons[act.Icon] {
						p.addWarn("unknown_icon_token", afield+".icon", fmt.Sprintf("unknown semantic icon %q; falling back to sparkles", act.Icon))
						act.Icon = "sparkles"
					}
				}
			default:
				p.addErr("unsupported_section_kind", sfield+".kind", fmt.Sprintf("unsupported declarative section kind %q", sec.Kind))
			}
		}
	}

	p.Manifest.Doro = &ext
}

func inspectDirCapabilities(p *Plugin, realRoot string) {
	// 1. Skills (skills/<name>/SKILL.md) - read-only discovery with containment check.
	skillsDir := filepath.Join(realRoot, "skills")
	if _, err := os.Lstat(skillsDir); err == nil {
		if _, err := ContainExistingFile(realRoot, "skills"); err != nil {
			p.addWarn("path_traversal", "skills", fmt.Sprintf("skills directory escapes plugin root: %v", err))
		} else if entries, err := os.ReadDir(skillsDir); err == nil {
			slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
			for _, e := range entries {
				rel := path.Join("skills", e.Name(), "SKILL.md")
				resolved, err := ContainExistingFile(realRoot, rel)
				if err != nil {
					if errors.Is(err, ErrPathOutsideRoot) {
						p.addWarn("path_traversal", rel, fmt.Sprintf("skill %q escapes plugin root: %v", e.Name(), err))
						p.Capabilities.Skills = append(p.Capabilities.Skills, SkillMeta{Name: e.Name(), RelPath: "./" + rel, Valid: false})
					}
					continue
				}
				data, err := readLimitedFile(resolved, maxSkillBytes)
				if err != nil {
					p.addWarn("skill_read_error", rel, fmt.Sprintf("failed reading skill %q: %v", e.Name(), err))
					p.Capabilities.Skills = append(p.Capabilities.Skills, SkillMeta{Name: e.Name(), RelPath: "./" + rel, Valid: false})
					continue
				}
				name, desc := parseSkillFrontmatter(data, e.Name())
				p.Capabilities.Skills = append(p.Capabilities.Skills, SkillMeta{Name: name, Description: desc, RelPath: "./" + rel, Valid: true})
			}
		}
	}

	// 2. MCP (mcp.json) - read-only validation, NEVER launches servers.
	if _, err := os.Lstat(filepath.Join(realRoot, "mcp.json")); err == nil {
		resolved, err := ContainExistingFile(realRoot, "mcp.json")
		if err != nil {
			p.addWarn("path_traversal", "mcp.json", fmt.Sprintf("mcp.json escapes plugin root: %v", err))
		} else if data, err := readLimitedFile(resolved, maxManifestBytes); err != nil {
			p.addWarn("mcp_read_error", "mcp.json", fmt.Sprintf("failed reading mcp.json: %v", err))
		} else {
			validateMCP(p, data, realRoot)
		}
	}

	// 3. Hooks (hooks.json) - read-only validation, NEVER executes handlers.
	if _, err := os.Lstat(filepath.Join(realRoot, "hooks.json")); err == nil {
		resolved, err := ContainExistingFile(realRoot, "hooks.json")
		if err != nil {
			p.addWarn("path_traversal", "hooks.json", fmt.Sprintf("hooks.json escapes plugin root: %v", err))
		} else if data, err := readLimitedFile(resolved, maxManifestBytes); err != nil {
			p.addWarn("hooks_read_error", "hooks.json", fmt.Sprintf("failed reading hooks.json: %v", err))
		} else {
			validateHooks(p, data, realRoot)
		}
	}
}

func inspectFSCapabilities(p *Plugin, fsys fs.FS) {
	if entries, err := fs.ReadDir(fsys, "skills"); err == nil {
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, e := range entries {
			rel := path.Join("skills", e.Name(), "SKILL.md")
			data, err := readLimitedFS(fsys, rel, maxSkillBytes)
			if err != nil {
				continue
			}
			name, desc := parseSkillFrontmatter(data, e.Name())
			p.Capabilities.Skills = append(p.Capabilities.Skills, SkillMeta{Name: name, Description: desc, RelPath: "./" + rel, Valid: true})
		}
	}
	if data, err := readLimitedFS(fsys, "mcp.json", maxManifestBytes); err == nil {
		validateMCP(p, data, "")
	}
	if data, err := readLimitedFS(fsys, "hooks.json", maxManifestBytes); err == nil {
		validateHooks(p, data, "")
	}
}

func validateMCP(p *Plugin, data []byte, rootDir string) {
	var doc struct {
		Schema     string                     `json:"$schema"`
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		p.addWarn("invalid_mcp_json", "mcp.json", fmt.Sprintf("invalid mcp.json: %v", err))
		return
	}
	if doc.Schema != MCPSchema110 && doc.Schema != MCPSchema100 {
		p.addWarn("unsupported_mcp_schema", "mcp.json.$schema", fmt.Sprintf("unsupported mcp.json $schema %q", doc.Schema))
	}
	names := make([]string, 0, len(doc.MCPServers))
	for k := range doc.MCPServers {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, name := range names {
		var srv struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			Cwd     string            `json:"cwd"`
			URL     string            `json:"url"`
		}
		meta := MCPServerMeta{Name: name, Valid: true}
		if err := json.Unmarshal(doc.MCPServers[name], &srv); err != nil {
			meta.Valid = false
			p.addWarn("invalid_mcp_server", "mcp.json."+name, fmt.Sprintf("invalid mcp server %q: %v", name, err))
			p.Capabilities.MCP = append(p.Capabilities.MCP, meta)
			continue
		}
		meta.Transport = srv.Type
		meta.Command = srv.Command
		meta.URL = srv.URL
		switch srv.Type {
		case "stdio":
			if srv.Command == "" {
				meta.Valid = false
				p.addWarn("invalid_mcp_server", "mcp.json."+name+".command", "stdio server requires command")
			} else if _, err := ContainPluginRootExpr(rootDir, srv.Command, true); err != nil {
				meta.Valid = false
				p.addWarn("path_traversal", "mcp.json."+name+".command", fmt.Sprintf("mcp server %q command rejected: %v", name, err))
			}
			if srv.Cwd != "" {
				if _, err := ContainPluginRootExpr(rootDir, srv.Cwd, false); err != nil {
					meta.Valid = false
					p.addWarn("path_traversal", "mcp.json."+name+".cwd", fmt.Sprintf("mcp server %q cwd rejected: %v", name, err))
				}
			}
			for envKey := range srv.Env {
				if envKey == "PLUGIN_ROOT" || envKey == "PLUGIN_DATA" {
					meta.Valid = false
					p.addWarn("reserved_mcp_env", "mcp.json."+name+".env."+envKey, fmt.Sprintf("mcp server %q cannot override reserved env %s", name, envKey))
				}
			}
		case "streamable-http", "sse":
			if srv.URL == "" {
				meta.Valid = false
				p.addWarn("invalid_mcp_server", "mcp.json."+name+".url", fmt.Sprintf("%s server requires url", srv.Type))
			}
		default:
			meta.Valid = false
			p.addWarn("invalid_mcp_transport", "mcp.json."+name+".type", fmt.Sprintf("unsupported mcp transport %q", srv.Type))
		}
		p.Capabilities.MCP = append(p.Capabilities.MCP, meta)
	}
}

func validateHooks(p *Plugin, data []byte, rootDir string) {
	var doc struct {
		Schema string                     `json:"$schema"`
		Hooks  map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		p.addWarn("invalid_hooks_json", "hooks.json", fmt.Sprintf("invalid hooks.json: %v", err))
		return
	}
	if doc.Schema != HooksSchema110 {
		p.addWarn("unsupported_hooks_schema", "hooks.json.$schema", fmt.Sprintf("unsupported hooks.json $schema %q", doc.Schema))
	}
	events := make([]string, 0, len(doc.Hooks))
	for ev := range doc.Hooks {
		events = append(events, ev)
	}
	slices.Sort(events)
	for _, ev := range events {
		if !knownHookEvents[ev] {
			p.addWarn("unknown_hook_event", "hooks.json."+ev, fmt.Sprintf("unsupported hook event %q", ev))
			continue
		}
		var rawHandlers []json.RawMessage
		if isJSONNull(doc.Hooks[ev]) || json.Unmarshal(doc.Hooks[ev], &rawHandlers) != nil || len(rawHandlers) == 0 {
			p.addWarn("invalid_hook_event", "hooks.json."+ev, fmt.Sprintf("hook event %q must be a non-empty array of handlers", ev))
			continue
		}
		for i, rawHandler := range rawHandlers {
			var h struct {
				Command string          `json:"command"`
				Args    json.RawMessage `json:"args"`
			}
			field := fmt.Sprintf("hooks.json.%s[%d]", ev, i)
			if isJSONNull(rawHandler) || json.Unmarshal(rawHandler, &h) != nil {
				p.addWarn("invalid_hook_handler", field, fmt.Sprintf("invalid hook handler at %s", field))
				p.Capabilities.Hooks = append(p.Capabilities.Hooks, HookMeta{Event: ev, Valid: false})
				continue
			}
			meta := HookMeta{Event: ev, Command: h.Command, Valid: true}
			if h.Command == "" {
				meta.Valid = false
				p.addWarn("invalid_hook_handler", field+".command", "hook handler requires command")
			} else if _, err := ContainPluginRootExpr(rootDir, h.Command, true); err != nil {
				meta.Valid = false
				p.addWarn("path_traversal", field+".command", fmt.Sprintf("hook handler command rejected: %v", err))
			}
			if len(h.Args) > 0 {
				var rawArgs []json.RawMessage
				if isJSONNull(h.Args) || json.Unmarshal(h.Args, &rawArgs) != nil || rawArgs == nil {
					meta.Valid = false
					p.addWarn("invalid_hook_args", field+".args", "hook handler args must be an array of strings")
				} else {
					for aIdx, aRaw := range rawArgs {
						if _, ok := decodeNonNullString(aRaw); !ok {
							meta.Valid = false
							p.addWarn("invalid_hook_args", fmt.Sprintf("%s.args[%d]", field, aIdx), "hook handler arg must be a non-null string")
						}
					}
				}
			}
			p.Capabilities.Hooks = append(p.Capabilities.Hooks, meta)
		}
	}
}

// parseSkillFrontmatter extracts top-level name and description string fields from
// YAML frontmatter without letting indented nested keys overwrite top-level values.
func parseSkillFrontmatter(data []byte, fallbackName string) (name, description string) {
	name = fallbackName
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return name, ""
	}
	rest := text[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return name, ""
	}
	rootIndent := -1
	for _, line := range strings.Split(rest[:end], "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(trimmed)
		if rootIndent < 0 {
			rootIndent = indent
		}
		// Skip nested keys indented deeper than the root mapping.
		if indent != rootIndent {
			continue
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		// Skip YAML block/mapping indicators (e.g. "|", ">", empty value starting a nested map).
		if v == "" || v == "|" || v == ">" || v == "|-" || v == ">-" {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "name":
			if v != "" {
				name = v
			}
		case "description":
			description = v
		}
	}
	return name, description
}

// ValidPluginName validates a portable Agent Plugins package name.
func ValidPluginName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	if strings.Contains(name, "--") || strings.Contains(name, "..") {
		return false
	}
	return pluginNamePattern.MatchString(name)
}

// ValidSemVer validates a strict Semantic Versioning 2.0.0 string.
func ValidSemVer(v string) bool {
	return semverPattern.MatchString(v)
}

func readLimitedFile(p string, limit int64) ([]byte, error) {
	info, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("non-regular file %q rejected", p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f, limit)
}

func readLimitedFS(fsys fs.FS, p string, limit int64) ([]byte, error) {
	f, err := fsys.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f, limit)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes limit", limit)
	}
	return data, nil
}
