package cli

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/klarkxy/doro/internal/debuglog"
)

const (
	// DefaultVersion is reported by `doro version` when App.Version is unset.
	DefaultVersion = "v0.1.0-dev"
	// DefaultCommit is reported by `doro version` when build commit metadata is unset.
	DefaultCommit = "unknown"
	// DefaultBuildDate is reported by `doro version` when build date metadata is unset.
	DefaultBuildDate = "unknown"
)

// BuildInfo carries build-time version metadata formatted by `doro version`.
type BuildInfo struct {
	Version   string
	Commit    string
	BuildDate string
	GoVersion string
	GOOS      string
	GOARCH    string
	BuildTag  string
}

// FormatVersion formats BuildInfo into the canonical single-line `doro version` output.
// When BuildTag is non-empty (e.g. "debug"), it is appended last inside the parentheses
// so `, debug)` remains stable for debug-build detection.
func FormatVersion(info BuildInfo) string {
	ver := strings.TrimSpace(info.Version)
	if ver == "" {
		ver = DefaultVersion
	}
	commit := strings.TrimSpace(info.Commit)
	if commit == "" {
		commit = DefaultCommit
	}
	buildDate := strings.TrimSpace(info.BuildDate)
	if buildDate == "" {
		buildDate = DefaultBuildDate
	}
	goVer := strings.TrimSpace(info.GoVersion)
	if goVer == "" {
		goVer = runtime.Version()
	}
	goos := strings.TrimSpace(info.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(info.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	parts := []string{
		"commit " + commit,
		"built " + buildDate,
		goVer,
		goos + "/" + goarch,
	}
	if tag := strings.TrimSpace(info.BuildTag); tag != "" {
		parts = append(parts, tag)
	}
	return fmt.Sprintf("doro %s (%s)", ver, strings.Join(parts, ", "))
}

func (a *App) buildInfo() BuildInfo {
	return BuildInfo{
		Version:   a.version(),
		Commit:    a.Commit,
		BuildDate: a.BuildDate,
		GoVersion: runtime.Version(),
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		BuildTag:  debuglog.BuildTag,
	}
}

func (a *App) versionString() string {
	return FormatVersion(a.buildInfo())
}
