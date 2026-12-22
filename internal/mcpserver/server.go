package mcpserver

import (
	"context"
	"errors"

	"github.com/klarkxy/doro/mode"
)

const (
	// RunCodeToolName is the MCP tool name planned for v0.1 (#43).
	RunCodeToolName = "run_code"
)

// ErrNotImplemented indicates that the MCP stdio server is a placeholder until #43.
var ErrNotImplemented = errors.New("mcp stdio server is not implemented yet (planned for #43)")

// Config configures the MCP server boundary.
type Config struct {
	ModeOptions mode.Options
}

// Server is the minimal placeholder for the future MCP stdio server (#43).
type Server struct {
	cfg Config
}

// New creates a new Server stub.
func New(cfg Config) *Server {
	return &Server{cfg: cfg}
}

// Config returns the server configuration.
func (s *Server) Config() Config {
	return s.cfg
}

// Serve runs the MCP stdio transport. Until #43 integrates github.com/modelcontextprotocol/go-sdk
// in the root CLI module, Serve returns ErrNotImplemented.
func (s *Server) Serve(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrNotImplemented
}
