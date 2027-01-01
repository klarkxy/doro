package console

import "testing"

func TestIsIgnoredAtMentionTag(t *testing.T) {
	if got := len(ignoredAtMentionTags); got != 90 {
		t.Fatalf("ignoredAtMentionTags has %d entries, want 90", got)
	}
	for _, tag := range []string{"param", "PARAM", "note", "Note", "type", "ts-ignore", "eslint-disable-next-line", "jsxImportSource", "  returns  "} {
		if !IsIgnoredAtMentionTag(tag) {
			t.Errorf("IsIgnoredAtMentionTag(%q) = false, want true", tag)
		}
	}
	for _, tag := range []string{"", "doro", "gemini", "my-agent", "unknown"} {
		if IsIgnoredAtMentionTag(tag) {
			t.Errorf("IsIgnoredAtMentionTag(%q) = true, want false", tag)
		}
	}
}

func TestParseAtMentionCandidate(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantTarget string
		wantBody   string
		wantOK     bool
	}{
		{
			name:       "simple mention",
			input:      "@gemini check this",
			wantTarget: "gemini",
			wantBody:   "check this",
			wantOK:     true,
		},
		{
			name:       "leading whitespace and colon",
			input:      "  @gemini:   check this  ",
			wantTarget: "gemini",
			wantBody:   "check this",
			wantOK:     true,
		},
		{
			name:       "fullwidth colon with space",
			input:      "@note： 请看这里",
			wantTarget: "note",
			wantBody:   "请看这里",
			wantOK:     true,
		},
		{
			name:       "hyphen and underscore in name",
			input:      "@my-agent_2, hello",
			wantTarget: "my-agent_2",
			wantBody:   "hello",
			wantOK:     true,
		},
		{
			name:       "bare mention with empty body",
			input:      "@gemini",
			wantTarget: "gemini",
			wantBody:   "",
			wantOK:     true,
		},
		{
			name:     "not starting with at",
			input:    "hello @gemini",
			wantBody: "hello @gemini",
			wantOK:   false,
		},
		{
			name:     "bare at sign",
			input:    "@",
			wantBody: "@",
			wantOK:   false,
		},
		{
			name:     "at followed by space",
			input:    "@ gemini",
			wantBody: "@ gemini",
			wantOK:   false,
		},
		{
			name:     "starts with digit",
			input:    "@123abc hello",
			wantBody: "@123abc hello",
			wantOK:   false,
		},
		{
			name:     "email or dotted decorator",
			input:    "@foo.bar hello",
			wantBody: "@foo.bar hello",
			wantOK:   false,
		},
		{
			name:     "only trailing punctuation",
			input:    "@: hello",
			wantBody: "@: hello",
			wantOK:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTarget, gotBody, gotOK := ParseAtMentionCandidate(tc.input)
			if gotTarget != tc.wantTarget || gotBody != tc.wantBody || gotOK != tc.wantOK {
				t.Fatalf("ParseAtMentionCandidate(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.input, gotTarget, gotBody, gotOK, tc.wantTarget, tc.wantBody, tc.wantOK)
			}
		})
	}
}

func TestResolveAtMention(t *testing.T) {
	t.Run("invited participant named after ignored tag takes precedence over ignore table", func(t *testing.T) {
		res := ResolveAtMention("@note check this", AtMentionLookup{
			IsKnownParticipant:     func(name string) bool { return name == "note" },
			HasInvitedParticipants: func() bool { return true },
		})
		if !res.HasMention || res.Target != "note" || res.Body != "check this" {
			t.Fatalf("ResolveAtMention(@note) = %+v, want HasMention=true Target=note Body='check this'", res)
		}
	})

	t.Run("departed participant named after ignored tag takes precedence even when no active invited participants remain", func(t *testing.T) {
		res := ResolveAtMention("@type check this", AtMentionLookup{
			IsKnownParticipant:     func(name string) bool { return name == "type" },
			HasInvitedParticipants: func() bool { return false },
		})
		if !res.HasMention || res.Target != "type" || res.Body != "check this" {
			t.Fatalf("ResolveAtMention(@type departed) = %+v, want HasMention=true Target=type Body='check this'", res)
		}
	})

	t.Run("single-agent session passes unknown @token and @param through as ordinary text", func(t *testing.T) {
		lookup := AtMentionLookup{
			IsKnownParticipant:     func(name string) bool { return name == "doro" },
			HasInvitedParticipants: func() bool { return false },
		}
		for _, input := range []string{"@unknown hello", "@param x number"} {
			res := ResolveAtMention(input, lookup)
			if res.HasMention || res.Target != "" || res.Body != input {
				t.Fatalf("ResolveAtMention(%q) in single-agent = %+v, want passthrough", input, res)
			}
		}
	})

	t.Run("multi-participant session resolves unknown non-ignored @missing as mention for rejection", func(t *testing.T) {
		lookup := AtMentionLookup{
			IsKnownParticipant:     func(name string) bool { return name == "doro" || name == "gemini" },
			HasInvitedParticipants: func() bool { return true },
		}
		res := ResolveAtMention("@missing hello", lookup)
		if !res.HasMention || res.Target != "missing" || res.Body != "hello" {
			t.Fatalf("ResolveAtMention(@missing) = %+v, want HasMention=true Target=missing Body=hello", res)
		}
	})

	t.Run("multi-participant session ignores unmatched JSDoc tag", func(t *testing.T) {
		lookup := AtMentionLookup{
			IsKnownParticipant:     func(name string) bool { return name == "doro" || name == "gemini" },
			HasInvitedParticipants: func() bool { return true },
		}
		res := ResolveAtMention("@param x number", lookup)
		if res.HasMention || res.Target != "" || res.Body != "@param x number" {
			t.Fatalf("ResolveAtMention(@param) = %+v, want passthrough", res)
		}
	})

	t.Run("nil callbacks do not panic", func(t *testing.T) {
		res := ResolveAtMention("@gemini hello", AtMentionLookup{})
		if res.HasMention || res.Target != "" || res.Body != "@gemini hello" {
			t.Fatalf("ResolveAtMention with nil callbacks = %+v, want passthrough", res)
		}
	})
}
