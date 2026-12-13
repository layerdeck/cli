package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"strings"
)

var (
	showPath     = regexp.MustCompile(`path=(.*?) ; argv\[\]=`)
	showArgv     = regexp.MustCompile(`argv\[\]=(.*?)(?: ; [a-z_]+=| \}|$)`)
	execStartRow = regexp.MustCompile(`(?m)^ExecStart=[-@:+!]*(.*)$`)
)

// ExecStartArgv is _argv_of_exec_start: the arguments of a unit's
// ExecStart, from `systemctl --user show -p ExecStart --value` ("{ path=…
// ; argv[]=/x/layerdeck run --config /c ; … }") or from the unit file's
// text. Nil when there is none.
//
// systemctl joins argv[] with spaces and no quotes, so it cannot be split
// back where a word holds a space. The program comes whole from path=,
// and the rest of argv[] is split on spaces: a caller that does not find
// what it looks for there reads the unit file too.
func ExecStartArgv(text string) []string {
	if m := showPath.FindStringSubmatch(text); m != nil {
		program, args := m[1], ""
		if a := showArgv.FindStringSubmatch(text); a != nil {
			args = a[1]
		}
		if rest, ok := strings.CutPrefix(args, program); ok && (rest == "" || rest[0] == ' ') {
			args = rest
		}
		return append([]string{program}, strings.Fields(args)...)
	}
	m := execStartRow.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	if argv, err := splitUnitArgs(strings.TrimSpace(m[1])); err == nil {
		return argv
	}
	return strings.Fields(m[1])
}

// splitUnitArgs splits an ExecStart value as systemd does for the cases
// _systemd_arg writes: words split on white space, double or single
// quotes around a word, a backslash escaping the next character.
func splitUnitArgs(s string) ([]string, error) {
	var out []string
	var word strings.Builder
	inWord := false
	var quote rune
	escaped := false
	for _, c := range s {
		switch {
		case escaped:
			word.WriteRune(c)
			escaped = false
		case c == '\\':
			escaped, inWord = true, true
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(c)
		case c == '"' || c == '\'':
			quote, inWord = c, true
		case c == ' ' || c == '\t':
			if inWord {
				out = append(out, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("an unclosed quote or a trailing backslash")
	}
	if inWord {
		out = append(out, word.String())
	}
	return out, nil
}

// Plist is what Layerdeck reads from a launchd plist it did not write.
type Plist struct {
	Label            string
	ProgramArguments []string
}

// ReadPlist reads Label and ProgramArguments from an XML property list
// (what plistlib, home-manager and nix-darwin write). A binary plist or
// one that cannot be read gives an error.
func ReadPlist(data []byte) (Plist, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var p Plist
	depth := 0 // dict depth: only the top dict's keys count
	key := ""
	inArgs, sawDict := false, false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Plist{}, err
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			if end, ok := tok.(xml.EndElement); ok {
				switch end.Name.Local {
				case "dict":
					depth--
				case "array":
					inArgs = false
				}
			}
			continue
		}
		switch start.Name.Local {
		case "dict":
			depth++
			sawDict = true
		case "key":
			var k string
			if err := dec.DecodeElement(&k, &start); err != nil {
				return Plist{}, err
			}
			if depth == 1 {
				key = k
			}
		case "array":
			inArgs = depth == 1 && key == "ProgramArguments"
		case "string":
			var s string
			if err := dec.DecodeElement(&s, &start); err != nil {
				return Plist{}, err
			}
			switch {
			case inArgs:
				p.ProgramArguments = append(p.ProgramArguments, s)
			case depth == 1 && key == "Label":
				p.Label = s
			}
		}
	}
	if !sawDict || depth != 0 {
		return Plist{}, errors.New("not an XML property list with a dict")
	}
	return p, nil
}
