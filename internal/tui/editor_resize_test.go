package tui

import (
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/mattn/go-runewidth"
	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-readline-ny/moji"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

// Unlike auto.Pilot (always open), register the same resize callback as a TTY.
type resizePilot struct {
	auto.Pilot
	resize                 func(int, int)
	beforeSize, duringSize int
}

func (p *resizePilot) IsOpen() bool { return p.resize != nil }
func (p *resizePilot) Open(resize func(int, int)) error {
	p.resize = resize
	if p.beforeSize > 0 {
		resize(p.beforeSize, 24)
	}
	return nil
}
func (p *resizePilot) Close() error { p.resize = nil; return nil }

func (p *resizePilot) Size() (int, int, error) {
	if p.duringSize > 0 {
		p.resize(p.duringSize, 24)
	}
	return p.Pilot.Size()
}

func TestReadlineResizeInitialMeasurement(t *testing.T) {
	const prompt = "user [JS] > "
	for _, tc := range []struct {
		name                 string
		duringSize, wantView int
	}{
		{"supersedes earlier notification", 0, 16 - int(readline.ScrollMargin)},
		{"keeps concurrent notification", 60, 60 - len(prompt) - int(readline.ScrollMargin)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{beforeSize: 80, duringSize: tc.duringSize}
			p.Width, p.Text = 16, []string{keys.Enter}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			ed.editor.AfterCommand = func(b *readline.Buffer) {
				if got := int(b.ViewWidth()); got != tc.wantView {
					t.Errorf("first key: view width %d, want %d", got, tc.wantView)
				}
			}
			if _, err := ed.ReadLine(t.Context(), prompt); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A caller-owned TTY keeps its own resize callback. Size is the only way
// for the editor to observe a change while it was waiting for a key.
type openPilot struct {
	auto.Pilot
	width int
}

func (p *openPilot) Size() (int, int, error) {
	if p.width < 0 {
		return 0, 0, fmt.Errorf("size unavailable")
	}
	return p.width, 24, nil
}

func (p *openPilot) Open(func(int, int)) error { panic("reopened caller's TTY") }
func (p *openPilot) Close() error              { panic("closed caller's TTY") }

func TestReadlineAlreadyOpenResize(t *testing.T) {
	const prompt = "user > "
	var out bytes.Buffer
	p := &openPilot{width: 80}
	p.Text = []string{"abc", keys.Home, keys.CtrlQ, keys.CtrlW, keys.Right, keys.End, keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		switch pilot.Text[0] {
		case keys.Home:
			p.width = 5
		case keys.CtrlQ:
			if !strings.Contains(out.String(), "\x1b[1Gabc") {
				t.Errorf("missed shrink before Home: %q", out.String())
			}
			p.width = 80
		case keys.CtrlW:
			if !strings.Contains(console.StripANSI(out.String()), prompt+"abc") {
				t.Errorf("missed growth before quoted read: %q", out.String())
			}
			p.width = 4
		case keys.Right:
			if got := console.StripANSI(out.String()); !strings.Contains(got, "^Wa") || strings.Contains(got, "^Wab") {
				t.Errorf("quoted key drawn at wrong width: %q", out.String())
			}
			p.width = 0
		case keys.End:
			p.width = -1
		case keys.Enter:
			p.width = 80
		}
		out.Reset()
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	ed.editor.AfterCommand = func(b *readline.Buffer) {
		want := 80 - len(prompt) - int(readline.ScrollMargin)
		switch len(p.Text) {
		case 5:
			want = 4
		case 3, 2, 1:
			want = 3 // Keep the last valid width through zero and errors.
		}
		if got := int(b.ViewWidth()); got != want {
			t.Errorf("%d keys left: view width %d, want %d", len(p.Text), got, want)
		}
	}
	if got, err := ed.ReadLine(t.Context(), prompt); err != nil || got != keys.CtrlW+"abc" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineResizeDuringEdit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  inputMode
		depth int
		color bool
	}{
		{"JS", jsInput, 0, false},
		{"nested AI", aiInput, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := console.FormatPromptForRole("user ["+string(tc.mode)+"]", tc.depth, true, console.DefaultTheme(tc.color))
			columns := int(readline.GetStringWidth(console.StripANSI(prompt)))
			var out bytes.Buffer
			p := &resizePilot{Pilot: auto.Pilot{Width: 80, Text: []string{
				"中文", keys.CtrlA, "前", keys.CtrlE, "长文本横向滚动", keys.Left, "插", keys.Enter,
			}}}
			p.OnGetKey = func(pilot *auto.Pilot) error {
				var sizes []int
				switch pilot.Text[0] {
				case "前":
					// The previous prompt width leaves zero editable columns.
					sizes = []int{columns + int(readline.ScrollMargin), 7, 4, 16}
				case "插":
					// Grow just enough for an inline label, then back to full width.
					sizes = []int{columns + 11, columns + 12, 80}
				}
				for _, width := range sizes {
					pilot.Width = width
					out.Reset()
					p.resize(width, 24)
					redraw := out.String()
					column := 1
					if width >= columns+12 {
						column = columns + 1
					}
					if !strings.Contains(redraw, fmt.Sprintf("\x1b[%dG", column)) {
						t.Errorf("width %d: expected fresh input at column %d before next key, got %q", width, column, redraw)
					}
					if pilot.Text[0] == "前" && !strings.Contains(console.StripANSI(redraw), "中") {
						t.Errorf("width %d hid the wide character at the cursor: %q", width, redraw)
					}
					if width == 80 && !strings.Contains(console.StripANSI(redraw), "前中文长文本横向滚动") {
						t.Errorf("widening lost the left part of the input: %q", redraw)
					}
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Color: tc.color, Tty: p})
			defer ed.Close()
			got, err := ed.readLine(t.Context(), prompt, tc.mode, true)
			if err != nil || got != "前中文长文本横向滚插动" || p.IsOpen() {
				t.Fatalf("got %q, err=%v, open=%t", got, err, p.IsOpen())
			}
		})
	}
}

// Some terminals show non-BMP runes as a single wide cell such as <1F600>.
// A viewport that fits CJK alone could still scroll past the cursor here.
func TestReadlineResizeWideCellAndQuotedKey(t *testing.T) {
	var out bytes.Buffer
	p := &resizePilot{Pilot: auto.Pilot{Width: 80, Text: []string{
		"😀", keys.CtrlA, keys.CtrlV, "前", keys.CtrlL, keys.Enter,
	}}}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		switch pilot.Text[0] {
		case keys.CtrlV:
			pilot.Width = 20
			p.resize(20, 24)
			pilot.Width = 80
			p.resize(80, 24)
			out.Reset()
		case "前":
			// Ctrl+V is a nested read under readline's command lock.
			pilot.Width = 8
			p.resize(8, 24)
			p.resize(0, 0) // A minimized terminal must not discard the last valid size.
		case keys.CtrlL:
			if !strings.Contains(out.String(), "\x1b[1G") {
				t.Fatalf("queued resize was lost: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "user [JS] › "); err != nil || got != "前😀" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineResizeBeforeWideInput(t *testing.T) {
	// Exercise both display modes regardless of the terminal running go test.
	surrogates, joins := readline.IsSurrogatePairEnabled(), moji.ZeroWidthJoinSequenceOk
	readline.EnableSurrogatePair(false)
	moji.ZeroWidthJoinSequenceOk = true
	t.Cleanup(func() {
		readline.EnableSurrogatePair(surrogates)
		moji.ZeroWidthJoinSequenceOk = joins
	})

	const prompt = "user [JS] > "
	const prefix = "0123456789abcdef"
	const joined = "中\u200d中\u200d中\u200d中"
	t.Run("already open", func(t *testing.T) {
		var out bytes.Buffer
		p := &resizePilot{resize: func(int, int) {}}
		p.Width, p.Text = 12, []string{joined, keys.CtrlA, prefix, keys.Enter}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
		defer ed.Close()
		got, err := ed.ReadLine(t.Context(), prompt)
		if err != nil || got != prefix+joined || !p.IsOpen() {
			t.Fatalf("got %q, err=%v, open=%t", got, err, p.IsOpen())
		}
	})

	for _, tc := range []struct {
		name    string
		width   int
		input   string
		history bool
	}{
		{"escaped rune", len(prompt) + 8, "\U0010ffff", false},
		{"clipped rune", 4, "\U0010ffff", false},
		{"joined cell", len(prompt) + 12, joined, false},
		{"history", 7, joined, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			key := tc.input
			if tc.history {
				ed.AddHistory(tc.input)
				key = keys.Up
			}
			p.Width, p.Text = 80, []string{key, keys.CtrlA, prefix, keys.Enter}
			p.OnGetKey = func(pilot *auto.Pilot) error {
				switch pilot.Text[0] {
				case key:
					// Resize an empty buffer, then edit to the left of a wide cell.
					p.resize(4, 24)
					p.resize(tc.width, 24)
				case keys.CtrlA:
					if tc.width <= 7 && !strings.Contains(console.StripANSI(out.String()), "?") {
						t.Errorf("missing narrow display fallback: %q", out.String())
					}
				case keys.Enter:
					out.Reset()
					p.resize(80, 24)
					display := joined
					if tc.input != joined {
						display = "<10FFFF>"
					}
					if !strings.Contains(console.StripANSI(out.String()), prompt+prefix+display) {
						t.Errorf("widening did not restore the full line: %q", out.String())
					}
					// Submit with the fallback visible. The result must still
					// contain the original cell, including every joining rune.
					p.resize(4, 24)
				}
				return nil
			}
			if got, err := ed.ReadLine(t.Context(), prompt); err != nil || got != prefix+tc.input {
				t.Fatalf("got %q, err=%v", got, err)
			}
		})
	}
}

func TestReadlineResizeClearsOldPrompt(t *testing.T) {
	// A generic Unix terminal may truncate the cursor line, even on WSL.
	t.Setenv("WT_SESSION", "")
	const prompt = "user [JS] > "
	input := strings.Repeat("中", 22)
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 80, []string{input, keys.CtrlA, keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		if pilot.Text[0] == input {
			return nil
		}
		out.Reset()
		p.resize(5, 24)
		// ConPTY puts the cursor 13 rows below the prompt at the end
		// (double-width runes wrap intact) and 2 rows below at Home.
		want := "\r\x1b[0J>\r\n"
		if runtime.GOOS == "windows" {
			up := 13
			if pilot.Text[0] == keys.Enter {
				up = 2
			}
			want = fmt.Sprintf("\x1b[%dA", up) + want
		}
		if !strings.HasPrefix(out.String(), want) {
			t.Errorf("shrink: want prefix %q, got %q", want, out.String())
		}
		out.Reset()
		p.resize(80, 24)
		if !strings.HasPrefix(out.String(), "\x1b[1A\r\x1b[0J\r"+prompt) {
			t.Errorf("widen: expected to replace the single label row: %q", out.String())
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), prompt); err != nil || got != input {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineResizeCallbackBelongsToOneRead(t *testing.T) {
	var out bytes.Buffer
	p := &resizePilot{Pilot: auto.Pilot{Width: 80, Text: []string{"中", keys.CtrlA, "A", keys.Enter, "文", keys.Enter}}}
	var previous func(int, int)
	p.OnGetKey = func(pilot *auto.Pilot) error {
		switch pilot.Text[0] {
		case "中":
			// Resize on the notification goroutine before the first key.
			previous = p.resize
			pilot.Width = 16
			done := make(chan struct{})
			go func() {
				previous(16, 24)
				close(done)
			}()
			<-done
		case "文":
			out.Reset()
			previous(80, 24)
			if out.Len() != 0 {
				t.Fatalf("previous read redrew over current prompt: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	for _, want := range []string{"A中", "文"} {
		if got, err := ed.ReadLine(t.Context(), "user [JS] › "); err != nil || got != want {
			t.Fatalf("got %q, err=%v, want %q", got, err, want)
		}
	}
}

func TestReadlineResizeBeforeTab(t *testing.T) {
	// <200B> occupies six columns. After clipping it to '?', the tab at
	// the cursor grows from two columns to three in a two-column view.
	const input = "\u200b\t!"
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 80, []string{input, keys.Left, keys.Left, "x", keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		switch pilot.Text[0] {
		case "x":
			out.Reset()
			p.resize(3, 24)
			if !strings.Contains(console.StripANSI(out.String()), "?") {
				t.Errorf("missing clipped tab: %q", out.String())
			}
		case keys.Enter:
			out.Reset()
			p.resize(80, 24)
			if !strings.Contains(console.StripANSI(out.String()), "<200B>x !") {
				t.Errorf("wrong tab stop after widening: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != "\u200bx\t!" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineResizeEditedClippedTab(t *testing.T) {
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 2, []string{"\t", keys.Home, "ab", keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		if pilot.Text[0] == keys.Enter {
			out.Reset()
			// The tab used to need four columns. Now it fits in two.
			p.resize(3, 24)
			if got := console.StripANSI(out.String()); strings.Contains(got, "?") || !strings.Contains(got, "  ") {
				t.Errorf("tab still clipped: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != "ab\t" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineScrollByDisplayWidth(t *testing.T) {
	for _, tc := range []struct {
		name, forward, cell string
		width               int
	}{
		{"right over tab", keys.Right, "\t", 5},
		{"ctrl-f over escaped rune", keys.CtrlF, "\u200b", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{}
			p.Width, p.Text = tc.width, []string{
				"abcd" + tc.cell, keys.Home, keys.Right, keys.Right, keys.Right, keys.Right,
				tc.forward, keys.CtrlL, "x", keys.Enter,
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			ed.editor.AfterCommand = func(b *readline.Buffer) {
				if b.ViewStart > b.Cursor || b.GetWidthBetween(b.ViewStart, b.Cursor) > b.ViewWidth() {
					t.Fatalf("cursor outside view [%d:%d] of width %d: %q", b.ViewStart, b.Cursor, b.ViewWidth(), out.String())
				}
			}
			if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != "abcd"+tc.cell+"x" {
				t.Fatalf("got %q, err=%v", got, err)
			}
		})
	}
}

func TestReadlineBackspaceFullWidthTab(t *testing.T) {
	// The last tab occupies the entire viewport. After deleting it the
	// previous tab and its prefix should scroll back into view together.
	var out bytes.Buffer
	p := &auto.Pilot{Width: 5, Text: []string{"x\t\t", keys.Backspace, keys.Enter}}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		if pilot.Text[0] == keys.Backspace {
			out.Reset()
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	got, err := ed.ReadLine(t.Context(), "user > ")
	if err != nil || got != "x\t" || !strings.Contains(console.StripANSI(out.String()), "x   ") {
		t.Fatalf("got %q, err=%v, expected visible suffix after deletion: %q", got, err, out.String())
	}
}

func TestReadlineScrollAfterTransposingTab(t *testing.T) {
	// Swapping c and the tab grows the visible prefix from four to five
	// columns. The next repaint must not slice beyond the four-column view.
	p := &resizePilot{}
	p.Width, p.Text = 5, []string{"abc\t", keys.CtrlT, keys.CtrlL, "!", keys.Enter}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != "ab\tc!" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineHistoryFitsBeforeFirstPaint(t *testing.T) {
	const entry = "abc\u200b"
	for _, key := range []string{keys.Up, keys.CtrlP} {
		var out bytes.Buffer
		p := &resizePilot{}
		p.Width, p.Text = 4, []string{key, keys.Down, keys.Up, keys.Enter}
		p.OnGetKey = func(pilot *auto.Pilot) error {
			if pilot.Text[0] == keys.Enter {
				if got := console.StripANSI(out.String()); strings.Contains(got, "<200B>") || !strings.Contains(got, "bc?") {
					t.Errorf("history painted outside three columns: %q", out.String())
				}
				out.Reset()
				p.resize(80, 24)
				if !strings.Contains(console.StripANSI(out.String()), "abc<200B>") {
					t.Errorf("history was not restored: %q", out.String())
				}
			}
			return nil
		}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
		ed.AddHistory(entry)
		got, err := ed.ReadLine(t.Context(), "user > ")
		ed.Close()
		if err != nil || got != entry {
			t.Fatalf("got %q, err=%v", got, err)
		}
	}
}

func TestReadlineReboundQuoteKeys(t *testing.T) {
	for _, key := range []string{keys.CtrlV, keys.CtrlQ} {
		p := &auto.Pilot{Text: []string{"ab", key, "x", keys.Enter}}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
		ed.editor.BindKey(keys.Code(key), readline.CmdBeginningOfLine)
		got, err := ed.ReadLine(t.Context(), "user > ")
		ed.Close()
		if err != nil || got != "xab" {
			t.Errorf("rebound %q: got %q, err=%v, want xab", key, got, err)
		}
	}
}

func TestReadlineResizeWhileQuoting(t *testing.T) {
	const input = "0123456789abcdef"
	for _, quote := range []string{keys.CtrlV, keys.CtrlQ, keys.CtrlX} {
		var out bytes.Buffer
		p := &resizePilot{}
		p.Width, p.Text = 80, []string{input, keys.Home, quote, keys.CtrlW, keys.Enter}
		p.OnGetKey = func(pilot *auto.Pilot) error {
			switch pilot.Text[0] {
			case keys.CtrlW:
				out.Reset()
				p.resize(5, 24)
				if !strings.Contains(out.String(), "\x1b[1G") {
					t.Errorf("binding %q did not redraw while awaiting the quoted key", quote)
				}
			case keys.Enter:
				got := console.StripANSI(out.String())
				if strings.Contains(got, input) || !strings.Contains(got, "^W01") {
					t.Errorf("quoted insert painted at the old width: %q", out.String())
				}
			}
			return nil
		}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
		ed.editor.BindKey(keys.CtrlX, readline.CmdQuotedInsert)
		got, err := ed.ReadLine(t.Context(), "user > ")
		ed.Close()
		if err != nil || got != keys.CtrlW+input {
			t.Fatalf("got %q, err=%v", got, err)
		}
	}
}

func setDirectWSL(t *testing.T) {
	t.Helper()
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("WT_SESSION", "test")
	for _, key := range []string{"TMUX", "STY", "TERM_PROGRAM", "SSH_TTY"} {
		t.Setenv(key, "")
	}
}

func TestReadlineResizeDuringOffscreenEdit(t *testing.T) {
	setDirectWSL(t)
	for _, tc := range []struct {
		input, key, want string
		up               int
	}{
		{"", keys.Up, "history", 1},
		{"abcd中abc", keys.Up, "history", 3},   // A wide glyph leaves a gap.
		{"abcd\u200b", keys.Up, "history", 3}, // The editor prints <200B>.
		{"ab\tc", keys.CtrlT, "abc\t", 2},     // Swap also changes the tab width.
	} {
		var out bytes.Buffer
		p := &resizePilot{}
		p.Width, p.Text = 80, []string{tc.input, tc.key, keys.Enter}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
		ed.AddHistory("history")
		ed.editor.AfterCommand = func(*readline.Buffer) {
			if len(p.Text) == 1 { // Edited buffer, original line still on screen.
				out.Reset()
				p.resize(5, 24)
			}
		}
		got, err := ed.ReadLine(t.Context(), "abc> ")
		ed.Close()
		clear := fmt.Sprintf("\x1b[%dA\r\x1b[0J", tc.up)
		if err != nil || got != tc.want || !strings.Contains(out.String(), clear) {
			t.Errorf("input %q: got %q, err=%v, want %d rows up before clearing: %q", tc.input, got, err, tc.up, out.String())
		}
	}
}

func TestReadlineResizeReflowsWidePrompt(t *testing.T) {
	// Measured with both native and WSL output in a ConPTY resized to
	// five columns. Each pair of CJK glyphs leaves a one-column gap.
	setDirectWSL(t)
	// A CJK locale changes readline's widths, not the terminal's.
	original := runewidth.DefaultCondition
	runewidth.DefaultCondition = &runewidth.Condition{EastAsianWidth: true, StrictEmojiNeutral: true}
	t.Cleanup(func() { runewidth.DefaultCondition = original })
	for _, tc := range []struct {
		name, prompt, input string
		width, up           int
	}{
		{"inline", "\x1b[36m中文中文中文\x1b[0m> ", "", 80, 3},
		{"label", "\x1b[36m中文中文中文中\x1b[0m> ", "", 20, 4},
		{"continue into input", "中文中文中文中", "a中", 80, 4},
		{"combining label", "\x1b[36mCafe\u0301\x1b[0m> ", "", 16, 1},
		{"ambiguous input", "p> ", strings.Repeat("·", 10), 80, 2},
		{"combining inline", "Cafe\u0301> ", "1234", 80, 3},
		{"combining inline empty", "Cafe\u0301> ", "", 80, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{}
			p.Width, p.Text = tc.width, []string{keys.Enter}
			if tc.input != "" {
				p.Text = append([]string{tc.input}, p.Text...)
			}
			p.OnGetKey = func(pilot *auto.Pilot) error {
				if pilot.Text[0] == keys.Enter {
					out.Reset()
					p.resize(5, 24)
					want := fmt.Sprintf("\x1b[%dA\r\x1b[0J", tc.up)
					if !strings.HasPrefix(out.String(), want) {
						t.Errorf("want %q before repaint, got %q", want, out.String())
					}
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			if got, err := ed.ReadLine(t.Context(), tc.prompt); err != nil || got != tc.input {
				t.Fatalf("got %q, err=%v", got, err)
			}
		})
	}
}

func TestNestedWSLDoesNotAssumeReflow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("WSL uses the Unix build")
	}
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("WT_SESSION", "inherited")
	for _, name := range []string{"TMUX", "STY", "SSH_TTY", "TERM_PROGRAM"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "vscode")
			if reflowsCursorLine() {
				t.Errorf("unsafe to move above the label with %s set", name)
			}
		})
	}
}

func TestReadlineUndoTransposedTab(t *testing.T) {
	for _, width := range []int{2, 5, 80} {
		p := &resizePilot{}
		p.Width, p.Text = width, []string{"abc\t", keys.CtrlT, keys.CtrlZ, keys.Enter}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
		got, err := ed.ReadLine(t.Context(), "user > ")
		ed.Close()
		if err != nil || got != "abc\t" {
			t.Fatalf("width %d: got %q, err=%v", width, got, err)
		}
	}
}

func TestReadlineFitTabAfterQuoteOrUndo(t *testing.T) {
	for _, key := range []string{keys.CtrlV, keys.CtrlQ, keys.CtrlZ, keys.CtrlUnderbar} {
		var out bytes.Buffer
		p := &resizePilot{}
		p.Width, p.Text = 3, []string{"abc\t", keys.CtrlT, key, keys.Enter}
		if key == keys.CtrlV || key == keys.CtrlQ {
			p.Width, p.Text = 80, []string{"abc", key, "\t", keys.Enter}
		}
		p.OnGetKey = func(pilot *auto.Pilot) error {
			switch pilot.Text[0] {
			case "\t":
				p.resize(3, 24) // Still waiting for the quoted key.
				fallthrough
			case keys.CtrlZ, keys.CtrlUnderbar:
				out.Reset()
			case keys.Enter:
				if !strings.Contains(console.StripANSI(out.String()), "c ") {
					t.Errorf("key %q: missing two-column suffix before Enter: %q", key, out.String())
				}
			}
			return nil
		}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
		got, err := ed.ReadLine(t.Context(), "user > ")
		ed.Close()
		if err != nil || got != "abc\t" {
			t.Fatalf("key %q: got %q, err=%v", key, got, err)
		}
	}
}

func TestReadlineResizeDuringSearch(t *testing.T) {
	setDirectWSL(t)
	enableTabSequences(t)
	const prompt = "p> "
	for _, tc := range []struct {
		name, draft, entry, exit string
		up                       int
	}{
		// ConPTY reflows the visible "(i-search)[x]:x", not the draft.
		{"long draft", strings.Repeat("d", 50), "x", keys.Enter, 2},
		{"short draft", "d", "x123456789", keys.Enter, 3},
		{"modified tab", "d", "x\t🏻\ufe0flet", keys.Enter, 3},
		{"cancel", strings.Repeat("d", 50), "x", keys.CtrlG, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{}
			p.Width, p.Text = 80, []string{tc.draft, keys.CtrlR, "x", tc.exit, keys.Enter}
			p.OnGetKey = func(pilot *auto.Pilot) error {
				if len(pilot.Text) == 2 {
					if !strings.Contains(out.String(), "(i-search)[x]:x") || strings.ContainsRune(out.String(), '\t') {
						t.Fatalf("missing search feedback: %q", out.String())
					}
					out.Reset()
					p.resize(8, 24)
					clear := fmt.Sprintf("\x1b[%dA\r\x1b[0J", tc.up)
					if !strings.HasPrefix(out.String(), clear) {
						t.Errorf("want %d rows up before clearing: %q", tc.up, out.String())
					}
					out.Reset()
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			ed.AddHistory(tc.entry)
			got, err := ed.ReadLine(t.Context(), prompt)
			want := tc.entry
			if tc.exit != keys.Enter {
				want = tc.draft
			}
			if err != nil || got != want || strings.Contains(out.String(), "A\r\x1b[0J") {
				t.Fatalf("got %q, err=%v, want %q without moving above search: %q", got, err, want, out.String())
			}
		})
	}
}

func TestReadlineRefineSearchAfterResize(t *testing.T) {
	setDirectWSL(t)
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 80, []string{keys.CtrlR, "x", "y", keys.Enter, "!", keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		switch len(pilot.Text) {
		case 4:
			p.resize(8, 24)
			out.Reset()
		case 3:
			if got := console.StripANSI(out.String()); !strings.Contains(got, "xy123") || console.DisplayWidth(got) > 7 {
				t.Errorf("search used the previous terminal width: %q", out.String())
			}
			out.Reset()
			p.resize(4, 24)
			if !strings.HasPrefix(out.String(), "\x1b[1A\r\x1b[0J") {
				t.Errorf("second resize did not use the visible search row: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	ed.AddHistory("xy123")
	ed.AddHistory("x")
	if got, err := ed.ReadLine(t.Context(), "p> "); err != nil || got != "xy123!" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineAlreadyOpenSearch(t *testing.T) {
	var out bytes.Buffer
	p := &openPilot{width: 80}
	p.Text = []string{keys.CtrlR, "x", "y", keys.Enter, keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		switch len(pilot.Text) {
		case 4:
			p.width = 8
		case 3:
			p.width = 80
			out.Reset()
		case 2:
			if !strings.Contains(out.String(), "(i-search)[xy]:xyz") {
				t.Errorf("search missed return to the original width: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	ed.AddHistory("xyz")
	if got, err := ed.ReadLine(t.Context(), "p> "); err != nil || got != "xyz" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineMultilinePromptResize(t *testing.T) {
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 24, []string{"x", keys.Enter}
	header := strings.Repeat("A", 20) + "\r\n"
	p.OnGetKey = func(pilot *auto.Pilot) error {
		if len(pilot.Text) == 1 {
			if !strings.HasPrefix(out.String(), header+"p> \x1b[4G") {
				t.Errorf("initial prompt: %q", out.String())
			}
			out.Reset()
			p.resize(20, 24)
			if strings.Contains(out.String(), "A") || !strings.Contains(out.String(), "p> \x1b[4Gx") {
				t.Errorf("expected only final prompt row on resize: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), header+"p> "); err != nil || got != "x" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}
