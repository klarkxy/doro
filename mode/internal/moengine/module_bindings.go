// Baseline module bindings & lazy help member metadata for Wave 1 (#348).
// TODO(#350): complete module binding rebinding & lazy help delegates in #350.
package moengine

type lazyHelpMember struct {
	name string
}

func (m *lazyHelpMember) current(r *Runtime) bool {
	return m != nil && r != nil
}
