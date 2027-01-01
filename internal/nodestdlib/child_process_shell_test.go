package nodestdlib

import (
	"strings"
	"testing"
)

func TestFormatWindowsShellCmdLine(t *testing.T) {
	tests := []struct {
		name    string
		fullCmd string
		want    string
	}{
		{
			name:    "quoted path with spaces",
			fullCmd: `"C:\Program Files\nodejs\node.exe" -v`,
			want:    `cmd.exe /d /s /c ""C:\Program Files\nodejs\node.exe" -v"`,
		},
		{
			name:    "quoted arguments with spaces",
			fullCmd: `echo "hello world" "foo bar"`,
			want:    `cmd.exe /d /s /c "echo "hello world" "foo bar""`,
		},
		{
			name:    "nested quotes",
			fullCmd: `"C:\Program Files\My App\tool.exe" --msg "say ""hello world"""`,
			want:    `cmd.exe /d /s /c ""C:\Program Files\My App\tool.exe" --msg "say ""hello world""""`,
		},
		{
			name:    "empty input",
			fullCmd: "",
			want:    `cmd.exe /d /s /c ""`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatWindowsShellCmdLine(tc.fullCmd)
			if got != tc.want {
				t.Fatalf("formatWindowsShellCmdLine(%q) = %q, want %q", tc.fullCmd, got, tc.want)
			}
			if !strings.Contains(tc.fullCmd, `\"`) && strings.Contains(got, `\"`) {
				t.Fatalf("formatWindowsShellCmdLine(%q) unexpectedly introduced MSVCRT escaping: %q", tc.fullCmd, got)
			}
		})
	}
}
