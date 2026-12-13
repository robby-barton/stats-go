package sport

import "testing"

func TestValidateAndParse(t *testing.T) {
	for _, valid := range []string{"ncaaf", "ncaam", "ncaaw"} {
		parsed, err := Parse(valid)
		if err != nil {
			t.Errorf("Parse(%q): %v", valid, err)
			continue
		}
		if string(parsed) != valid {
			t.Errorf("Parse(%q) = %q", valid, parsed)
		}
		if err := parsed.Validate(); err != nil {
			t.Errorf("Validate(%q): %v", valid, err)
		}
	}

	for _, invalid := range []string{"", "ncaaww", "NCAAF", "football", "ncaa"} {
		parsed, err := Parse(invalid)
		if err == nil {
			t.Errorf("Parse(%q) = %q, want an error", invalid, parsed)
		}
		if parsed != "" {
			t.Errorf("Parse(%q) returned non-empty sport %q", invalid, parsed)
		}
	}
}

func TestIsBasketball(t *testing.T) {
	for _, tc := range []struct {
		s    Sport
		want bool
	}{
		{s: Football, want: false},
		{s: Basketball, want: true},
		{s: WomensBasketball, want: true},
		{s: Sport("bogus"), want: false},
	} {
		if got := tc.s.IsBasketball(); got != tc.want {
			t.Errorf("IsBasketball(%q) = %v, want %v", tc.s, got, tc.want)
		}
	}
}

// TestPersistenceKeysAreDistinct pins the exact canonical strings: they are
// persisted sport keys shared across models, ranking, and the CLIs, so a
// spelling change would silently orphan every stored row.
func TestPersistenceKeysAreDistinct(t *testing.T) {
	keys := map[Sport]string{
		Football:         "ncaaf",
		Basketball:       "ncaam",
		WomensBasketball: "ncaaw",
	}
	seen := map[string]bool{}
	for s, want := range keys {
		if string(s) != want {
			t.Errorf("sport %q = %q, want the canonical key %q", want, s, want)
		}
		if seen[want] {
			t.Errorf("duplicate persistence key %q", want)
		}
		seen[want] = true
	}
}
