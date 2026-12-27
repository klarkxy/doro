package moengine

import (
	"math"
	"strings"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// Read only known data properties. In particular, don't coerce an object
// stored in an error's message or follow a constructor through a proxy.
func (f *previewFormatter) metadataText(obj *moejs.Object, key string, value moejs.Value) string {
	if !value.IsString() {
		return ""
	}
	js := value.AsString()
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

func (f *previewFormatter) className(proto *moejs.Object) string {
	d := f.rt.safeOwnPropDesc(f.vm, proto, "constructor")
	if d.readErr != nil || !d.exists || d.isAccessor || !d.value.IsObject() {
		return ""
	}
	ctor := d.value.AsObject()
	if isJSProxy(ctor) || !ctor.IsCallable() {
		return ""
	}
	nameDesc := f.rt.safeOwnPropDesc(f.vm, ctor, "name")
	if nameDesc.readErr != nil || !nameDesc.exists || nameDesc.isAccessor || !nameDesc.value.IsString() {
		return ""
	}
	return f.metadataText(ctor, "name", nameDesc.value)
}

func (f *previewFormatter) writeError(obj *moejs.Object) {
	// Standard errors inherit their name from the immediate prototype.
	owner := obj
	d := f.rt.safeOwnPropDesc(f.vm, owner, "name")
	if !d.exists && d.readErr == nil {
		owner = obj.Proto()
		d = f.rt.safeOwnPropDesc(f.vm, owner, "name")
	}
	var name string
	if d.exists && !d.isAccessor && d.value.IsString() {
		name = f.metadataText(owner, "name", d.value)
	} else {
		// Empty names are intentional (or fully redacted). Only supply a
		// default for unreadable or non-string names, without coercing them.
		name = "Error"
	}
	f.writeStr(name)
	msg := f.rt.safeOwnPropDesc(f.vm, obj, "message")
	if msg.exists && !msg.isAccessor && msg.value.IsString() {
		if text := f.metadataText(obj, "message", msg.value); text != "" {
			if name != "" {
				f.writeStr(": ")
			}
			f.writeStr(text)
		}
	}
}

func (f *previewFormatter) writeRegExp(obj *moejs.Object) {
	// Reading source can build a new escaped copy of the entire pattern.
	// Cache only the bounded display, including failures and omissions.
	text, ok := f.regexps[obj]
	if !ok {
		text = f.regexpText(obj)
		if f.regexps == nil {
			f.regexps = make(map[*moejs.Object]string)
		}
		f.regexps[obj] = text
	}
	f.writeStr(text)
}

func (f *previewFormatter) regexpText(obj *moejs.Object) string {
	const hidden = "[RegExp]"
	var source *moejsengine.String
	var flags string

	if f.rt.regexpParts != nil && f.vm != nil {
		realm := f.vm.Realm()
		v, err := callObj(realm, f.rt.regexpParts, moejs.Undefined(), objVal(obj))
		if err != nil || !v.IsObject() {
			return hidden
		}
		parts := v.AsObject()
		srcVal, ok := parts.GetOwnDataValue(realm.KeyFromGoString("source"))
		if !ok || !srcVal.IsString() {
			return hidden
		}
		source = srcVal.AsString()
		if flagsVal, ok := parts.GetOwnDataValue(realm.KeyFromGoString("flags")); ok && flagsVal.IsString() {
			flags = flagsVal.AsString().GoString()
		}
	} else if d := obj.RegExpData(); d != nil {
		source = d.Source()
		if d.Flags() != nil {
			flags = d.Flags().GoString()
		}
	} else {
		return hidden
	}

	var text string
	if f.rt.redact == nil {
		text = f.metadataText(obj, "source", moejsengine.StringValue(source))
	} else {
		// RegExp.prototype.source escapes slashes and line terminators before
		// exposing source. These spellings are indistinguishable from literal
		// escapes in the input. Never feed a rewritten or partial pattern to Redact.
		if source.Len() > max(DefaultMaxResultBytes, f.previewLimit()) {
			f.omitted = true
			return hidden
		}
		text = source.GoString()
		for _, escape := range []string{`\u002f`, `\u002F`, `\/`, `\n`, `\r`, `\u2028`, `\u2029`} {
			if strings.Contains(text, escape) {
				return hidden
			}
		}
		text = trimToUTF8Bytes(f.rt.redact(text), f.previewLimit())
	}
	return "/" + text + "/" + flags
}

// isPreviewCollection checks MoeJS's exact internal collection class without
// running any getters, traps, or throwing receiver TypeErrors.
func isPreviewCollection(obj *moejs.Object, isMap bool) bool {
	if obj == nil {
		return false
	}
	if isMap {
		return obj.Class() == moejsengine.ClassMap
	}
	return obj.Class() == moejsengine.ClassSet
}
