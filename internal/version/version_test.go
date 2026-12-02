package version

import (
	"reflect"
	"testing"
)

func TestParseReadsSemVer(t *testing.T) {
	cases := map[string]SemVer{
		"2.0.0":               {2, 0, 0, nil},
		"2.0.0-alpha.3":       {2, 0, 0, []string{"alpha", "3"}},
		"1.10.2+build.7":      {1, 10, 2, nil},
		"0.0.1-snapshot+0abc": {0, 0, 1, []string{"snapshot"}},
	}
	for in, want := range cases {
		got, err := Parse(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
}

func TestParseRefusesWhatIsNotSemVer(t *testing.T) {
	for _, in := range []string{"", "dev", "1.6", "1.6.12.1", "v2.0.0", "01.0.0", "2.0.0-", "2.0.0-alpha..1", "2.0.0-01", "2.0.0+", "2.0.0-al_pha"} {
		if _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) accepted it", in)
		}
	}
}

// The precedence list from semver.org, section 11, lowest first.
func TestPrecedenceFollowsSemVer(t *testing.T) {
	order := []string{
		"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta",
		"1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.1.0", "2.0.0-alpha.1", "2.0.0",
	}
	for i := 0; i+1 < len(order); i++ {
		a, _ := Parse(order[i])
		b, _ := Parse(order[i+1])
		if Compare(a, b) >= 0 || Compare(b, a) <= 0 {
			t.Errorf("%s must be lower than %s", order[i], order[i+1])
		}
	}
	a, _ := Parse("2.0.0+one")
	b, _ := Parse("2.0.0+two")
	if Compare(a, b) != 0 {
		t.Error("build metadata must not count")
	}
}

func TestNewer(t *testing.T) {
	cases := []struct {
		latest, mine string
		want         bool
	}{
		{"2.0.0-alpha.2", "2.0.0-alpha.1", true},
		{"2.0.0", "2.0.0-alpha.9", true},
		{"2.0.0-alpha.1", "2.0.0", false},
		{"2.0.0", "2.0.0", false},
		{"2.0.0", "dev", true}, // a dev build is older than any release
		{"1.6", "2.0.0", false},
		{"", "dev", false},
	}
	for _, c := range cases {
		if got := Newer(c.latest, c.mine); got != c.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", c.latest, c.mine, got, c.want)
		}
	}
}
