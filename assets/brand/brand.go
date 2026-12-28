// Package brand embeds doro's original artwork for desktop clients.
package brand

import _ "embed"

//go:embed doro-Lockup.svg
var Light []byte

//go:embed doro-Lockup-Dark.svg
var Dark []byte
