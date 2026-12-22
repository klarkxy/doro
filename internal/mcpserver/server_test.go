package mcpserver

import (
	"context"
	"errors"
	"testing"
)

func TestServerStub(t *testing.T) {
	srv := New(Config{})
	if err := srv.Serve(context.Background()); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("Serve() err = %v, want ErrNotImplemented", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Serve(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve(canceled) err = %v, want context.Canceled", err)
	}
}
