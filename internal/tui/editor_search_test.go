package tui

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-readline-ny/moji"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

func TestReadlineSearchUsesFullMatch(t *testing.T) {
	const first, second = "xy-common-prefix-one", "xz-common-prefix-two"
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 20, []string{keys.CtrlR, "x", "y", keys.Enter, keys.Enter}
	check := func(want string, limit int) {
		t.Helper()
		row := strings.TrimLeft(console.StripANSI(out.String()), "\r")
		if !strings.HasSuffix(row, want) || console.DisplayWidth(row) > limit {
			t.Errorf("want suffix %q in %d columns, got %q", want, limit, row)
		}
		out.Reset()
	}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		switch len(pilot.Text) {
		case 4:
			out.Reset()
		case 3:
			check("-two", 16)
			p.resize(8, 24)
			check("fix-two", 7)
			p.resize(60, 24)
			check("(i-search)[x]:"+second, 59)
		case 2:
			check("(i-search)[xy]:"+first, 59)
			p.resize(8, 24)
			check("fix-one", 7)
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	ed.AddHistory(first)
	ed.AddHistory(second)
	if got, err := ed.ReadLine(t.Context(), ""); err != nil || got != first {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineSearchModifierWidth(t *testing.T) {
	setDirectWSL(t)
	enableTabSequences(t)
	surrogates := moji.SurrogatePairOk
	moji.SurrogatePairOk = true
	t.Cleanup(func() { moji.SurrogatePairOk = surrogates })
	const entry = "x👍🏻"
	var out bytes.Buffer
	p := &resizePilot{}
	p.Width, p.Text = 80, []string{keys.CtrlR, "x", keys.Enter, keys.Enter}
	p.OnGetKey = func(pilot *auto.Pilot) error {
		if len(pilot.Text) == 2 {
			out.Reset()
			// The row is 17 columns. At 18 it still occupies one row.
			p.resize(18, 24)
			if strings.Contains(out.String(), "A\r") || !strings.Contains(out.String(), "(i-search)[x]:"+entry) {
				t.Errorf("wrong cursor row or clipped emoji: %q", out.String())
			}
			out.Reset()
			p.resize(4, 24)
			if !strings.Contains(out.String(), entry) {
				t.Errorf("three-column match did not fit: %q", out.String())
			}
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: p})
	defer ed.Close()
	ed.AddHistory(entry)
	if got, err := ed.ReadLine(t.Context(), ""); err != nil || got != entry {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReadlineSearchNavigation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit []string
		want string
	}{
		{"older", []string{"x", keys.CtrlR, keys.Enter}, "X old"},
		{"newer", []string{"x", keys.CtrlR, keys.CtrlS, keys.Enter}, "x new"},
		{"wrap", []string{"x", keys.CtrlR, keys.CtrlR, keys.Enter}, "x new"},
		{"backspace", []string{"x", "中", keys.Backspace, keys.Enter}, "x new"},
		{"cancel", []string{"x", keys.CtrlG, "!"}, "dr!aft"},
		{"undo", []string{"x", keys.Enter, keys.CtrlUnderbar}, "draft"},
		{"empty undo", []string{"x", keys.Enter, keys.CtrlUnderbar}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []string{"draft", keys.Home, keys.Right, keys.Right}
			if tc.name == "empty undo" {
				input = []string{"a", keys.Backspace}
			}
			input = append(input, keys.CtrlR)
			p := &auto.Pilot{Text: append(append(input, tc.edit...), keys.Enter)}
			ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
			defer ed.Close()
			ed.AddHistory("X old")
			ed.AddHistory("x new")
			if got, err := ed.ReadLine(t.Context(), "p> "); err != nil || got != tc.want {
				t.Errorf("got %q, err=%v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestReadlineSearchReadError(t *testing.T) {
	want := errors.New("search read failed")
	p := &auto.Pilot{Text: []string{keys.CtrlR, "x", keys.Enter}}
	p.OnGetKey = func(p *auto.Pilot) error {
		if len(p.Text) == 1 {
			p.OnGetKey = nil
			return want
		}
		return nil
	}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}, Tty: p})
	defer ed.Close()
	if _, err := ed.ReadLine(t.Context(), "p> "); !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}
