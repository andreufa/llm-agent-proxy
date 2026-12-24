package config

import "testing"

func TestGetBoolEnv(t *testing.T) {
	cases := []struct {
		name string
		val  string
		def  bool
		want bool
	}{
		{"unset uses default true", "", true, true},
		{"unset uses default false", "", false, false},
		{"off", "off", true, false},
		{"0", "0", true, false},
		{"false", "false", true, false},
		{"no", "no", true, false},
		{"spaces trimmed off", "  off  ", true, false},
		{"on", "on", false, true},
		{"1", "1", false, true},
		{"true", "true", false, true},
		{"unrecognized is true", "banana", false, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("STITCH_TRACES", c.val)
			if got := getBoolEnv("STITCH_TRACES", c.def); got != c.want {
				t.Errorf("getBoolEnv(%q, %v) = %v, want %v", c.val, c.def, got, c.want)
			}
		})
	}
}
