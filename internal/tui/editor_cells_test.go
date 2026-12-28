package tui

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-readline-ny/moji"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

func TestReadlineClippedWordCommands(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		commands    []string
		want        string
	}{
		{"remove whole word", "keep 中abc", []string{keys.CtrlW}, "keep "},
		{"undo and yank", "中abc", []string{keys.CtrlW, keys.CtrlZ, keys.CtrlY}, "中abc中abc"},
		{"quoted word", "a \"中 x\"   ", []string{keys.CtrlW}, "a "},
		{"back over word", "ab\u3000cd", []string{keys.CtrlLeft, "!"}, "ab\u3000!cd"},
		{"forward over word", "ab\u3000cd", []string{keys.Home, keys.AltF, "!"}, "ab!\u3000cd"},
		{"delete previous word", "ab\u3000cd", []string{keys.AltBackspace}, "ab\u3000"},
		{"delete next word", "ab\u3000cd", []string{keys.Home, keys.AltD}, "\u3000cd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{}
			p.Width, p.Text = 2, append(append([]string{tc.input}, tc.commands...), keys.Enter)
			p.OnGetKey = func(pilot *auto.Pilot) error {
				if pilot.Text[0] == keys.Enter {
					p.resize(80, 24)
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != tc.want {
				t.Fatalf("got %q, err=%v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestReadlineClippedHighlightOffsets(t *testing.T) {
	const input = "\u200blet"
	for _, tc := range []struct {
		name, color string
		highlight   []readline.Highlight
	}{
		{"default", console.DefaultTheme(true).Keyword, nil},
		{"custom", "\x1b[31m", []readline.Highlight{{Pattern: regexp.MustCompile("let"), Sequence: "\x1b[31m"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{}
			p.Width, p.Text = 80, []string{input, keys.Enter}
			p.OnGetKey = func(pilot *auto.Pilot) error {
				if pilot.Text[0] == keys.Enter {
					// Four columns fit '?let', then only 'let'. Both use the
					// same original UTF-8 byte offsets for syntax coloring.
					for _, w := range []int{5, 4} {
						out.Reset()
						p.resize(w, 24)
						if !strings.Contains(out.String(), tc.color+"let") {
							t.Errorf("width %d: keyword color offset shifted: %q", w, out.String())
						}
					}
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p, Color: true, Highlight: tc.highlight})
			defer ed.Close()
			if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != input {
				t.Fatalf("got %q, err=%v", got, err)
			}
		})
	}
}

func TestReadlineLongTabResize(t *testing.T) {
	surrogates := readline.IsSurrogatePairEnabled()
	readline.EnableSurrogatePair(false)
	t.Cleanup(func() { readline.EnableSurrogatePair(surrogates) })

	// Clipping <10FFFF> to '?' moves the tab from column 32776 to 32769.
	input := strings.Repeat("x", 1<<15) + "\U0010ffff\t"
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 80, []string{input, keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		if pilot.Text[0] == keys.Enter {
			for _, tc := range []struct {
				width int
				want  string
			}{{8, "?   "}, {80, "<10FFFF>    "}} {
				out.Reset()
				p.resize(tc.width, 24)
				if !strings.Contains(console.StripANSI(out.String()), tc.want) {
					t.Errorf("width %d: want %q in %q", tc.width, tc.want, out.String())
				}
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p, Color: true})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != input {
		t.Fatalf("changed long input (len=%d), err=%v", len(got), err)
	}
}

func TestReadlineLongTabFirstPaint(t *testing.T) {
	prefix := strings.Repeat("x", (1<<15)+1)
	input := prefix + "\t"
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"paste", []string{input}},
		{"quote", []string{prefix, keys.CtrlV, "\t"}},
		{"history", []string{keys.Up, keys.Up}},
		{"undo", []string{prefix, "\t", keys.Backspace, keys.CtrlZ}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &resizePilot{}
			p.Width, p.Text = 80, append(tc.keys, keys.Enter)
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			ed.AddHistory(input)
			ed.AddHistory(input)
			if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != input || !strings.Contains(out.String(), "x   ") {
				t.Fatalf("long tab: len=%d, err=%v, missing or incorrect tab expansion", len(got), err)
			}
		})
	}
}

func TestReadlineLongTabReplay(t *testing.T) {
	// The CJK prefix alone occupies 32768 display columns in 16384 cells.
	prefix := strings.Repeat("中", 1<<14) + "x"
	input := prefix + "\tlet"
	for _, tc := range []struct {
		name string
		keys []string
		want string
		tail string
	}{
		{"yank", []string{input, keys.CtrlU, keys.CtrlY}, input, "x   let"},
		{"search", []string{keys.CtrlR, "x", keys.Enter}, input, "x   let"},
		{"shift", []string{input, keys.Home, "y", keys.End}, "y" + input, "x  let"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &auto.Pilot{Width: 80, Text: append(tc.keys, keys.CtrlL, keys.Enter)}
			p.OnGetKey = func(pilot *auto.Pilot) error {
				if pilot.Text[0] == keys.CtrlL {
					out.Reset()
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p, Color: true})
			defer ed.Close()
			ed.AddHistory(input)
			got, err := ed.ReadLine(t.Context(), "user > ")
			if err != nil || got != tc.want {
				t.Fatalf("long tab replay: len=%d, err=%v", len(got), err)
			}
			if !strings.Contains(console.StripANSI(out.String()), tc.tail) || !strings.Contains(out.String(), console.DefaultTheme(true).Keyword+"let") {
				t.Errorf("incorrect tab or highlight on repaint: %q", out.String())
			}
		})
	}
}

func TestReadlineLongJoinedTab(t *testing.T) {
	joins := moji.ZeroWidthJoinSequenceOk
	moji.ZeroWidthJoinSequenceOk = true
	t.Cleanup(func() { moji.ZeroWidthJoinSequenceOk = joins })

	input := strings.Repeat("x", (1<<15)+1) + "\t\u200dA"
	var out bytes.Buffer
	p := &auto.Pilot{Text: []string{input, keys.CtrlL, keys.Enter}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "user > "); err != nil || got != input || !strings.Contains(out.String(), "x   \u200dA") {
		t.Fatalf("joined tab: len=%d, err=%v, missing or incorrect expansion", len(got), err)
	}
}

func enableTabSequences(t *testing.T) {
	t.Helper()
	modifiers, variations := moji.ModifierSequenceOk, moji.VariationSequenceOk
	moji.ModifierSequenceOk, moji.VariationSequenceOk = true, true
	t.Cleanup(func() {
		moji.ModifierSequenceOk, moji.VariationSequenceOk = modifiers, variations
	})
}

func TestReadlineModifiedTabOutput(t *testing.T) {
	enableTabSequences(t)
	for _, suffix := range []string{"🏻", "\ufe0f", "🏻\ufe0f"} {
		input := "x\t" + suffix + "let"
		var out bytes.Buffer
		p := &resizePilot{}
		p.Width, p.Text = 3, []string{input, keys.Enter}
		p.OnGetKey = func(pilot *auto.Pilot) error {
			if pilot.Text[0] == keys.Enter {
				out.Reset()
				p.resize(80, 24)
				if strings.ContainsRune(out.String(), '\t') ||
					!strings.Contains(out.String(), "   "+suffix) ||
					!strings.Contains(out.String(), console.DefaultTheme(true).Keyword+"let") {
					t.Errorf("incorrect tab expansion or highlighting for %q: %q", suffix, out.String())
				}
			}
			return nil
		}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p, Color: true})
		got, err := ed.ReadLine(t.Context(), "user > ")
		ed.Close()
		if err != nil || got != input {
			t.Fatalf("got %q, err=%v, want %q", got, err, input)
		}
	}
}

func TestReadlineModifierBeforeWideTab(t *testing.T) {
	enableTabSequences(t)
	// At column nine the tab and its modifiers fill the nine-column
	// view. Removing the last x during composition grows it to ten.
	const prefix = "12345678x"
	const tab = "\t🏻🏻🏻"
	for _, quote := range []string{keys.CtrlV, keys.CtrlQ, ""} {
		var out bytes.Buffer
		p := &resizePilot{}
		p.Width, p.Text = 12, []string{prefix + tab, keys.Home}
		for range prefix {
			p.Text = append(p.Text, keys.Right)
		}
		if quote != "" {
			p.Text = append(p.Text, quote)
		}
		p.Text = append(p.Text, "🏻", "!", keys.Enter)
		p.OnGetKey = func(pilot *auto.Pilot) error {
			if pilot.Text[0] == keys.Enter {
				out.Reset()
				p.resize(80, 24)
				if !strings.Contains(out.String(), "x🏻!    🏻🏻🏻") {
					t.Errorf("quote %q: wrong restored display: %q", quote, out.String())
				}
			}
			return nil
		}
		ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
		got, err := ed.ReadLine(t.Context(), "user > ")
		ed.Close()
		if want := prefix + "🏻!" + tab; err != nil || got != want {
			t.Fatalf("quote %q: got %q, err=%v, want %q", quote, got, err, want)
		}
	}
}

func TestReadlineTabFirstPaintAfterEdit(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		keys        []string
		want        string
	}{
		{"insert", "a\tZ", []string{keys.Home, "x"}, "xa\tZ"},
		{"backspace", "ab\tZ", []string{keys.Home, keys.Right, keys.Backspace}, "b\tZ"},
		{"delete", "ab\tZ", []string{keys.Home, keys.Delete}, "b\tZ"},
		{"ctrl-d", "ab\tZ", []string{keys.Home, keys.CtrlD}, "b\tZ"},
		{"discard", "ab\tZ", []string{keys.Home, keys.Right, keys.CtrlU}, "b\tZ"},
		{"rubout", "ab\tZ", []string{keys.Home, keys.Right, keys.CtrlW}, "b\tZ"},
		{"kill word", "ab \tZ", []string{keys.Home, keys.AltD}, " \tZ"},
		{"backward kill word", "ab\tZ", []string{keys.Home, keys.Right, keys.AltBackspace}, "b\tZ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &auto.Pilot{Text: append(append([]string{tc.input}, tc.keys...), keys.Enter)}
			p.OnGetKey = func(pilot *auto.Pilot) error {
				if len(pilot.Text) == 2 {
					out.Reset()
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			got, err := ed.ReadLine(t.Context(), "user > ")
			if err != nil || got != tc.want {
				t.Fatalf("got %q, err=%v, want %q", got, err, tc.want)
			}
			if want := console.ExpandTabs(tc.want, 4); !strings.HasPrefix(console.StripANSI(out.String()), want) {
				t.Errorf("first visible paint should start with %q: %q", want, out.String())
			}
		})
	}
}

func TestReadlineSplitUTF8(t *testing.T) {
	// tty10pe returns a byte at a time if a read ends mid-rune.
	// A following edit key must still be dispatched as a command.
	p := &auto.Pilot{Text: []string{
		"a", "\xe4", "\xb8", "\xad", keys.CtrlV, "\xf0", "\x9f", "\x98", "\x80",
		"\xe4", keys.Backspace, "b", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "p> "); err != nil || got != "a中😀b" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineJoinedTabPaint(t *testing.T) {
	enableTabSequences(t)
	joins := moji.ZeroWidthJoinSequenceOk
	moji.ZeroWidthJoinSequenceOk = true
	t.Cleanup(func() { moji.ZeroWidthJoinSequenceOk = joins })

	for _, tc := range []struct {
		name  string
		input []string
		paint string
	}{
		{"joined tab", []string{"x\t\u200d\tZ"}, "x   \u200dZ"},
		{"raw tab", []string{"x\u200d\tZ"}, "x\u200dZ"},
		{"nested tab", []string{"x\t\u200d\t🏻Z"}, "x   \u200d🏻Z"},
		{"pending variation", []string{"x\t\ufe0f", "\u200d", "Z"}, "   \ufe0f\x1b8\u200dZ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &auto.Pilot{Text: append(tc.input, keys.Enter)}
			p.OnGetKey = func(p *auto.Pilot) error {
				if len(p.Text) == 2 {
					out.Reset()
				}
				return nil
			}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
			defer ed.Close()
			got, err := ed.ReadLine(t.Context(), "p> ")
			if err != nil || got != strings.Join(tc.input, "") {
				t.Fatalf("got %q, err=%v", got, err)
			}
			if strings.ContainsRune(out.String(), '\t') || !strings.Contains(out.String(), tc.paint) {
				t.Errorf("want %q without raw tabs, got %q", tc.paint, out.String())
			}
		})
	}
}

func TestReadlineSplitUTF8AfterEscape(t *testing.T) {
	for _, char := range []string{"é", "中", "😀"} {
		input := keys.Escape + char
		for split := 1; split < len(char); split++ {
			p := &auto.Pilot{Text: []string{keys.Escape + char[:split]}}
			for i := split; i < len(char); i++ {
				p.Text = append(p.Text, char[i:i+1])
			}
			p.Text = append(p.Text, keys.Enter)
			ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
			got, err := ed.ReadLine(t.Context(), "p> ")
			ed.Close()
			if err != nil || got != input {
				t.Errorf("split %q at %d: got %q, err=%v", input, split, got, err)
			}
		}
	}
}

func TestReadlineQuotedReadError(t *testing.T) {
	want := errors.New("continuation read failed")
	p := &auto.Pilot{Text: []string{keys.CtrlV, "\xe4", "x", keys.Enter}}
	p.OnGetKey = func(p *auto.Pilot) error {
		if len(p.Text) == 2 {
			p.OnGetKey = nil
			return want
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
	defer ed.Close()
	if got, err := ed.ReadLine(t.Context(), "p> "); !errors.Is(err, want) || got != "" || len(p.Text) != 2 {
		t.Fatalf("got %q, err=%v, remaining keys %q", got, err, p.Text)
	}
}
