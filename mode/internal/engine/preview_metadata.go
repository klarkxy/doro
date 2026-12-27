package engine

import (
	"math"
	"reflect"
	"strings"

	"github.com/dop251/goja"
)

// Read only known data properties. In particular, don't coerce an object
// stored in an error's message or follow a constructor through a proxy.
func (f *previewFormatter) metadataText(obj *goja.Object, key string, value goja.Value) string {
	js, ok := value.(goja.String)
	if !ok {
		return ""
	}
	// For a lazy Goja string even CharAt and Substring flatten the
	// entire concatenation. Length is safe. Imported strings already
	// have a direct UTF-8 representation and do not need this guard.
	if reflect.TypeOf(js).Kind() == reflect.Pointer && !hasDirectString(js, f.rt.hostStringType) &&
		js.Length() > f.previewLimit() {
		f.omitted = true
		return ""
	}
	field := previewField{obj, key}
	m := f.fieldText(field, js, min(f.maxBytes, math.MaxInt-previewRedactSlackBytes))
	if !m.whole && f.rt.redact != nil && len(m.first) <= f.maxBytes {
		// Unlike a quoted field, a partial message need not stop the
		// formatter. Preserve the displayed prefix for subsequent aliases.
		if cached := f.texts[field]; len(cached.first) < len(m.first) {
			cached.first = strings.Clone(m.first)
			f.texts[field] = cached
		}
	}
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
	owner := obj
	d := f.rt.safeOwnPropDesc(f.vm, owner, "name")
	if !d.exists && d.readErr == nil {
		owner = obj.Prototype()
		d = f.rt.safeOwnPropDesc(f.vm, owner, "name")
	}
	name := f.metadataText(owner, "name", d.value)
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
	// Reading source can build a new escaped copy of the entire pattern.
	// Cache only the bounded display, including failures and omissions.
	text, ok := f.regexps[obj]
	if !ok {
		text = f.regexpText(obj)
		if f.regexps == nil {
			f.regexps = make(map[*goja.Object]string)
		}
		f.regexps[obj] = text
	}
	f.writeStr(text)
}

func (f *previewFormatter) regexpText(obj *goja.Object) string {
	const hidden = "[RegExp]"
	v, err := safeCallCallable(f.rt.regexpParts, goja.Undefined(), obj)
	parts, ok := v.(*goja.Object)
	if err != nil || !ok {
		return hidden
	}
	source, ok := parts.Get("source").(goja.String)
	if !ok {
		return hidden
	}
	var text string
	if f.rt.redact == nil {
		text = f.metadataText(obj, "source", source)
	} else {
		// Goja escapes slashes and line terminators before exposing source.
		// These spellings are indistinguishable from literal escapes in
		// the input. Never feed a rewritten or partial pattern to Redact.
		if source.Length() > max(DefaultMaxResultBytes, f.previewLimit()) {
			f.omitted = true
			return hidden
		}
		text = source.String()
		for _, escape := range []string{`\u002f`, `\u002F`, `\/`, `\n`, `\r`, `\u2028`, `\u2029`} {
			if strings.Contains(text, escape) {
				return hidden
			}
		}
		text = trimToUTF8Bytes(f.rt.redact(text), f.previewLimit())
	}
	return "/" + text + "/" + parts.Get("flags").String()
}

// Goja's Map and Set have class Object and distinct export types. Arrays
// share Set's export type, so check both without exporting any entries.
// Even a caught receiver TypeError can read user-defined stack frame names.
func isPreviewCollection(obj *goja.Object, isMap bool) bool {
	want := reflect.TypeFor[[]any]()
	if isMap {
		want = reflect.TypeFor[[][2]any]()
	}
	return obj.ClassName() == "Object" && obj.ExportType() == want
}
