package wirepod_ttr

import "testing"

func TestRemoveSpecialCharactersKeepsCedillaAndDiaeresis(t *testing.T) {
	for _, s := range []string{"ações", "Você fala das ações?", "coração", "Müller schön", "não, só"} {
		if got := removeSpecialCharacters(s); got != s {
			t.Errorf("removeSpecialCharacters(%q) = %q", s, got)
		}
	}
	// Other marks are still stripped, as before.
	if got := removeSpecialCharacters("Škoda"); got != "Skoda" {
		t.Errorf("caron should still be stripped, got %q", got)
	}
}
