package mcpserver

import (
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestStartupMountsLongPublicNames(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	module, service := strings.Repeat("a", 110), strings.Repeat("b", 105)
	for _, name := range []string{module, "mcp/" + service, "unsafe injection"} {
		if err := reg.RegisterNative(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	server, err := New(Config{TrustMode: true, Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, stop := connectTestClient(t, server)
	defer stop()
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 {
		t.Fatal(err)
	}
	for _, body := range []string{list.Tools[0].Description, cs.InitializeResult().Instructions} {
		if !strings.Contains(body, module) || !strings.Contains(body, "mcp/"+service) || !strings.Contains(body, "downstream MCP servers ("+service+")") || strings.Contains(body, "unsafe injection") {
			t.Errorf("unexpected mount text: %.100s", body)
		}
	}
}
