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

func TestFixBareGlobArgs(t *testing.T) {
	cases := []struct {
		name    string
		args    string
		want    string
		wantN   int
		wantFld string
	}{
		{"include array glob", `{"include":["*.js"]}`, `{"include":["./*.js"]}`, 1, "include[0]"},
		{"query glob", `{"query":"*.js"}`, `{"query":"./*.js"}`, 1, "query"},
		{"path glob", `{"path":"src/**/*.go"}`, `{"path":"./src/**/*.go"}`, 1, "path"},
		{"globstar glob", `{"glob":"**/*.js"}`, `{"glob":"./**/*.js"}`, 1, "glob"},
		{"nested glob", `{"opts":{"glob":"*.md"}}`, `{"opts":{"glob":"./*.md"}}`, 1, "opts.glob"},
		{"two globs", `{"include":["*.js","test/*.ts"]}`, `{"include":["./*.js","./test/*.ts"]}`, 2, "include[0]"},
		{"regex pattern not fixed", `{"pattern":"foo.*bar"}`, `{"pattern":"foo.*bar"}`, 0, ""},
		{"explicit prefix not fixed", `{"path":"./src/*.js"}`, `{"path":"./src/*.js"}`, 0, ""},
		{"absolute path not fixed", `{"path":"/abs/*.js"}`, `{"path":"/abs/*.js"}`, 0, ""},
		{"plain path not fixed", `{"path":"src/main.go"}`, `{"path":"src/main.go"}`, 0, ""},
		{"empty string skipped", `{"path":""}`, `{"path":""}`, 0, ""},
		{"null byte not fixed", `{"path":"a\u0000b"}`, `{"path":"a\u0000b"}`, 0, ""},
		{"non-json args", "not json", "not json", 0, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, fixes := fixBareGlobArgs(c.args)
			if got != c.want {
				t.Errorf("fixBareGlobArgs(%q) = %q, want %q", c.args, got, c.want)
			}
			if len(fixes) != c.wantN {
				t.Fatalf("len(fixes) = %d (%+v), want %d", len(fixes), fixes, c.wantN)
			}
			if c.wantN > 0 {
				if fixes[0].Field != c.wantFld {
					t.Errorf("fixes[0].Field = %q, want %q", fixes[0].Field, c.wantFld)
				}
				if fixes[0].Reason != "bare_glob" {
					t.Errorf("fixes[0].Reason = %q, want bare_glob", fixes[0].Reason)
				}
				if fixes[0].Original == fixes[0].Fixed {
					t.Errorf("fix не изменил значение: %q", fixes[0].Original)
				}
			}
		})
	}
}
