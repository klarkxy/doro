package engine

import (
	"math"

	"github.com/dop251/goja"
)

// Read only known data properties. In particular, don't coerce an object
// stored in an error's message or follow a constructor through a proxy.
func (f *previewFormatter) metadataText(obj *goja.Object, key string, value goja.Value) string {
	js, ok := value.(goja.String)
	if !ok {
		return ""
	}
	m := f.fieldText(previewField{obj, key}, js, min(f.maxBytes, math.MaxInt-previewRedactSlackBytes))
	if !m.whole || len(m.first) > f.previewLimit() {
		f.omitted = true
		return trimToUTF8Bytes(m.first, f.previewLimit())
	}
	return m.first
}

func (f *previewFormatter) className(proto *goja.Object) string {
	d := f.rt.safeOwnPropDesc(f.vm, proto, "constructor")
	ctor, ok := d.value.(*goja.Object)
	if !ok || isJSProxy(ctor) {
		return ""
	}
	if _, ok := goja.AssertFunction(ctor); !ok {
		return ""
	}
	return f.metadataText(ctor, "name", f.rt.safeOwnPropDesc(f.vm, ctor, "name").value)
}

func (f *previewFormatter) writeError(obj *goja.Object) {
	// Standard errors inherit their name from the immediate prototype.
	d := f.rt.safeOwnPropDesc(f.vm, obj, "name")
	if !d.exists && d.readErr == nil {
		d = f.rt.safeOwnPropDesc(f.vm, obj.Prototype(), "name")
	}
	name := f.metadataText(obj, "name", d.value)
	// Empty names are intentional (or fully redacted). Only supply a
	// default for unreadable or non-string names, without coercing them.
	if _, ok := d.value.(goja.String); !ok {
		name = "Error"
	}
	f.writeStr(name)
	msg := f.rt.safeOwnPropDesc(f.vm, obj, "message")
	if text := f.metadataText(obj, "message", msg.value); text != "" {
		if name != "" {
			f.writeStr(": ")
		}
		f.writeStr(text)
	}
}

func (f *previewFormatter) writeRegExp(obj *goja.Object) {
	v, err := safeCallCallable(f.rt.regexpParts, goja.Undefined(), obj)
	parts, ok := v.(*goja.Object)
	if err != nil || !ok {
		f.writeStr("[RegExp]")
		return
	}
	f.writeStr("/")
	f.writeStr(f.metadataText(obj, "source", parts.Get("source")))
	f.writeStr("/")
	f.writeStr(parts.Get("flags").String())
}
