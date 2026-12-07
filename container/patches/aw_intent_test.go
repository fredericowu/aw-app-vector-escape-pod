package wirepod_ttr

import "testing"

func TestAwContainsPhrase(t *testing.T) {
	cases := []struct {
		text, kp string
		want     bool
	}{
		{"oi", "oi", true},
		{"oi vector", "oi", true},
		{"hey oi there", "oi", true},
		{"oi, tudo bem", "oi", true},
		{"qual e a populacao de coimbra", "oi", false},
		{"o que e um boi", "oi", false},
		{"coimbra oi", "oi", true},
		{"how is the weather", "the weather", true},
		{"whats the weather", "weather", true},
		{"unweather", "weather", false},
		{"olá mundo", "olá", true},
		{"colá", "olá", false},
		{"oi\u0301dio", "oi", false},
		{"anything", "", false},
	}
	for _, c := range cases {
		if got := awContainsPhrase(c.text, c.kp); got != c.want {
			t.Errorf("awContainsPhrase(%q, %q) = %v, want %v", c.text, c.kp, got, c.want)
		}
	}
}
