package timings

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestCancelAfterWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "marker")
	var b bytes.Buffer
	c := &client{in: &b}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m := &Call{ID: "probe"}
	if err := cancelOnMarker(ctx, c, path)(m); err == nil || b.Len() != 0 {
		t.Fatal("canceled without evidence")
	}
	if err := os.WriteFile(path, []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cancelOnMarker(t.Context(), c, path)(m); err != nil {
		t.Fatal(err)
	}
	var msg struct {
		ID     string
		Method string
		Params struct {
			RequestID string `json:"requestId"`
		}
	}
	if err := json.NewDecoder(&b).Decode(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.ID != "" || msg.Method != "notifications/cancelled" || msg.Params.RequestID != m.ID {
		t.Fatalf("wrong cancel notification: %+v", msg)
	}
}
