package plugins

import "encoding/json"

// Agent Plugins specification constants verified against https://agent-plugins.org/specification.
const (
	SpecVersion100 = "1.0.0"
	SpecVersion110 = "1.1.0"

	PluginSchema100 = "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json"
	PluginSchema110 = "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json"

	MCPSchema100 = "https://agent-plugins.org/schemas/1.0.0/mcp.schema.json"
	MCPSchema110 = "https://agent-plugins.org/schemas/1.1.0/mcp.schema.json"

	HooksSchema110 = "https://agent-plugins.org/schemas/1.1.0/hooks.schema.json"

	// DoroExtensionNamespace is the reverse-domain namespace reserved for
	// doro-private desktop UI extensions inside plugin.json#extensions.
	// Standard Agent Plugins clients safely ignore this namespace.
	DoroExtensionNamespace = "io.github.klarkxy.doro"

	// DoroExtensionAPIVersion identifies the v0.1 declarative sidebar contract.
	DoroExtensionAPIVersion = "doro.desktop/v0.1"
)

// Severity classifies manifest and capability validation findings.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Diagnostic describes a structured validation finding scoped to a plugin or component.
type Diagnostic struct {
	PluginID string   `json:"pluginId,omitempty"`
	Source   string   `json:"source,omitempty"`
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	Field    string   `json:"field,omitempty"`
	Message  string   `json:"message"`
}

// Author represents the optional standard plugin.json#author object.
type Author struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	URL   string `json:"url,omitempty"`
}

// Manifest contains the parsed standard Agent Plugins metadata plus separated extension records.
type Manifest struct {
	Schema            string                     `json:"$schema"`
	SpecVersion       string                     `json:"specVersion"`
	Name              string                     `json:"name"`
	DisplayName       string                     `json:"displayName,omitempty"`
	Version           string                     `json:"version,omitempty"`
	Description       string                     `json:"description,omitempty"`
	Author            *Author                    `json:"author,omitempty"`
	Homepage          string                     `json:"homepage,omitempty"`
	Repository        string                     `json:"repository,omitempty"`
	License           string                     `json:"license,omitempty"`
	PrivacyPolicyURL  string                     `json:"privacyPolicyUrl,omitempty"`
	TermsOfServiceURL string                     `json:"termsOfServiceUrl,omitempty"`
	Keywords          []string                   `json:"keywords,omitempty"`
	UnknownTopLevel   []string                   `json:"unknownTopLevel,omitempty"`
	UnknownExtensions []string                   `json:"unknownExtensions,omitempty"`
	RawExtensions     map[string]json.RawMessage `json:"-"`
	Doro              *DoroExtension             `json:"doro,omitempty"`
}

// Title returns displayName if present, otherwise the canonical plugin name.
func (m Manifest) Title() string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return m.Name
}

// SkillMeta describes a standard skills/<name>/SKILL.md component discovered read-only.
type SkillMeta struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	RelPath     string `json:"relPath"`
	Valid       bool   `json:"valid"`
}

// MCPServerMeta describes a standard mcp.json server entry discovered read-only.
type MCPServerMeta struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Command   string `json:"command,omitempty"`
	URL       string `json:"url,omitempty"`
	Valid     bool   `json:"valid"`
}

// HookMeta describes a standard hooks.json handler entry discovered read-only.
type HookMeta struct {
	Event   string `json:"event"`
	Command string `json:"command"`
	Valid   bool   `json:"valid"`
}

// Capabilities summarizes the standard and private components detected for a plugin.
type Capabilities struct {
	Skills []SkillMeta     `json:"skills,omitempty"`
	MCP    []MCPServerMeta `json:"mcp,omitempty"`
	Hooks  []HookMeta      `json:"hooks,omitempty"`
}

// DoroExtension is the doro-private desktop UI extension block under
// extensions["io.github.klarkxy.doro"]. It never executes scripts or references Go widget types.
type DoroExtension struct {
	APIVersion   string        `json:"apiVersion"`
	Resources    []string      `json:"resources,omitempty"`
	Commands     []CommandSpec `json:"commands,omitempty"`
	SidebarViews []ViewSpec    `json:"sidebarViews,omitempty"`
}

// CommandAction identifies a host-whitelisted safe action that declarative commands may invoke.
type CommandAction string

const (
	ActionDraftInsert   CommandAction = "draft.insert"
	ActionClipboardCopy CommandAction = "clipboard.copy"
	ActionOpenInspector CommandAction = "host.open_inspector"
	ActionOpenDetails   CommandAction = "host.open_details"
	ActionOpenPlugins   CommandAction = "host.open_plugins"
)

// CommandSpec defines a declarative command registered by a plugin and torn down on unload.
type CommandSpec struct {
	ID          string        `json:"id"`
	Title       string        `json:"title"`
	Description string        `json:"description,omitempty"`
	Action      CommandAction `json:"action"`
	Target      string        `json:"target,omitempty"` // "", "current", "js", "ai" for draft.insert
	Text        string        `json:"text,omitempty"`
}

// ViewSpec defines a declarative right-sidebar view mapped onto host CrychicUI components.
type ViewSpec struct {
	ID       string        `json:"id"`
	Title    string        `json:"title"`
	Icon     string        `json:"icon,omitempty"`
	Summary  string        `json:"summary,omitempty"`
	Sections []SectionSpec `json:"sections"`
}

// SectionKind identifies declarative block types rendered by the desktop host.
type SectionKind string

const (
	SectionText    SectionKind = "text"
	SectionCallout SectionKind = "callout"
	SectionKV      SectionKind = "kv"
	SectionMetrics SectionKind = "metrics"
	SectionList    SectionKind = "list"
	SectionTable   SectionKind = "table"
	SectionActions SectionKind = "actions"
)

// SectionSpec is one declarative content block inside a ViewSpec.
type SectionSpec struct {
	ID      string       `json:"id,omitempty"`
	Kind    SectionKind  `json:"kind"`
	Title   string       `json:"title,omitempty"`
	Body    string       `json:"body,omitempty"`
	Tone    string       `json:"tone,omitempty"` // "", "info", "muted", "accent"
	Items   []ItemSpec   `json:"items,omitempty"`
	List    []string     `json:"list,omitempty"`
	Columns []string     `json:"columns,omitempty"`
	Rows    [][]string   `json:"rows,omitempty"`
	Actions []ActionSpec `json:"actions,omitempty"`
}

// ItemSpec holds a label/value entry for kv and metrics sections.
type ItemSpec struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Unit  string `json:"unit,omitempty"`
}

// ActionSpec binds a declarative UI button to a plugin-declared CommandSpec.
type ActionSpec struct {
	Command string `json:"command"`
	Label   string `json:"label"`
	Icon    string `json:"icon,omitempty"`
}

// Plugin represents one discovered plugin package and its validation state.
type Plugin struct {
	ID           string       `json:"id"`
	Source       string       `json:"source"`
	RootDir      string       `json:"rootDir,omitempty"`
	Bundled      bool         `json:"bundled,omitempty"`
	Valid        bool         `json:"valid"`
	Manifest     Manifest     `json:"manifest"`
	Capabilities Capabilities `json:"capabilities"`
	Diagnostics  []Diagnostic `json:"diagnostics,omitempty"`
}

// HasSidebarViews reports whether the plugin declares at least one valid doro sidebar view.
func (p *Plugin) HasSidebarViews() bool {
	return p != nil && p.Valid && p.Manifest.Doro != nil && len(p.Manifest.Doro.SidebarViews) > 0
}

// CapabilitySupport describes v0.1 desktop support boundaries for each plugin capability.
type CapabilitySupport struct {
	Capability string
	Origin     string
	Status     string
	Security   string
	FollowUp   string
}

// SupportMatrix returns the authoritative v0.1 support matrix for Agent Plugins capabilities.
func SupportMatrix() []CapabilitySupport {
	return []CapabilitySupport{
		{
			Capability: "Manifest (plugin.json)",
			Origin:     "Agent Plugins 1.1.0 / 1.0.0 标准",
			Status:     "已支持（解析与校验）",
			Security:   "仅只读解析；忽略未知顶层字段与未知扩展，校验重名、版本和路径越界",
			FollowUp:   "持续跟进规范版本",
		},
		{
			Capability: "Skills (skills/*/SKILL.md)",
			Origin:     "Agent Plugins 1.1.0 标准",
			Status:     "已识别（仅元数据发现）",
			Security:   "仅校验包内路径与读取元信息，不注入提示词或执行脚本",
			FollowUp:   "#379 运行时加载与作用域管理",
		},
		{
			Capability: "MCP (mcp.json)",
			Origin:     "Agent Plugins 1.1.0 标准",
			Status:     "已识别（仅清单与路径校验）",
			Security:   "校验传输类型与路径边界，不启动进程、不连网、不提权",
			FollowUp:   "#379 受控启动与授权确认",
		},
		{
			Capability: "Hooks (hooks.json)",
			Origin:     "Agent Plugins 1.1.0 标准",
			Status:     "已识别（仅事件与路径校验）",
			Security:   "校验标准事件与处理器路径边界，不执行任何命令",
			FollowUp:   "#379 事件调度与权限隔离",
		},
		{
			Capability: "声明式侧栏与命令 (" + DoroExtensionNamespace + ")",
			Origin:     "doro 私有扩展（非标准字段）",
			Status:     "已支持（首版入口验证）",
			Security:   "仅映射宿主 CrychicUI 组件与白名单动作（如写草稿不自动发送）；无脚本执行",
			FollowUp:   "网页视图沿用 #374 隔离边界",
		},
	}
}

// AllowedIcons lists the semantic icon tokens that declarative views/actions may reference.
// The desktop host maps these semantic names onto CrychicUI icons; manifests never reference Go types.
var AllowedIcons = map[string]bool{
	"activity":  true,
	"blocks":    true,
	"book-open": true,
	"bookmark":  true,
	"braces":    true,
	"code":      true,
	"compass":   true,
	"copy":      true,
	"file-text": true,
	"folder":    true,
	"info":      true,
	"layers":    true,
	"list":      true,
	"plug":      true,
	"puzzle":    true,
	"shield":    true,
	"sparkles":  true,
	"terminal":  true,
	"wrench":    true,
}
