package modules

import "testing"

type forwardingCatalog struct {
	Registry
	delegate Registry
	lookups  int
}

func (r *forwardingCatalog) CatalogNativeSource(owner Registry, name string) Registry {
	if owner != r || name == "local" {
		return nil
	}
	return r.delegate
}

func (r *forwardingCatalog) LookupNative(name string) (*NativeModule, bool) {
	r.lookups++
	if name == "local" {
		return &NativeModule{Name: name, Description: "overlay"}, true
	}
	return r.Registry.LookupNative(name)
}

func TestCatalogNativeDelegationIsPerNameAndBounded(t *testing.T) {
	base := NewStaticRegistry(nil)
	if err := base.RegisterNative("tools", nil); err != nil {
		t.Fatal(err)
	}
	inner := &forwardingCatalog{Registry: base, delegate: base}
	outer := &forwardingCatalog{Registry: inner, delegate: inner}
	if mod, ok := LookupCatalogNative(outer, "tools"); !ok || mod.Name != "tools" || outer.lookups+inner.lookups != 0 {
		t.Fatal("catalog copied a forwarded registration")
	}
	if mod, ok := LookupCatalogNative(outer, "local"); !ok || mod.Description != "overlay" || outer.lookups != 1 {
		t.Fatal("bypassed the overlay's own registration")
	}
	// Only catalog delegation cycles. Ordinary LookupNative is still valid.
	inner.delegate = outer
	if _, ok := LookupCatalogNative(outer, "tools"); !ok || outer.lookups != 2 || inner.lookups != 1 {
		t.Fatal("cycle did not fall back to the original registry")
	}
}
