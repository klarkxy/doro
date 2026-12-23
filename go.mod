module github.com/klarkxy/doro

go 1.26.0

require (
	github.com/coder/acp-go-sdk v0.20.0
	github.com/klarkxy/doro/mode v0.0.0
	github.com/mattn/go-isatty v0.0.22
	github.com/mattn/go-runewidth v0.0.23
	github.com/modelcontextprotocol/go-sdk v1.9.1
	github.com/nyaosorg/go-readline-ny v1.16.2
	github.com/nyaosorg/go-ttyadapter v0.7.0
	golang.org/x/term v0.25.0
)

require (
	github.com/clipperhouse/uax29/v2 v2.6.0 // indirect
	github.com/dlclark/regexp2/v2 v2.11.0 // indirect
	github.com/dop251/goja v0.0.0-20261220122146-9812e7653544 // indirect
	github.com/go-sourcemap/sourcemap v2.1.4+incompatible // indirect
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/google/pprof v0.0.0-20240727154555-813a5fbdbec8 // indirect
	github.com/mattn/go-tty v0.0.7 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/oauth2 v0.35.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/sys v0.41.0 // indirect
	golang.org/x/text v0.43.0 // indirect
	golang.org/x/time v0.15.0 // indirect
)

// Local development replace; on release this will point to a pinned tagged
// version (mode/vX.Y.Z, see #47).
replace github.com/klarkxy/doro/mode => ./mode
