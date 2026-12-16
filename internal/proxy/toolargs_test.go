package proxy

import (
	"testing"

	"llm.agent.proxy/internal/token"
)

func TestIsBareGlob(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{"*.js", true},
		{"src/**/*.js", true},
		{"**/*.js", true},
		{"[ab].js", true},
		{"?.js", true},
		{"/abs/*.js", false},
		{"./x/*.js", false},
		{"../x/*.js", false},
		{"plain.js", false},
		{"src/main.go", false},
	}
	for _, c := range cases {
		if got := IsBareGlob(c.in); got != c.want {
			t.Errorf("IsBareGlob(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestHasNullByte(t *testing.T) {
	if !HasNullByte("a\x00b") {
		t.Error("HasNullByte should detect a null byte")
	}
	if HasNullByte("abc") {
		t.Error("HasNullByte should be false without a null byte")
	}
}

func TestFindSuspiciousArgs(t *testing.T) {
	cases := []struct {
		name   string
		args   string
		want   int
		field  string
		reason string
	}{
		{"include array glob", `{"include":["*.js"]}`, 1, "include[0]", "bare_glob"},
		{"query glob", `{"query":"*.js"}`, 1, "query", "bare_glob"},
		{"path glob", `{"path":"src/**/*.go"}`, 1, "path", "bare_glob"},
		{"regex pattern not flagged", `{"pattern":"foo.*bar"}`, 0, "", ""},
		{"explicit prefix not bare", `{"path":"./src/*.js"}`, 0, "", ""},
		{"null byte anywhere", `{"pattern":"a\u0000b"}`, 1, "pattern", "null_byte"},
		{"nested glob", `{"opts":{"glob":"*.md"}}`, 1, "opts.glob", "bare_glob"},
		{"non-json args", "not json", 0, "", ""},
		{"empty string skipped", `{"path":""}`, 0, "", ""},
		{"non-string value skipped", `{"limit":10}`, 0, "", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := findSuspiciousArgs([]token.ToolCall{{Name: "grep_files", Arguments: c.args}})
			if len(got) != c.want {
				t.Fatalf("findSuspiciousArgs(%q) = %d suspects (%+v), want %d", c.args, len(got), got, c.want)
			}
			if c.want > 0 {
				if got[0].Field != c.field || got[0].Reason != c.reason {
					t.Errorf("suspect = field=%q reason=%q, want field=%q reason=%q",
						got[0].Field, got[0].Reason, c.field, c.reason)
				}
			}
		})
	}
}
