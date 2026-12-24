package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	defaultOutputSchemaName    = "output_schema"
	maxOutputSchemaWireNameLen = 64
)

// OutputSchema holds a startup-validated, compiled JSON Schema used for both
// protocol-native structured output constraints and authoritative local
// validation of the model's final answer.
//
// Supported dialects: JSON Schema Draft 2020-12 (default when $schema is
// omitted) and Draft-07. External $ref/$dynamicRef loading, custom
// $vocabulary, unenforced "format"/content keywords, and unknown keywords are
// rejected eagerly at compile time.
type OutputSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Raw         json.RawMessage `json:"schema"`

	wireName         string
	nativeObject     bool
	strictCompatible bool
	mu               *sync.Mutex
	resolved         *jsonschema.Resolved
}

// LoadOutputSchemaFile reads, parses, and validates a local JSON Schema file.
// External references are disallowed; invalid UTF-8, invalid JSON, unsupported
// dialects, or unsupported keywords fail immediately before any model call.
func LoadOutputSchemaFile(path string) (*OutputSchema, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "output schema path must not be empty",
		}
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("read output schema %q", p),
			Cause:   err,
		}
	}
	base := filepath.Base(p)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	s, err := CompileOutputSchema(stem, data)
	if err != nil {
		var cfgErr *ConfigError
		if errors.As(err, &cfgErr) {
			return nil, &ConfigError{
				Field:   "output_schema",
				Message: fmt.Sprintf("output schema %q: %s", p, cfgErr.Message),
				Cause:   cfgErr.Cause,
			}
		}
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("output schema %q", p),
			Cause:   err,
		}
	}
	return s, nil
}

// CompileOutputSchema parses, checks dialect/keyword/reference constraints, and
// compiles raw JSON Schema bytes into an immutable OutputSchema validator.
func CompileOutputSchema(name string, raw []byte) (*OutputSchema, error) {
	if !utf8.Valid(raw) {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "schema is not valid UTF-8",
		}
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\xEF\xBB\xBF")))
	if len(trimmed) == 0 {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "schema must not be empty",
		}
	}
	if trimmed[0] != '{' {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "schema must be a JSON object",
		}
	}
	// Ensure raw contains a single valid JSON object with no trailing tokens.
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var rootObj map[string]any
	if err := dec.Decode(&rootObj); err != nil {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "invalid JSON in output schema",
			Cause:   err,
		}
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "trailing content after JSON schema object",
		}
	}

	if rawDialect, ok := rootObj["$schema"]; ok {
		dialect, ok := rawDialect.(string)
		if !ok {
			return nil, &ConfigError{
				Field:   "output_schema",
				Message: `"$schema" must be a string URI`,
			}
		}
		if err := validateSupportedSchemaDialect(dialect); err != nil {
			return nil, err
		}
	}

	var schema jsonschema.Schema
	if err := json.Unmarshal(trimmed, &schema); err != nil {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "failed to parse JSON schema",
			Cause:   err,
		}
	}

	if err := validateSupportedSchemaTree(&schema, "$", make(map[*jsonschema.Schema]bool)); err != nil {
		return nil, err
	}

	// Resolve with Loader: nil so external/remote references can never be loaded.
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{
		Loader:           nil,
		ValidateDefaults: true,
	})
	if err != nil {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "invalid or unresolvable JSON schema",
			Cause:   err,
		}
	}
	if err := validateNoDirectRefCycle(&schema, rootObj); err != nil {
		return nil, err
	}

	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, &ConfigError{
			Field:   "output_schema",
			Message: "failed to compact JSON schema",
			Cause:   err,
		}
	}

	displayName := strings.TrimSpace(name)
	if displayName == "" {
		displayName = strings.TrimSpace(schema.Title)
	}
	if displayName == "" {
		displayName = defaultOutputSchemaName
	}

	return &OutputSchema{
		Name:             displayName,
		Description:      strings.TrimSpace(schema.Description),
		Raw:              cloneRawMessage(compact.Bytes()),
		wireName:         sanitizeOutputSchemaWireName(displayName),
		nativeObject:     schema.Type == "object" && len(schema.Types) == 0,
		strictCompatible: isStrictNativeSchema(&schema),
		mu:               &sync.Mutex{},
		resolved:         resolved,
	}, nil
}

// Clone returns a copy of OutputSchema sharing the immutable compiled validator.
func (s *OutputSchema) Clone() *OutputSchema {
	if s == nil {
		return nil
	}
	return &OutputSchema{
		Name:             s.Name,
		Description:      s.Description,
		Raw:              cloneRawMessage(s.Raw),
		wireName:         s.wireName,
		nativeObject:     s.nativeObject,
		strictCompatible: s.strictCompatible,
		mu:               s.mu,
		resolved:         s.resolved,
	}
}

// WireName returns a provider-safe identifier matching ^[a-zA-Z0-9_-]{1,64}$.
func (s *OutputSchema) WireName() string {
	if s == nil {
		return defaultOutputSchemaName
	}
	if s.wireName != "" {
		return s.wireName
	}
	return sanitizeOutputSchemaWireName(s.Name)
}

// SchemaBytes returns a cloned copy of the compact raw JSON Schema bytes.
func (s *OutputSchema) SchemaBytes() json.RawMessage {
	if s == nil {
		return nil
	}
	return cloneRawMessage(s.Raw)
}

// IsNativeObjectSchema reports whether the root schema has type "object",
// which is required by OpenAI Chat/Responses native json_schema constraints.
func (s *OutputSchema) IsNativeObjectSchema() bool {
	if s == nil {
		return false
	}
	return s.nativeObject
}

// IsStrictNativeCompatible reports whether the compiled schema satisfies the
// strict structured-output subset accepted by OpenAI strict:true mode and
// Anthropic output_config.format.
func (s *OutputSchema) IsStrictNativeCompatible() bool {
	if s == nil {
		return false
	}
	return s.strictCompatible
}

// ValidateCompiled ensures s was compiled via CompileOutputSchema / LoadOutputSchemaFile.
func (s *OutputSchema) ValidateCompiled() error {
	if s == nil {
		return nil
	}
	if s.resolved == nil || len(bytes.TrimSpace(s.Raw)) == 0 {
		return &ConfigError{
			Field:   "output_schema",
			Message: "output schema is not compiled; construct via CompileOutputSchema or LoadOutputSchemaFile",
		}
	}
	return nil
}

// ValidateJSON verifies that text is valid UTF-8 containing exactly one valid
// JSON value (no surrounding prose, markdown fences, or trailing tokens) that
// conforms strictly to the compiled JSON Schema.
func (s *OutputSchema) ValidateJSON(text string) error {
	if s == nil {
		return &ConfigError{
			Field:   "output_schema",
			Message: "output schema is nil",
		}
	}
	if err := s.ValidateCompiled(); err != nil {
		return err
	}
	if !utf8.ValidString(text) {
		return errors.New("output is not valid UTF-8")
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return errors.New("output is empty; expected a single JSON value matching the output schema")
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("output is not valid JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("output must be a single JSON value with no surrounding prose or trailing content")
	}
	normVal, err := normalizeJSONNumbers(value)
	if err != nil {
		return err
	}
	if s.mu != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	if err := s.resolved.Validate(normVal); err != nil {
		return fmt.Errorf("output failed JSON Schema validation: %w", err)
	}
	return nil
}

// normalizeJSONNumbers converts json.Number tokens into exact int64/uint64 or
// finite float64 values so google/jsonschema-go classifies types accurately
// (json.Number has underlying Kind String) while preserving exact 64-bit
// integer precision beyond float64's 2^53 safe integer limit.
func normalizeJSONNumbers(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		raw := string(x)
		if !strings.ContainsAny(raw, ".eE") {
			if i, err := strconv.ParseInt(raw, 10, 64); err == nil {
				return i, nil
			}
			if u, err := strconv.ParseUint(raw, 10, 64); err == nil {
				return u, nil
			}
			return nil, fmt.Errorf("output integer %s exceeds 64-bit exact integer range", raw)
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("output number %s is out of finite float64 range", raw)
		}
		return f, nil
	case map[string]any:
		for k, elem := range x {
			nv, err := normalizeJSONNumbers(elem)
			if err != nil {
				return nil, err
			}
			x[k] = nv
		}
		return x, nil
	case []any:
		for i, elem := range x {
			nv, err := normalizeJSONNumbers(elem)
			if err != nil {
				return nil, err
			}
			x[i] = nv
		}
		return x, nil
	default:
		return v, nil
	}
}

// OutputSchemaPromptInstruction formats a concise fallback instruction for
// endpoints or models where native structured output constraints are
// unavailable or disabled. It explicitly preserves tool-calling workflows.
func OutputSchemaPromptInstruction(s *OutputSchema) string {
	if s == nil || len(bytes.TrimSpace(s.Raw)) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"[Output Schema Requirement]\nYou may still call available tools (such as run_code) as needed before answering. When you produce your final answer without tool calls, output ONLY a single valid JSON value conforming strictly to this JSON Schema, with no surrounding prose or markdown code fences:\n%s",
		string(bytes.TrimSpace(s.Raw)),
	)
}

func validateSupportedSchemaDialect(raw string) error {
	norm := strings.TrimRight(strings.TrimSpace(raw), "#")
	switch norm {
	case "",
		"https://json-schema.org/draft/2020-12/schema",
		"http://json-schema.org/draft/2020-12/schema",
		"https://json-schema.org/draft-07/schema",
		"http://json-schema.org/draft-07/schema":
		return nil
	default:
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("unsupported JSON Schema dialect %q (supported: draft 2020-12 and draft-07)", raw),
		}
	}
}

func validateSupportedSchemaTree(s *jsonschema.Schema, path string, visited map[*jsonschema.Schema]bool) error {
	if s == nil || visited[s] {
		return nil
	}
	visited[s] = true

	if strings.TrimSpace(s.Schema) != "" {
		if err := validateSupportedSchemaDialect(s.Schema); err != nil {
			return err
		}
	}
	if ref := strings.TrimSpace(s.Ref); ref != "" && !strings.HasPrefix(ref, "#") {
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("external $ref %q at %s is not allowed (only local #/... references are permitted)", s.Ref, path),
		}
	}
	if ref := strings.TrimSpace(s.DynamicRef); ref != "" && !strings.HasPrefix(ref, "#") {
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("external $dynamicRef %q at %s is not allowed (only local #/... references are permitted)", s.DynamicRef, path),
		}
	}
	if len(s.Vocabulary) > 0 {
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("unsupported keyword %q at %s", "$vocabulary", path),
		}
	}
	if strings.TrimSpace(s.Format) != "" {
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("unsupported keyword %q (%q) at %s (not enforced by validator; use \"pattern\" instead)", "format", s.Format, path),
		}
	}
	if strings.TrimSpace(s.ContentEncoding) != "" {
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("unsupported keyword %q at %s (content validation is not enforced)", "contentEncoding", path),
		}
	}
	if strings.TrimSpace(s.ContentMediaType) != "" {
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("unsupported keyword %q at %s (content validation is not enforced)", "contentMediaType", path),
		}
	}
	if s.ContentSchema != nil {
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("unsupported keyword %q at %s (content validation is not enforced)", "contentSchema", path),
		}
	}
	if len(s.Extra) > 0 {
		keys := make([]string, 0, len(s.Extra))
		for k := range s.Extra {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return &ConfigError{
			Field:   "output_schema",
			Message: fmt.Sprintf("unsupported schema keyword %q at %s", keys[0], path),
		}
	}

	checkMap := func(label string, m map[string]*jsonschema.Schema) error {
		if len(m) == 0 {
			return nil
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := validateSupportedSchemaTree(m[k], fmt.Sprintf("%s.%s[%q]", path, label, k), visited); err != nil {
				return err
			}
		}
		return nil
	}
	checkSlice := func(label string, list []*jsonschema.Schema) error {
		for i, sub := range list {
			if err := validateSupportedSchemaTree(sub, fmt.Sprintf("%s.%s[%d]", path, label, i), visited); err != nil {
				return err
			}
		}
		return nil
	}

	if err := checkMap("$defs", s.Defs); err != nil {
		return err
	}
	if err := checkMap("definitions", s.Definitions); err != nil {
		return err
	}
	if err := checkMap("properties", s.Properties); err != nil {
		return err
	}
	if err := checkMap("patternProperties", s.PatternProperties); err != nil {
		return err
	}
	if err := checkMap("dependentSchemas", s.DependentSchemas); err != nil {
		return err
	}
	if err := checkMap("dependencies", s.DependencySchemas); err != nil {
		return err
	}
	if err := checkSlice("prefixItems", s.PrefixItems); err != nil {
		return err
	}
	if err := checkSlice("items", s.ItemsArray); err != nil {
		return err
	}
	if err := checkSlice("allOf", s.AllOf); err != nil {
		return err
	}
	if err := checkSlice("anyOf", s.AnyOf); err != nil {
		return err
	}
	if err := checkSlice("oneOf", s.OneOf); err != nil {
		return err
	}
	for _, pair := range []struct {
		name string
		sub  *jsonschema.Schema
	}{
		{"items", s.Items},
		{"additionalItems", s.AdditionalItems},
		{"contains", s.Contains},
		{"unevaluatedItems", s.UnevaluatedItems},
		{"additionalProperties", s.AdditionalProperties},
		{"propertyNames", s.PropertyNames},
		{"unevaluatedProperties", s.UnevaluatedProperties},
		{"not", s.Not},
		{"if", s.If},
		{"then", s.Then},
		{"else", s.Else},
	} {
		if err := validateSupportedSchemaTree(pair.sub, path+"."+pair.name, visited); err != nil {
			return err
		}
	}
	return nil
}

func sanitizeOutputSchemaWireName(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= maxOutputSchemaWireNameLen {
			break
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return defaultOutputSchemaName
	}
	return out
}

// isStrictNativeSchema reports whether root conforms conservatively to OpenAI's
// strict:true JSON Schema subset: root must be a plain object, every object
// schema must set additionalProperties:false and require all its properties,
// and no strict-incompatible validation keywords may appear.
func isStrictNativeSchema(root *jsonschema.Schema) bool {
	if root == nil || root.Type != "object" || len(root.Types) > 0 {
		return false
	}
	return isStrictNativeSubschema(root, make(map[*jsonschema.Schema]bool))
}

func isStrictNativeSubschema(s *jsonschema.Schema, visited map[*jsonschema.Schema]bool) bool {
	if s == nil || visited[s] {
		return true
	}
	visited[s] = true

	// Reject keywords disallowed by OpenAI strict structured output mode.
	if s.MultipleOf != nil || s.Minimum != nil || s.Maximum != nil ||
		s.ExclusiveMinimum != nil || s.ExclusiveMaximum != nil ||
		s.MinLength != nil || s.MaxLength != nil || s.Pattern != "" ||
		len(s.PrefixItems) > 0 || len(s.ItemsArray) > 0 ||
		s.MinItems != nil || s.MaxItems != nil || s.AdditionalItems != nil ||
		s.UniqueItems || s.Contains != nil || s.MinContains != nil || s.MaxContains != nil ||
		s.UnevaluatedItems != nil ||
		s.MinProperties != nil || s.MaxProperties != nil ||
		len(s.DependentRequired) > 0 || len(s.PatternProperties) > 0 ||
		s.PropertyNames != nil || s.UnevaluatedProperties != nil ||
		len(s.AllOf) > 0 || len(s.OneOf) > 0 || s.Not != nil ||
		s.If != nil || s.Then != nil || s.Else != nil ||
		len(s.DependentSchemas) > 0 || len(s.DependencySchemas) > 0 || len(s.DependencyStrings) > 0 ||
		s.DynamicRef != "" || s.DynamicAnchor != "" {
		return false
	}

	isObject := s.Type == "object" || slices.Contains(s.Types, "object") || len(s.Properties) > 0
	if isObject {
		if !isFalseSchema(s.AdditionalProperties) {
			return false
		}
		for prop := range s.Properties {
			if !slices.Contains(s.Required, prop) {
				return false
			}
		}
		for _, propSchema := range s.Properties {
			if !isStrictNativeSubschema(propSchema, visited) {
				return false
			}
		}
	}
	if s.Items != nil && !isStrictNativeSubschema(s.Items, visited) {
		return false
	}
	for _, sub := range s.AnyOf {
		if !isStrictNativeSubschema(sub, visited) {
			return false
		}
	}
	for _, def := range s.Defs {
		if !isStrictNativeSubschema(def, visited) {
			return false
		}
	}
	for _, def := range s.Definitions {
		if !isStrictNativeSubschema(def, visited) {
			return false
		}
	}
	return true
}

func isFalseSchema(s *jsonschema.Schema) bool {
	if s == nil || s.Not == nil {
		return false
	}
	// In google/jsonschema-go, boolean schema `false` unmarshals as `{"not":{}}`
	// and marshals back to `false`.
	raw, err := json.Marshal(s)
	return err == nil && bytes.Equal(bytes.TrimSpace(raw), []byte("false"))
}

// validateNoDirectRefCycle rejects non-productive local $ref cycles (such as
// {"$ref":"#"} or mutually-referencing $defs that never descend into object
// properties or array items) so validation can never recurse infinitely.
func validateNoDirectRefCycle(_ *jsonschema.Schema, root map[string]any) error {
	var checkNode func(node map[string]any, ptr string) error
	checkNode = func(node map[string]any, ptr string) error {
		if node == nil {
			return nil
		}
		if _, hasRef := node["$ref"].(string); hasRef {
			seen := map[string]bool{ptr: true}
			cur := node
			for {
				ref, ok := cur["$ref"].(string)
				if !ok || !strings.HasPrefix(ref, "#") {
					break
				}
				if seen[ref] {
					return &ConfigError{
						Field:   "output_schema",
						Message: fmt.Sprintf("circular non-productive $ref cycle detected at %s -> %s", ptr, ref),
					}
				}
				seen[ref] = true
				target := resolveLocalJSONPointer(root, ref)
				if target == nil {
					break
				}
				cur = target
			}
		}
		for _, mapKey := range []string{"$defs", "definitions", "properties", "patternProperties", "dependentSchemas"} {
			if subMap, ok := node[mapKey].(map[string]any); ok {
				for k, v := range subMap {
					if child, ok := v.(map[string]any); ok {
						if err := checkNode(child, ptr+"/"+escapeJSONPointer(mapKey)+"/"+escapeJSONPointer(k)); err != nil {
							return err
						}
					}
				}
			}
		}
		for _, sliceKey := range []string{"allOf", "anyOf", "oneOf", "prefixItems"} {
			if arr, ok := node[sliceKey].([]any); ok {
				for i, v := range arr {
					if child, ok := v.(map[string]any); ok {
						if err := checkNode(child, fmt.Sprintf("%s/%s/%d", ptr, sliceKey, i)); err != nil {
							return err
						}
					}
				}
			}
		}
		for _, singleKey := range []string{"items", "additionalProperties", "additionalItems", "contains", "not", "if", "then", "else", "propertyNames", "unevaluatedProperties", "unevaluatedItems"} {
			if child, ok := node[singleKey].(map[string]any); ok {
				if err := checkNode(child, ptr+"/"+singleKey); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return checkNode(root, "#")
}

func resolveLocalJSONPointer(root map[string]any, ref string) map[string]any {
	if ref == "#" || ref == "#/" {
		return root
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	parts := strings.Split(ref[2:], "/")
	var cur any = root
	for _, p := range parts {
		unescaped := strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[unescaped]
		if !ok {
			return nil
		}
	}
	out, _ := cur.(map[string]any)
	return out
}

func escapeJSONPointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}
