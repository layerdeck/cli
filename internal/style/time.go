package style

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Ago is how long ago an RFC 3339 time was, as "12m"; "" when it does not
// parse, so the caller falls back to the raw value.
func Ago(rfc3339 string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return ""
	}
	return Duration(now.Sub(t))
}

// Until is how long until an RFC 3339 time, as "30s"; "now" once it has
// passed, "" when it does not parse.
func Until(rfc3339 string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return ""
	}
	if !t.After(now) {
		return "now"
	}
	return Duration(t.Sub(now))
}

// Duration is d in its two largest units: "45s", "12m", "3h 5m", "2d 4h".
func Duration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return two(int(d/time.Hour), "h", int(d%time.Hour/time.Minute), "m")
	}
	return two(int(d/(24*time.Hour)), "d", int(d%(24*time.Hour)/time.Hour), "h")
}

func two(a int, au string, b int, bu string) string {
	if b == 0 {
		return fmt.Sprintf("%d%s", a, au)
	}
	return fmt.Sprintf("%d%s %d%s", a, au, b, bu)
}

// Home is path with the home folder shown as ~, as a person types it.
func Home(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rest
	}
	return path
}

// HomeIn is text with every path under the home folder shown from ~, for
// a sentence a person reads, never a command they copy.
func HomeIn(text string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == string(filepath.Separator) {
		return text
	}
	return strings.ReplaceAll(text, home+string(filepath.Separator), "~"+string(filepath.Separator))
}
