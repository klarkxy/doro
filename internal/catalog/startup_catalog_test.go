package catalog

import (
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestStartupCatalogDistinguishesGeneratedStatus(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterModule(mode.NativeModule{Name: "inventory", Description: "stock", Discover: func() []mode.Operation {
		return []mode.Operation{
			{Name: "hidden", Source: "cli", Status: "registered", Summary: "hidden"},
			{Name: "audit", Source: "mcp", Summary: "orders"},
		}
	}}); err != nil {
		t.Fatal(err)
	}
	summary, native, _ := StartupCatalog(reg, func(v string) string {
		if v == "registered" || v == "mcp" {
			return "***"
		}
		return v
	})
	if !slices.Equal(native, []string{"inventory"}) || !strings.Contains(summary, "stock") || strings.Contains(summary, "hidden") || strings.Contains(summary, "audit") {
		t.Fatalf("startup names=%q summary=%q", native, summary)
	}
}
