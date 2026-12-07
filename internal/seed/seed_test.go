package seed

import (
	"testing"

	"github.com/huponx/integration/internal/provider"
)

func TestEVNSpecValidates(t *testing.T) {
	if err := Validate(); err != nil {
		t.Fatal(err)
	}
}

// The apps list the providers of their own category, so the seeded ones must say theirs.
func TestSeededProvidersHaveACategory(t *testing.T) {
	for name, c := range map[string]struct{ spec, want string }{"evn": {EVNCPC, "electricity"}, "nozza": {Nozza, "building"}, "huewaco": {Huewaco, "water"}} {
		s, err := provider.ParseSpec([]byte(c.spec))
		if err != nil {
			t.Fatal(name, err)
		}
		if s.Category != c.want {
			t.Errorf("%s: category %q, want %q", name, s.Category, c.want)
		}
	}
}
