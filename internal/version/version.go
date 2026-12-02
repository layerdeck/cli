// Package version holds the binary's version and compares versions as
// SemVer 2.0 (https://semver.org), pre-releases included. The Python
// scripts compared dotted integers; the Go client is 2.0.0 and up, with
// pre-releases such as 2.0.0-alpha.3, so it compares by SemVer.
package version

import (
	"fmt"
	"strconv"
	"strings"
)

// Version, Commit and Date are set at build time, as bambu-timelapse
// sets main.version, main.commit and main.date:
//
//	-ldflags "-X github.com/layerdeck/cli/internal/version.Version=2.0.0"
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// SemVer is a parsed version. Build metadata is dropped: it never counts.
type SemVer struct {
	Major, Minor, Patch int
	Pre                 []string
}

func numeric(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func identifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		allowed := '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c == '-'
		if !allowed {
			return false
		}
	}
	return true
}

// Parse reads MAJOR.MINOR.PATCH[-PRE][+BUILD], strictly: no leading "v",
// no leading zeros in a number.
func Parse(v string) (SemVer, error) {
	bad := func() (SemVer, error) {
		return SemVer{}, fmt.Errorf("%q is not a SemVer version (like 2.0.0 or 2.0.0-alpha.1)", v)
	}
	rest, build, hasBuild := strings.Cut(v, "+")
	if hasBuild {
		for _, id := range strings.Split(build, ".") {
			if !identifier(id) {
				return bad()
			}
		}
	}
	core, pre, hasPre := strings.Cut(rest, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return bad()
	}
	var nums [3]int
	for i, p := range parts {
		if !numeric(p) || (len(p) > 1 && p[0] == '0') {
			return bad()
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return bad()
		}
		nums[i] = n
	}
	out := SemVer{Major: nums[0], Minor: nums[1], Patch: nums[2]}
	if hasPre {
		for _, id := range strings.Split(pre, ".") {
			if !identifier(id) || (numeric(id) && len(id) > 1 && id[0] == '0') {
				return bad()
			}
			out.Pre = append(out.Pre, id)
		}
	}
	return out, nil
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpIdent(a, b string) int {
	na, nb := numeric(a), numeric(b)
	switch {
	case na && nb:
		if len(a) != len(b) {
			return cmpInt(len(a), len(b))
		}
		return strings.Compare(a, b)
	case na:
		return -1
	case nb:
		return 1
	}
	return strings.Compare(a, b)
}

// Compare is -1, 0 or 1 as a is lower than, equal to or higher than b.
func Compare(a, b SemVer) int {
	if c := cmpInt(a.Major, b.Major); c != 0 {
		return c
	}
	if c := cmpInt(a.Minor, b.Minor); c != 0 {
		return c
	}
	if c := cmpInt(a.Patch, b.Patch); c != 0 {
		return c
	}
	switch {
	case len(a.Pre) == 0 && len(b.Pre) == 0:
		return 0
	case len(a.Pre) == 0:
		return 1
	case len(b.Pre) == 0:
		return -1
	}
	for i := 0; i < len(a.Pre) && i < len(b.Pre); i++ {
		if c := cmpIdent(a.Pre[i], b.Pre[i]); c != 0 {
			return c
		}
	}
	return cmpInt(len(a.Pre), len(b.Pre))
}

// Newer reports whether latest is a higher version than mine. A latest
// that is not SemVer is never newer; a mine that is not SemVer (a "dev"
// build) is older than any release.
func Newer(latest, mine string) bool {
	l, err := Parse(latest)
	if err != nil {
		return false
	}
	m, err := Parse(mine)
	if err != nil {
		return true
	}
	return Compare(l, m) > 0
}
