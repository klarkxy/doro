package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	indexTimeout              = 2 * time.Second
	maxIndexedTools           = 512
	maxIndexBytes             = 512 << 10
	maxMCPDescriptionRawBytes = 320 + 4096
)

// The bridge may be shared by many VMs. Only the connection goroutine and
// explicit .tools() calls do I/O. Readers see immutable snapshots, including
// when a notification arrives during a refresh.
type toolIndex struct {
	mu       sync.Mutex
	revision uint64
	closed   bool
	expires  time.Time
	http     bool
	data     []mode.Operation
	changed  chan struct{}
}

func (x *toolIndex) snapshot() []mode.Operation {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.http && !x.closed && !x.expires.IsZero() && time.Now().After(x.expires) {
		return outdated(x.data)
	}
	return slices.Clone(x.data)
}

func outdated(data []mode.Operation) []mode.Operation {
	result := indexNotice("incomplete")
	for _, op := range data {
		if op.Source == "mcp" {
			op.Status = "unverified"
			result = append(result, op)
		}
	}
	return result
}

func (x *toolIndex) begin() uint64 {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.revision++
	return x.revision
}

func (x *toolIndex) publish(version uint64, data []mode.Operation) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.closed && version == x.revision {
		if len(data) == 1 && data[0].Source == "index" && len(x.data) > 0 {
			x.data = outdated(x.data)
		} else {
			x.data = data
		}
		if x.http {
			x.expires = time.Now().Add(5 * time.Minute)
		}
	}
}

func (x *toolIndex) invalidate(offline bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return
	}
	x.revision++
	x.closed = offline
	state := "incomplete"
	if offline {
		state = "offline"
	}
	if offline {
		x.data = indexNotice(state)
	} else {
		x.data = outdated(x.data)
	}
	if !offline {
		select {
		case x.changed <- struct{}{}:
		default:
		}
	}
}

func indexNotice(state string) []mode.Operation {
	msg := fmt.Sprintf("Tool directory incomplete. Check the module's tools() result directly. Index limits may omit tools even after refresh. tools() returns a list for up to %d pages, or {tools, partial: true} if more pages remain.", maxMCPToolsPages)
	if state == "offline" {
		msg = "Connection closed. Reconnect to refresh the tool directory."
	}
	return []mode.Operation{{Source: "index", Name: "tools", Status: state, Summary: msg}}
}

// Fetch on a bounded connection path, never from help/search. Notifications
// are coalesced. The session owns the lifetime of the watcher.
func (b *MCPBridge) watchTools(ctx context.Context, name string, entry mcpServerEntry) {
	refresh := func(parent context.Context) {
		deadline, cancel := context.WithTimeout(parent, indexTimeout)
		defer cancel()
		_, _ = b.fetchTools(deadline, name, entry, true)
	}
	refresh(ctx)
	lifetime, stop := context.WithCancel(context.Background())
	go func() {
		_ = entry.session.Wait()
		stop()
		entry.index.invalidate(true)
	}()
	go func() {
		for {
			select {
			case <-lifetime.Done():
				return
			case <-entry.index.changed:
				refresh(lifetime)
			}
		}
	}()
}

// Keep the original call signature and input schema ahead of optional help.
// As later tools arrive, shorten the last expanded entry first. The published
// snapshot retains only bounded, bridge-scrubbed structured metadata needed to
// apply per-window redactors before folding, clipping, or JSON encoding.
type toolIndexBuilder struct {
	ops     []mode.Operation
	compact []string       // fallback details for the expanded prefix of ops
	metas   []*mcpToolHelp // matching structured metadata for the expanded prefix of ops
	size    int
}

func (d *toolIndexBuilder) add(op mode.Operation, compact string) bool {
	return d.addWithMeta(op, compact, nil)
}

func (d *toolIndexBuilder) addWithMeta(op mode.Operation, compact string, meta *mcpToolHelp) bool {
	if len(d.ops) >= maxIndexedTools {
		return false
	}
	summarySize := len(op.Summary)
	if meta != nil && len(meta.rawDesc) > summarySize {
		summarySize = len(meta.rawDesc)
	}
	base := len(op.Name) + summarySize + len(compact)
	for d.size+base > maxIndexBytes && len(d.compact) > 0 {
		i := len(d.compact) - 1
		d.size -= len(d.ops[i].Detail) - len(d.compact[i])
		d.ops[i].Detail = d.compact[i]
		if d.metas[i] != nil {
			d.metas[i].compacted = true
			d.metas[i].outputSchema = nil
			d.metas[i].outputStatic = ""
		}
		d.compact = d.compact[:i]
		d.metas = d.metas[:i]
	}
	if d.size+base > maxIndexBytes {
		return false
	}
	d.size += base
	if extra := len(op.Detail) - len(compact); len(d.compact) == len(d.ops) && d.size+extra <= maxIndexBytes {
		d.compact = append(d.compact, compact)
		d.metas = append(d.metas, meta)
		d.size += extra
	} else {
		op.Detail = compact
		if meta != nil {
			meta.compacted = true
			meta.outputSchema = nil
			meta.outputStatic = ""
		}
	}
	d.ops = append(d.ops, op)
	return true
}

func (b *MCPBridge) fetchTools(ctx context.Context, name string, entry mcpServerEntry, indexOnly bool) (any, error) {
	version := entry.index.begin()
	var directory toolIndexBuilder
	complete := false
	defer func() {
		ops := directory.ops
		if !complete {
			ops = append(ops, indexNotice("incomplete")...)
		}
		entry.index.publish(version, ops)
	}()
	tools := []any{}
	seen := make(map[string]bool)
	var cursor string
	capped, omitted := false, false
	for page := 0; page < maxMCPToolsPages; page++ {
		res, e := entry.session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if e != nil {
			return nil, fmt.Errorf("mcp %q list tools: %s", name, b.redactErrorText(e.Error(), entry.rawURL, entry.redacted))
		}
		for _, t := range res.Tools {
			if t == nil || t.Name == "" {
				continue
			}
			if !indexOnly {
				schema, _ := normalizeWireValue(t.InputSchema)
				tools = append(tools, b.publicMetadata(entry, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": schema}))
			}
			if capped {
				continue
			}
			op, compact, meta, ok := b.describeToolWithMeta(name, entry, t)
			if !ok {
				omitted = true
				continue
			}
			capped = !directory.addWithMeta(op, compact, meta)
			if capped && indexOnly {
				return nil, nil
			}
		}
		if res.NextCursor == "" {
			complete = !capped && !omitted
			return tools, nil
		}
		cursor = res.NextCursor
		if len(cursor) > 1024 || seen[cursor] {
			return nil, fmt.Errorf("mcp %q: incomplete directory (repeated or oversized cursor)", name)
		}
		seen[cursor] = true
	}
	// A bare list means pagination finished. Keep the collected, scrubbed
	// prefix distinguishable from a complete listing without exposing cursors.
	return map[string]any{"tools": tools, "partial": true}, nil
}

// Scrub raw strings (including JSON keys) before escaping or clipping.
func (b *MCPBridge) publicMetadata(entry mcpServerEntry, v any) any {
	return mapMetadataStrings(v, func(s string) string {
		return b.redactErrorText(s, entry.rawURL, "[endpoint]")
	})
}

func mapMetadataStrings(v any, clean func(string) string) any {
	switch val := v.(type) {
	case string:
		return clean(val)
	case []any:
		result := make([]any, len(val))
		for i, el := range val {
			result[i] = mapMetadataStrings(el, clean)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(val))
		keys := slices.Sorted(maps.Keys(val))
		// Keep untouched public keys ahead of redacted keys so secret key
		// collisions never randomly drop or overwrite a public field definition.
		for _, k := range keys {
			if clean(k) == k {
				result[k] = mapMetadataStrings(val[k], clean)
			}
		}
		for _, k := range keys {
			ck := clean(k)
			if ck == k {
				continue
			}
			if _, exists := result[ck]; !exists {
				result[ck] = mapMetadataStrings(val[k], clean)
			}
		}
		return result
	}
	return v
}

func noToolListTTL(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		// A pre-notification request may finish after the SDK invalidates its
		// cache. Keep one authoritative cache with generation checks instead.
		if page, ok := result.(*mcp.ListToolsResult); ok && page != nil {
			page.TTLMs = 0
		}
		return result, err
	}
}

type mcpToolHelp struct {
	call         string
	effects      string
	maxBytes     int
	rawDesc      string
	descOmitted  bool
	inputSchema  any
	inputStatic  string
	outputSchema any
	outputStatic string
	compacted    bool
}

func formatMCPDescription(text string) string {
	return strings.Clone(secrets.TruncateUTF8Bytes(strings.Join(strings.Fields(text), " "), 320))
}

func formatMCPCompactDetail(call, input string) string {
	return fmt.Sprintf("Call: %s\nInput schema (downstream data): %s", call, input)
}

func formatMCPFullDetail(effects string, maxBytes int, input, output, call string) string {
	return fmt.Sprintf(`Arguments are an object (default {}). Unspecified defaults and permissions are unknown. Side effects (untrusted hint): %s.
Returns structured data, text, mixed content or null. Above %d bytes, check for [truncated] or a truncated preview. Errors reject.
Input schema (downstream data): %s
Output schema (downstream data): %s
Example with authorized inputs.args:
const args = Object.prototype.hasOwnProperty.call(inputs, "args") ? inputs.args : undefined
if (args == null) return "Supply inputs.args"
return await %s`, effects, maxBytes, input, output, call)
}

func marshalMCPSchema(v any, oversized string) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "unknown"
	}
	if len(raw) > 4096 {
		return oversized
	}
	return string(raw)
}

func (h *mcpToolHelp) formatSummary(redact func(string) string) (string, bool) {
	if h.descOmitted {
		return "", true
	}
	text := h.rawDesc
	if redact != nil && text != "" {
		text = redact(text)
	}
	return formatMCPDescription(text), false
}

func (h *mcpToolHelp) formatDetail(redact func(string) string) string {
	input := h.inputStatic
	if h.inputSchema != nil && redact != nil {
		input = marshalMCPSchema(mapMetadataStrings(h.inputSchema, redact), "large schema, inspect the module's tools() result")
	}
	if h.compacted {
		return formatMCPCompactDetail(h.call, input)
	}
	output := h.outputStatic
	if h.outputSchema != nil && redact != nil {
		output = marshalMCPSchema(mapMetadataStrings(h.outputSchema, redact), "unknown (large schema)")
	}
	return formatMCPFullDetail(h.effects, h.maxBytes, input, output, h.call)
}

func (b *MCPBridge) describeTool(service string, entry mcpServerEntry, t *mcp.Tool) (mode.Operation, string, bool) {
	op, compact, _, ok := b.describeToolWithMeta(service, entry, t)
	return op, compact, ok
}

func (b *MCPBridge) describeToolWithMeta(service string, entry mcpServerEntry, t *mcp.Tool) (mode.Operation, string, *mcpToolHelp, bool) {
	clean := func(s string) string { return b.redactErrorText(s, entry.rawURL, "[endpoint]") }
	if len(t.Name) > 256 || t.Name != clean(t.Name) || strings.TrimSpace(t.Name) != t.Name {
		return mode.Operation{}, "", nil, false
	}
	rawDesc := clean(t.Description)
	summary := formatMCPDescription(rawDesc)
	effects := "unknown"
	if a := t.Annotations; a != nil {
		switch {
		case a.ReadOnlyHint:
			effects = "read-only hint"
		case a.DestructiveHint != nil && *a.DestructiveHint:
			effects = "potentially destructive"
		case a.DestructiveHint != nil:
			effects = "additive changes possible"
		}
	}
	jsName, _ := json.Marshal(t.Name)
	inputSchema, input := b.prepareSchema(entry, t.InputSchema, "large schema, inspect the module's tools() result")
	outputSchema, output := b.prepareSchema(entry, t.OutputSchema, "unknown (large schema)")
	call := fmt.Sprintf("require(%q).call(%s, args)", "mcp/"+service, jsName)
	compact := formatMCPCompactDetail(call, input)
	detail := formatMCPFullDetail(effects, b.maxBytes(), input, output, call)
	meta := &mcpToolHelp{
		call:         call,
		effects:      effects,
		maxBytes:     b.maxBytes(),
		inputSchema:  inputSchema,
		inputStatic:  input,
		outputSchema: outputSchema,
		outputStatic: output,
	}
	if len(rawDesc) > maxMCPDescriptionRawBytes {
		meta.descOmitted = true
	} else {
		meta.rawDesc = strings.Clone(rawDesc)
	}
	return mode.Operation{
		Name:          t.Name,
		Source:        "mcp",
		Summary:       summary,
		Status:        "listed",
		Detail:        detail,
		FormatSummary: meta.formatSummary,
		FormatDetail:  meta.formatDetail,
	}, compact, meta, true
}

// Schemas are untrusted data. Scrub keys and values before encoding and
// omit an oversized schema as a whole rather than showing invalid JSON.
func (b *MCPBridge) prepareSchema(entry mcpServerEntry, schema any, oversized string) (any, string) {
	if schema == nil {
		return nil, "unknown"
	}
	normalized, err := normalizeWireValue(schema)
	if err != nil || normalized == nil {
		return nil, "unknown"
	}
	scrubbed := b.publicMetadata(entry, normalized)
	raw, err := json.Marshal(scrubbed)
	if err != nil {
		return nil, "unknown"
	}
	if len(raw) > 4096 {
		return nil, oversized
	}
	return scrubbed, string(raw)
}
