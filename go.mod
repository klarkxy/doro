module github.com/klarkxy/doro

go 1.26.0

require github.com/klarkxy/doro/mode v0.0.0

require (
	github.com/dlclark/regexp2/v2 v2.11.0 // indirect
	github.com/dop251/goja v0.0.0-20261220122146-9812e7653544 // indirect
	github.com/go-sourcemap/sourcemap v2.1.4+incompatible // indirect
	github.com/google/pprof v0.0.0-20240727154555-813a5fbdbec8 // indirect
	golang.org/x/text v0.43.0 // indirect
)

// Local development replace; on release this will point to a pinned tagged
// version (mode/vX.Y.Z, see #47).
replace github.com/klarkxy/doro/mode => ./mode
