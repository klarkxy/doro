package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultMCPConnectTimeout = 15 * time.Second
	maxMCPConnectConcurrency = 8
	// DefaultMaxMCPResultBytes is the default per-call result size safety valve (16 MiB).
	DefaultMaxMCPResultBytes = 16 * 1024 * 1024
	maxMCPToolsPages         = 32
)

// MCPBridgeOptions configures downstream MCP bridge behavior.
type MCPBridgeOptions struct {
	// ChildEnv attaches recursion-guard markers to stdio MCP subprocesses.
	ChildEnv func([]string) []string
	// MaxResultBytes caps a single MCP tool result payload (defaults to DefaultMaxMCPResultBytes when <= 0).
	MaxResultBytes int
	// Secrets optionally scrubs doro API keys from stdio MCP subprocess environments
	// and redacts registered key literals from returned text/errors.
	Secrets *secrets.SecretScrubber
	// Approval optionally sets a default dispatch-time confirmation engine for
	// downstream MCP tool calls. A per-turn approval.FromContext(ctx) overrides it.
	Approval *approval.Engine
}

// MCPServerSpec describes one downstream MCP server to mount into doro mode.
// Either URL (Streamable HTTP) or Command (stdio subprocess) must be set.
type MCPServerSpec struct {
	Name    string   `json:"name"`
	URL     string   `json:"url,omitempty"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
}

// RedactedEndpoint returns a secret-free description of the server endpoint for diagnostics
// and --show-config output (stripping userinfo and query parameters from HTTP URLs).
func (s MCPServerSpec) RedactedEndpoint() string {
	if strings.TrimSpace(s.URL) != "" {
		u, err := url.Parse(s.URL)
		if err != nil {
			return "<invalid-url>"
		}
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	if strings.TrimSpace(s.Command) != "" {
		return "stdio:" + s.Command
	}
	return ""
}

// ParseMCPServerSpec parses a CLI `--mcp-server` value of the form:
//   - `<name>=http://host:port/path` or `<name>=https://host/path` (Streamable HTTP)
//   - `<name>=stdio:<command> [args...]` (stdio subprocess)
func ParseMCPServerSpec(raw string) (MCPServerSpec, error) {
	raw = strings.TrimSpace(raw)
	name, target, ok := strings.Cut(raw, "=")
	if !ok {
		return MCPServerSpec{}, fmt.Errorf("invalid --mcp-server %q: expected <name>=<url> or <name>=stdio:<cmd>", raw)
	}
	name = strings.TrimSpace(name)
	target = strings.TrimSpace(target)
	if !isValidServerName(name) {
		return MCPServerSpec{}, fmt.Errorf("invalid --mcp-server name %q (must start with a-z/0-9 and contain only a-z, 0-9, '-', '_')", name)
	}
	if target == "" {
		return MCPServerSpec{}, fmt.Errorf("invalid --mcp-server %q: endpoint must not be empty", name)
	}

	if cmdSpec, isStdio := strings.CutPrefix(target, "stdio:"); isStdio {
		fields := strings.Fields(strings.TrimSpace(cmdSpec))
		if len(fields) == 0 {
			return MCPServerSpec{}, fmt.Errorf("invalid --mcp-server %q: stdio command must not be empty", name)
		}
		return MCPServerSpec{
			Name:    name,
			Command: fields[0],
			Args:    fields[1:],
		}, nil
	}

	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return MCPServerSpec{}, fmt.Errorf("invalid --mcp-server %q: expected http(s):// URL or stdio:<cmd>", name)
	}
	if u.User != nil {
		return MCPServerSpec{}, fmt.Errorf("invalid --mcp-server %q: URL must not embed credentials in userinfo", name)
	}

	return MCPServerSpec{
		Name: name,
		URL:  target,
	}, nil
}

// ParseMCPServerSpecs parses and validates a slice of `--mcp-server` strings, rejecting duplicate names.
func ParseMCPServerSpecs(rawSpecs []string) ([]MCPServerSpec, error) {
	if len(rawSpecs) == 0 {
		return nil, nil
	}
	out := make([]MCPServerSpec, 0, len(rawSpecs))
	seen := make(map[string]bool, len(rawSpecs))
	for _, raw := range rawSpecs {
		spec, err := ParseMCPServerSpec(raw)
		if err != nil {
			return nil, err
		}
		if seen[spec.Name] {
			return nil, fmt.Errorf("duplicate --mcp-server name %q", spec.Name)
		}
		seen[spec.Name] = true
		out = append(out, spec)
	}
	return out, nil
}

type mcpServerEntry struct {
	session  *mcp.ClientSession
	index    *toolIndex
	rawURL   string
	redacted string
}

// MCPBridge holds active client sessions to one or more downstream MCP servers
// and exposes them as `require("mcp")` and `require("mcp/<name>")`.
type MCPBridge struct {
	mu             sync.RWMutex
	sessions       map[string]mcpServerEntry
	names          []string
	maxResultBytes int
	secrets        *secrets.SecretScrubber
	approval       *approval.Engine
	closed         bool

	closeOnce sync.Once
}

// ConnectMCPBridge connects to all configured downstream MCP servers using default options.
// If any connection fails, all already-established sessions are closed before returning the error.
func ConnectMCPBridge(ctx context.Context, specs []MCPServerSpec, childEnv func([]string) []string) (*MCPBridge, error) {
	return ConnectMCPBridgeWithOptions(ctx, specs, MCPBridgeOptions{
		ChildEnv: childEnv,
	})
}

// ConnectMCPBridgeWithOptions connects to all configured downstream MCP servers with explicit options.
// If any connection fails, all already-established sessions are closed before returning the error.
func ConnectMCPBridgeWithOptions(ctx context.Context, specs []MCPServerSpec, opts MCPBridgeOptions) (*MCPBridge, error) {
	maxBytes := opts.MaxResultBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxMCPResultBytes
	}
	scrubber := opts.Secrets
	if scrubber == nil {
		scrubber = secrets.NewSecretScrubberFromEnv(os.Environ())
	}

	if len(specs) == 0 {
		return &MCPBridge{
			sessions:       make(map[string]mcpServerEntry),
			names:          []string{},
			maxResultBytes: maxBytes,
			secrets:        scrubber,
			approval:       opts.Approval,
		}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	childEnv := opts.ChildEnv
	if childEnv == nil {
		childEnv = defaultNestedChildEnv
	}

	type preparedMCPServer struct {
		spec      MCPServerSpec
		transport mcp.Transport
		redacted  string
	}
	prepared := make([]preparedMCPServer, len(specs))
	seen := make(map[string]struct{}, len(specs))
	for i, spec := range specs {
		if !isValidServerName(spec.Name) {
			return nil, fmt.Errorf("invalid MCP server name %q", spec.Name)
		}
		if _, dup := seen[spec.Name]; dup {
			return nil, fmt.Errorf("duplicate MCP server name %q", spec.Name)
		}
		seen[spec.Name] = struct{}{}

		transport, err := buildMCPTransport(spec, childEnv, scrubber)
		if err != nil {
			return nil, err
		}
		prepared[i] = preparedMCPServer{
			spec:      spec,
			transport: transport,
			redacted:  spec.RedactedEndpoint(),
		}
	}

	formatConnectErr := func(p preparedMCPServer, err error) error {
		return fmt.Errorf("connect downstream MCP server %q (%s): %s", p.spec.Name, p.redacted, scrubber.Redact(redactURLInText(err.Error(), p.spec.URL, p.redacted)))
	}
	if err := ctx.Err(); err != nil {
		return nil, formatConnectErr(prepared[0], err)
	}

	groupCtx, cancelGroup := context.WithCancel(ctx)
	defer cancelGroup()

	sem := make(chan struct{}, maxMCPConnectConcurrency)
	bridge := &MCPBridge{
		sessions:       make(map[string]mcpServerEntry, len(prepared)),
		names:          make([]string, 0, len(prepared)),
		maxResultBytes: maxBytes,
		secrets:        scrubber,
		approval:       opts.Approval,
	}
	sessions := make([]*mcp.ClientSession, len(prepared))
	indices := make([]*toolIndex, len(prepared))

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancelGroup()
		})
	}

	for i, item := range prepared {
		wg.Add(1)
		go func(idx int, p preparedMCPServer) {
			defer wg.Done()

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-groupCtx.Done():
				recordErr(formatConnectErr(p, groupCtx.Err()))
				return
			}

			if err := groupCtx.Err(); err != nil {
				recordErr(formatConnectErr(p, err))
				return
			}

			connCtx, cancel := context.WithTimeout(groupCtx, defaultMCPConnectTimeout)
			index := &toolIndex{changed: make(chan struct{}, 1), http: p.spec.URL != ""}
			indices[idx] = index
			client := mcp.NewClient(&mcp.Implementation{
				Name:    "doro-mcp-bridge",
				Version: "v0.1.0",
			}, &mcp.ClientOptions{ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { index.invalidate(false) }})
			client.AddSendingMiddleware(noToolListTTL)
			cs, err := client.Connect(connCtx, p.transport, nil)
			cancel()
			if err != nil {
				recordErr(formatConnectErr(p, err))
				return
			}
			sessions[idx] = cs
		}(i, item)
	}
	wg.Wait()

	if firstErr != nil {
		opened := make([]*mcp.ClientSession, 0, len(sessions))
		for _, cs := range sessions {
			if cs != nil {
				opened = append(opened, cs)
			}
		}
		_ = closeSessionsConcurrently(opened)
		return nil, firstErr
	}

	for i, p := range prepared {
		bridge.sessions[p.spec.Name] = mcpServerEntry{
			session:  sessions[i],
			index:    indices[i],
			rawURL:   p.spec.URL,
			redacted: p.redacted,
		}
		bridge.names = append(bridge.names, p.spec.Name)
	}

	slices.Sort(bridge.names)
	// Indexing cannot consume a handshake slot. Share one deadline across
	// all sources, including those waiting for an indexing slot.
	warm, cancelWarm := context.WithTimeout(ctx, indexTimeout)
	defer cancelWarm()
	for _, name := range bridge.names {
		entry := bridge.sessions[name]
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-warm.Done():
			}
			bridge.watchTools(warm, name, entry)
		})
	}
	wg.Wait()
	return bridge, nil
}

func buildMCPTransport(spec MCPServerSpec, childEnv func([]string) []string, scrubber *secrets.SecretScrubber) (mcp.Transport, error) {
	if strings.TrimSpace(spec.URL) != "" {
		return &mcp.StreamableClientTransport{
			Endpoint:             spec.URL,
			DisableStandaloneSSE: true,
		}, nil
	}
	if strings.TrimSpace(spec.Command) != "" {
		cmd := exec.Command(spec.Command, spec.Args...)
		rawEnv := os.Environ()
		if scrubber != nil {
			scrubber.AddFromEnv(rawEnv)
			cmd.Env = scrubber.ScrubEnv(childEnv(rawEnv))
		} else {
			cmd.Env = childEnv(rawEnv)
		}
		return &mcp.CommandTransport{Command: cmd}, nil
	}
	return nil, fmt.Errorf("MCP server %q has neither URL nor Command configured", spec.Name)
}

// Servers returns the sorted list of mounted downstream MCP server names.
func (b *MCPBridge) Servers() []string {
	if b == nil {
		return []string{}
	}
	b.mu.RLock()
	out := slices.Clone(b.names)
	b.mu.RUnlock()
	return out
}

// Register registers `require("mcp")` and `require("mcp/<name>")` onto reg.
func (b *MCPBridge) Register(reg *mode.StaticRegistry) error {
	if b == nil || len(b.names) == 0 {
		return nil
	}

	rootExports := map[string]any{
		"servers": mode.NewSyncFunc("mcp.servers", func(_ context.Context, _ []any) (any, error) {
			names := b.Servers()
			out := make([]any, len(names))
			for i, n := range names {
				out[i] = n
			}
			return out, nil
		}),
		"tools": mode.NewFunc("mcp.tools", debuglog.Measure("mcp.tools", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: mcp.tools(serverName) requires serverName", mode.ErrInvalidArgument)
			}
			serverName, ok := args[0].(string)
			if !ok || strings.TrimSpace(serverName) == "" {
				return nil, fmt.Errorf("%w: mcp.tools serverName must be a non-empty string", mode.ErrInvalidArgument)
			}
			return b.listTools(ctx, strings.TrimSpace(serverName))
		})),
		"call": mode.NewFunc("mcp.call", debuglog.Measure("mcp.call", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 2 {
				return nil, fmt.Errorf("%w: mcp.call(serverName, toolName, args?) requires serverName and toolName", mode.ErrInvalidArgument)
			}
			serverName, ok := args[0].(string)
			if !ok || strings.TrimSpace(serverName) == "" {
				return nil, fmt.Errorf("%w: mcp.call serverName must be a non-empty string", mode.ErrInvalidArgument)
			}
			toolName, ok := args[1].(string)
			if !ok || strings.TrimSpace(toolName) == "" {
				return nil, fmt.Errorf("%w: mcp.call toolName must be a non-empty string", mode.ErrInvalidArgument)
			}
			var callArgs map[string]any
			if len(args) >= 3 && args[2] != nil {
				m, ok := args[2].(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%w: mcp.call args must be an object", mode.ErrInvalidArgument)
				}
				callArgs = m
			}
			return b.callTool(ctx, strings.TrimSpace(serverName), strings.TrimSpace(toolName), callArgs)
		})),
	}

	if err := reg.RegisterNative("mcp", rootExports); err != nil {
		return fmt.Errorf("register mcp module: %w", err)
	}

	for _, name := range b.Servers() {
		serverName := name
		modExports := map[string]any{
			"name": serverName,
			"tools": mode.NewFunc("mcp/"+serverName+".tools", debuglog.Measure("mcp.tools", func(ctx context.Context, _ []any) (any, error) {
				return b.listTools(ctx, serverName)
			})),
			"call": mode.NewFunc("mcp/"+serverName+".call", debuglog.Measure("mcp.call", func(ctx context.Context, args []any) (any, error) {
				if len(args) < 1 {
					return nil, fmt.Errorf("%w: mcp/%s.call(toolName, args?) requires toolName", mode.ErrInvalidArgument, serverName)
				}
				toolName, ok := args[0].(string)
				if !ok || strings.TrimSpace(toolName) == "" {
					return nil, fmt.Errorf("%w: toolName must be a non-empty string", mode.ErrInvalidArgument)
				}
				var callArgs map[string]any
				if len(args) >= 2 && args[1] != nil {
					m, ok := args[1].(map[string]any)
					if !ok {
						return nil, fmt.Errorf("%w: args must be an object", mode.ErrInvalidArgument)
					}
					callArgs = m
				}
				return b.callTool(ctx, serverName, strings.TrimSpace(toolName), callArgs)
			})),
		}
		entry, err := b.getSession(serverName)
		if err != nil {
			return err
		}
		if err := reg.RegisterModule(mode.NativeModule{Name: "mcp/" + serverName, Exports: modExports, Discover: entry.index.snapshot}); err != nil {
			return fmt.Errorf("register mcp/%s module: %w", serverName, err)
		}
	}

	return nil
}

// Close terminates all downstream MCP client sessions cleanly. Safe to call repeatedly.
func (b *MCPBridge) Close() error {
	if b == nil {
		return nil
	}
	var closeErr error
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		sessions := make([]*mcp.ClientSession, 0, len(b.sessions))
		for k, entry := range b.sessions {
			entry.index.invalidate(true)
			sessions = append(sessions, entry.session)
			delete(b.sessions, k)
		}
		b.mu.Unlock()

		closeErr = closeSessionsConcurrently(sessions)
	})
	return closeErr
}

func closeSessionsConcurrently(sessions []*mcp.ClientSession) error {
	switch len(sessions) {
	case 0:
		return nil
	case 1:
		return sessions[0].Close()
	}
	errs := make([]error, len(sessions))
	var wg sync.WaitGroup
	for i, cs := range sessions {
		wg.Add(1)
		go func(idx int, s *mcp.ClientSession) {
			defer wg.Done()
			errs[idx] = s.Close()
		}(i, cs)
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (b *MCPBridge) getSession(serverName string) (mcpServerEntry, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return mcpServerEntry{}, errors.New("mcp bridge is closed")
	}
	entry, ok := b.sessions[serverName]
	if !ok {
		return mcpServerEntry{}, fmt.Errorf("unknown downstream MCP server %q (available: %s)", serverName, strings.Join(b.names, ", "))
	}
	return entry, nil
}

func (b *MCPBridge) listTools(ctx context.Context, serverName string) (any, error) {
	entry, err := b.getSession(serverName)
	if err != nil {
		return nil, err
	}

	return b.fetchTools(ctx, serverName, entry, false)
}

// SetApprovalEngine updates the fallback dispatch-time approval engine for downstream calls.
func (b *MCPBridge) SetApprovalEngine(eng *approval.Engine) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.approval = eng
	b.mu.Unlock()
}

func (b *MCPBridge) approvalEngine(ctx context.Context) *approval.Engine {
	if eng := approval.FromContext(ctx); eng != nil {
		return eng
	}
	if b == nil {
		return nil
	}
	b.mu.RLock()
	eng := b.approval
	b.mu.RUnlock()
	return eng
}

func (b *MCPBridge) callTool(ctx context.Context, serverName, toolName string, args map[string]any) (any, error) {
	entry, err := b.getSession(serverName)
	if err != nil {
		return nil, err
	}

	if args == nil {
		args = map[string]any{}
	}

	target := "mcp/" + serverName + "." + toolName
	rh := receipts.FromContext(ctx).Attempt(receipts.KindMCPCall, true, target)

	if eng := b.approvalEngine(ctx); eng != nil {
		detail := formatMCPApprovalDetail(args, b.secrets, eng.Redactor)
		if err := eng.Check(ctx, approval.Action{
			Kind:     approval.ActionMCPCall,
			Mutating: true,
			Target:   target,
			Detail:   detail,
		}, rh); err != nil {
			return nil, err
		}
	}

	rh.MarkStarted(nil)
	res, err := entry.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
	if err != nil {
		if ctx.Err() == nil && entry.index.http {
			entry.index.invalidate(false)
		}
		safeMsg := b.redactErrorText(err.Error(), entry.rawURL, entry.redacted)
		// Once CallTool was dispatched, cancellation or deadline expiration leaves
		// downstream side effects unconfirmed: keep receipt in StatusStarted so
		// Collector.Finalize(true) records StatusUnknown + HasUnknownWrite=true.
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			rh.MarkFailed("mcp_error", safeMsg, nil)
		}
		return nil, fmt.Errorf("mcp %q tool %q: %s", serverName, toolName, safeMsg)
	}
	if res == nil {
		rh.MarkCompleted(nil, nil)
		return nil, nil
	}
	if res.IsError {
		msg := extractMCPText(res.Content)
		if msg == "" {
			msg = "downstream MCP tool returned error"
		}
		if b.secrets != nil {
			msg = b.secrets.Redact(msg)
		}
		if len(msg) > 4096 {
			msg = string(secrets.TruncateUTF8Bytes([]byte(msg), 4096)) + "..."
		}
		rh.MarkFailed("tool_error", msg, nil)
		return nil, fmt.Errorf("mcp %q tool %q error: %s", serverName, toolName, msg)
	}

	if res.StructuredContent != nil {
		val, err := normalizeWireValue(res.StructuredContent)
		if err != nil {
			rh.MarkFailed("decode_error", err.Error(), nil)
			return nil, fmt.Errorf("mcp %q tool %q decode result: %w", serverName, toolName, err)
		}
		val = redactWireValue(val, b.secrets)
		capped, err := b.capResultSize(val, serverName, toolName)
		if err != nil {
			rh.MarkFailed("decode_error", err.Error(), nil)
			return nil, err
		}
		rh.MarkCompleted(nil, nil)
		return capped, nil
	}

	if len(res.Content) == 0 {
		rh.MarkCompleted(nil, nil)
		return nil, nil
	}

	// If all content items are TextContent, return bounded text directly.
	allText := true
	var textParts []string
	for _, c := range res.Content {
		tc, ok := c.(*mcp.TextContent)
		if !ok {
			allText = false
			break
		}
		textParts = append(textParts, tc.Text)
	}
	if allText {
		joined := strings.Join(textParts, "\n")
		if b.secrets != nil {
			joined = b.secrets.Redact(joined)
		}
		if len(joined) > b.maxBytes() {
			joined = string(secrets.TruncateUTF8Bytes([]byte(joined), b.maxBytes())) + "\n...[truncated]"
		}
		rh.MarkCompleted(nil, nil)
		return joined, nil
	}

	// Mixed content: serialize via JSON, normalize, and redact before capping size.
	normalized, err := normalizeWireValue(res.Content)
	if err != nil {
		rh.MarkFailed("decode_error", err.Error(), nil)
		return nil, fmt.Errorf("mcp %q tool %q decode content: %w", serverName, toolName, err)
	}
	normalized = redactWireValue(normalized, b.secrets)
	capped, err := b.capResultSize(normalized, serverName, toolName)
	if err != nil {
		rh.MarkFailed("decode_error", err.Error(), nil)
		return nil, err
	}
	rh.MarkCompleted(nil, nil)
	return capped, nil
}

const (
	maxMCPApprovalDetailBytes = 448
	maxMCPApprovalFinalBytes  = 512
	maxMCPArgKeyBytes         = 48
	maxMCPArgValueBytes       = 96
	maxMCPNestedValueBytes    = 128
	maxMCPArgDepth            = 3
)

func formatMCPApprovalDetail(args map[string]any, scrubbers ...*secrets.SecretScrubber) string {
	if len(args) == 0 {
		return "args={}"
	}
	scrub := func(s string) string {
		return scrubMCPApprovalText(s, scrubbers...)
	}
	summary := formatMCPApprovalMap(args, 0, maxMCPApprovalDetailBytes-len("args="), scrub)
	detail := scrub("args=" + summary)
	if len(detail) > maxMCPApprovalFinalBytes {
		detail = secrets.TruncateUTF8Bytes(detail, maxMCPApprovalFinalBytes-3) + "..."
	}
	return detail
}

func scrubMCPApprovalText(s string, scrubbers ...*secrets.SecretScrubber) string {
	for pass := 0; pass < 4; pass++ {
		next := s
		for _, sc := range scrubbers {
			if sc != nil {
				next = sc.RedactOverlapping(next)
			}
		}
		if next == s {
			return s
		}
		s = next
	}
	return s
}

func formatMCPApprovalMap(m map[string]any, depth int, maxBytes int, scrub func(string) string) string {
	if len(m) == 0 {
		return "{}"
	}
	if depth >= maxMCPArgDepth {
		return fmt.Sprintf("{...%d keys}", len(m))
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var buf strings.Builder
	buf.WriteByte('{')
	for i, k := range keys {
		safeKey := formatMCPApprovalKey(k, scrub)
		var valStr string
		if isSensitiveMCPArgKey(k) {
			valStr = secrets.SecretMask
		} else {
			valStr = formatMCPApprovalValue(m[k], depth+1, scrub)
		}
		entry := safeKey + "=" + valStr
		sep := ""
		if i > 0 {
			sep = ", "
		}
		// Reserve space for closing "}" (and ", +N more}" when more keys follow).
		remainingAfter := len(keys) - i - 1
		reserve := 1
		if remainingAfter > 0 {
			reserve = len(fmt.Sprintf(", +%d more}", remainingAfter))
		}
		if buf.Len()+len(sep)+len(entry)+reserve > maxBytes {
			if i > 0 {
				buf.WriteString(fmt.Sprintf(", +%d more}", len(keys)-i))
				return buf.String()
			}
			// Even the first entry exceeds maxBytes; bound it cleanly.
			avail := maxBytes - buf.Len() - len("...}")
			if remainingAfter > 0 {
				avail = maxBytes - buf.Len() - len(fmt.Sprintf("..., +%d more}", remainingAfter))
			}
			if avail < 16 {
				avail = 16
			}
			buf.WriteString(secrets.TruncateUTF8Bytes(entry, avail))
			if remainingAfter > 0 {
				buf.WriteString(fmt.Sprintf("..., +%d more}", remainingAfter))
			} else {
				buf.WriteString("...}")
			}
			return buf.String()
		}
		buf.WriteString(sep)
		buf.WriteString(entry)
	}
	buf.WriteByte('}')
	return buf.String()
}

func formatMCPApprovalSlice(items []any, depth int, maxBytes int, scrub func(string) string) string {
	if len(items) == 0 {
		return "[]"
	}
	if depth >= maxMCPArgDepth {
		return fmt.Sprintf("[...%d items]", len(items))
	}
	var buf strings.Builder
	buf.WriteByte('[')
	for i, item := range items {
		valStr := formatMCPApprovalValue(item, depth+1, scrub)
		sep := ""
		if i > 0 {
			sep = ", "
		}
		remainingAfter := len(items) - i - 1
		reserve := 1
		if remainingAfter > 0 {
			reserve = len(fmt.Sprintf(", +%d more]", remainingAfter))
		}
		if buf.Len()+len(sep)+len(valStr)+reserve > maxBytes {
			if i > 0 {
				buf.WriteString(fmt.Sprintf(", +%d more]", len(items)-i))
				return buf.String()
			}
			avail := maxBytes - buf.Len() - len("...]")
			if remainingAfter > 0 {
				avail = maxBytes - buf.Len() - len(fmt.Sprintf("..., +%d more]", remainingAfter))
			}
			if avail < 16 {
				avail = 16
			}
			buf.WriteString(secrets.TruncateUTF8Bytes(valStr, avail))
			if remainingAfter > 0 {
				buf.WriteString(fmt.Sprintf("..., +%d more]", remainingAfter))
			} else {
				buf.WriteString("...]")
			}
			return buf.String()
		}
		buf.WriteString(sep)
		buf.WriteString(valStr)
	}
	buf.WriteByte(']')
	return buf.String()
}

func formatMCPApprovalValue(v any, depth int, scrub func(string) string) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case json.Number:
		return scrub(x.String())
	case string:
		redacted := scrub(x)
		if secrets.DetectSecretValue(redacted) {
			return secrets.SecretMask
		}
		quoted := scrub(strconv.Quote(redacted))
		return truncateQuotedSummary(quoted, maxMCPArgValueBytes)
	case map[string]any:
		return formatMCPApprovalMap(x, depth, maxMCPNestedValueBytes, scrub)
	case []any:
		return formatMCPApprovalSlice(x, depth, maxMCPNestedValueBytes, scrub)
	default:
		if depth < maxMCPArgDepth {
			if norm, err := normalizeWireValue(v); err == nil {
				switch norm.(type) {
				case nil, bool, int64, float64, string, map[string]any, []any:
					return formatMCPApprovalValue(norm, depth, scrub)
				}
			}
		}
		redacted := scrub(fmt.Sprint(v))
		if secrets.DetectSecretValue(redacted) {
			return secrets.SecretMask
		}
		quoted := scrub(strconv.Quote(redacted))
		return truncateQuotedSummary(quoted, maxMCPArgValueBytes)
	}
}

func formatMCPApprovalKey(key string, scrub func(string) string) string {
	safe := scrub(key)
	if isPlainMCPArgKey(safe) {
		return safe
	}
	quoted := scrub(strconv.Quote(safe))
	return truncateQuotedSummary(quoted, maxMCPArgKeyBytes)
}

func isPlainMCPArgKey(s string) bool {
	if s == "" || len(s) > maxMCPArgKeyBytes {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func isSensitiveMCPArgKey(key string) bool {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"))
	if norm == "" {
		return false
	}
	if secrets.IsSecretEnvVar(norm) || secrets.DetectSecretEnvName(norm) {
		return true
	}
	switch norm {
	case "AUTHORIZATION", "AUTH", "COOKIE", "SET_COOKIE", "CREDENTIAL", "CREDENTIALS", "BEARER":
		return true
	}
	for _, suffix := range []string{"_AUTHORIZATION", "_COOKIE", "_CREDENTIAL", "_CREDENTIALS", "_BEARER"} {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func truncateQuotedSummary(quoted string, maxBytes int) string {
	if len(quoted) <= maxBytes {
		return quoted
	}
	if maxBytes <= 5 {
		return `"..."`
	}
	prefix := secrets.TruncateUTF8Bytes(quoted, maxBytes-4)
	backslashes := 0
	for i := len(prefix) - 1; i >= 0 && prefix[i] == '\\'; i-- {
		backslashes++
	}
	if backslashes%2 == 1 {
		prefix = prefix[:len(prefix)-1]
	}
	return prefix + `..."`
}

func extractMCPText(content []mcp.Content) string {
	var parts []string
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok && tc.Text != "" {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// normalizeWireValue converts arbitrary JSON-serializable values (including json.Number
// and SDK structs) into plain Go primitives accepted by doro mode's host boundary.
func normalizeWireValue(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	return convertJSONNumbers(parsed), nil
}

func convertJSONNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil && i >= mode.MinSafeInteger && i <= mode.MaxSafeInteger {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = convertJSONNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = convertJSONNumbers(val)
		}
		return out
	default:
		return x
	}
}

func (b *MCPBridge) maxBytes() int {
	if b != nil && b.maxResultBytes > 0 {
		return b.maxResultBytes
	}
	return DefaultMaxMCPResultBytes
}

func (b *MCPBridge) redactErrorText(msg, rawURL, redacted string) string {
	out := redactURLInText(msg, rawURL, redacted)
	if b != nil && b.secrets != nil {
		out = b.secrets.Redact(out)
	}
	return out
}

func redactWireValue(v any, scrubber *secrets.SecretScrubber) any {
	if scrubber == nil || v == nil {
		return v
	}
	switch x := v.(type) {
	case string:
		return scrubber.Redact(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[scrubber.Redact(k)] = redactWireValue(val, scrubber)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = redactWireValue(val, scrubber)
		}
		return out
	default:
		return x
	}
}

func (b *MCPBridge) capResultSize(val any, serverName, toolName string) (any, error) {
	limit := b.maxBytes()
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, err
	}
	if len(raw) <= limit {
		return val, nil
	}
	// val has already been redacted prior to marshaling, so truncation cannot
	// expose a partial prefix of a registered secret.
	preview := string(secrets.TruncateUTF8Bytes(raw, limit))
	return map[string]any{
		"truncated": true,
		"bytes":     int64(len(raw)),
		"preview":   preview,
		"notice":    fmt.Sprintf("mcp %q tool %q result exceeded %d bytes and was truncated", serverName, toolName, limit),
	}, nil
}

func redactURLInText(msg, rawURL, redacted string) string {
	if rawURL == "" || rawURL == redacted {
		return msg
	}
	return strings.ReplaceAll(msg, rawURL, redacted)
}

func isValidServerName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
			continue
		}
		if !isLower && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func defaultNestedChildEnv(base []string) []string {
	depth := 0
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "DORO_NESTING_DEPTH") {
			if d, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && d > depth {
				depth = d
			} else if strings.TrimSpace(v) != "" {
				depth = max(depth, 1)
			}
		} else if strings.EqualFold(k, "DORO_NESTED") && strings.TrimSpace(v) != "" && v != "0" && !strings.EqualFold(v, "false") {
			depth = max(depth, 1)
		}
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(k, "DORO_NESTED") || strings.EqualFold(k, "DORO_NESTING_DEPTH")) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "DORO_NESTED=1", "DORO_NESTING_DEPTH="+strconv.Itoa(depth+1))
	return out
}
