// Package release builds, signs and checks manifest.json: the list of a
// release's binaries with their SHA-256, signed with the Layerdeck release
// key in the format the Python scripts check (check_signature in
// layerdeck_print.py, signManifest in web/src/lib/server/script-signing.ts).
// The phase 3 updater checks the same document. It also checks release
// tags and writes the release notes.
package release

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/layerdeck/cli/internal/version"
)

// PublicKey is the release key's public half: SIGNING_PUBLIC_KEY in
// script/layerdeck_print.py.
const PublicKey = "/SMmLNJE1WG8iiAJ3TZ0ygjhC0KTnV5Wo+2ZW3VtEIM="

// StableReleases is false through phase 3: every release is a
// pre-release, and a stable tag is refused before anything is built.
const StableReleases = false

// Assets are the release's binaries, exactly, sorted: the six layerdeck
// builds and the Windows launcher layerdeck-bg.
var Assets = []string{
	"layerdeck-bg_windows_amd64.exe",
	"layerdeck_darwin_amd64",
	"layerdeck_darwin_arm64",
	"layerdeck_linux_amd64",
	"layerdeck_linux_arm",
	"layerdeck_linux_arm64",
	"layerdeck_windows_amd64.exe",
}

// Platforms are the names release/tested may hold, with the name a person
// reads.
var Platforms = map[string]string{"linux": "Linux", "darwin": "macOS", "windows": "Windows"}

var platformOrder = []string{"linux", "darwin", "windows"}

// Manifest is what the signature covers.
type Manifest struct {
	Name    string            `json:"name"`
	Version string            `json:"version"`
	Channel string            `json:"channel"`
	Files   map[string]string `json:"files"`
	Tested  []string          `json:"tested"`
}

// Doc is manifest.json.
type Doc struct {
	Signed    bool   `json:"signed"`
	Version   string `json:"version"`
	Manifest  string `json:"manifest"`
	Signature string `json:"signature,omitempty"`
	PublicKey string `json:"public_key,omitempty"`
}

// Channel is pre-release for a version with a pre-release part, else
// stable.
func Channel(v string) (string, error) {
	sv, err := version.Parse(v)
	if err != nil {
		return "", err
	}
	if len(sv.Pre) > 0 {
		return "pre-release", nil
	}
	return "stable", nil
}

// CheckTag returns the version a release tag names. The tag is v and a
// SemVer version, and a pre-release while StableReleases is false.
func CheckTag(tag string) (string, error) {
	v, ok := strings.CutPrefix(tag, "v")
	if !ok {
		return "", fmt.Errorf("release tag %q must start with v, like v2.0.0-alpha.1", tag)
	}
	sv, err := version.Parse(v)
	if err != nil {
		return "", fmt.Errorf("release tag %q: %w", tag, err)
	}
	if len(sv.Pre) == 0 && !StableReleases {
		return "", fmt.Errorf("release tag %q is a stable version. Until phase 4 every release is a pre-release, like %s-alpha.1", tag, tag)
	}
	return v, nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	_, err = io.Copy(out, in)
	return err
}

// Collect copies the release files out of GoReleaser's dist folder into
// out, a new folder: the seven binaries, found by their release names in
// dist/artifacts.json (GoReleaser keeps each in a build folder whose name
// is its own, like layerdeck_linux_arm_6), then SHA256SUMS and
// CHANGELOG.md. Paths in artifacts.json are relative to the folder
// GoReleaser ran in, so Collect runs there too.
func Collect(dist, out string) error {
	raw, err := os.ReadFile(filepath.Join(dist, "artifacts.json"))
	if err != nil {
		return err
	}
	var artifacts []struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &artifacts); err != nil {
		return fmt.Errorf("reading artifacts.json: %w", err)
	}
	if err := os.Mkdir(out, 0o755); err != nil {
		return err
	}
	found := map[string]bool{}
	for _, a := range artifacts {
		if a.Type != "Binary" || !slices.Contains(Assets, a.Name) {
			continue
		}
		if found[a.Name] {
			return fmt.Errorf("artifacts.json lists %s twice", a.Name)
		}
		found[a.Name] = true
		if err := copyFile(a.Path, filepath.Join(out, a.Name)); err != nil {
			return err
		}
	}
	for _, name := range Assets {
		if !found[name] {
			return fmt.Errorf("artifacts.json has no binary named %s", name)
		}
	}
	for _, name := range []string{"SHA256SUMS", "CHANGELOG.md"} {
		if err := copyFile(filepath.Join(dist, name), filepath.Join(out, name)); err != nil {
			return err
		}
	}
	return nil
}

// WriteSums writes dir/SHA256SUMS for the seven binaries in dir, in
// GoReleaser's format: "<sha256>  <name>" per line.
func WriteSums(dir string) error {
	var b strings.Builder
	for _, name := range Assets {
		sum, err := sha256File(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s  %s\n", sum, name)
	}
	return os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(b.String()), 0o644)
}

// ReadSums reads a SHA256SUMS file into name -> sha256.
func ReadSums(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sums := map[string]string{}
	for i, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != 64 {
			return nil, fmt.Errorf("SHA256SUMS line %d is not \"<sha256>  <name>\": %q", i+1, line)
		}
		sums[strings.TrimPrefix(fields[1], "*")] = fields[0]
	}
	return sums, nil
}

// Build hashes the seven binaries in dir. It fails unless dir holds
// exactly those seven layerdeck_* and layerdeck-bg_* files and
// dir/SHA256SUMS lists exactly them, each
// with the hash the file has.
func Build(dir, v string, tested []string) (Manifest, error) {
	channel, err := Channel(v)
	if err != nil {
		return Manifest{}, err
	}
	if tested == nil {
		tested = []string{}
	}
	sums, err := ReadSums(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return Manifest{}, fmt.Errorf("reading SHA256SUMS: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Manifest{}, err
	}
	for _, e := range entries {
		binary := strings.HasPrefix(e.Name(), "layerdeck_") || strings.HasPrefix(e.Name(), "layerdeck-bg_")
		if binary && !slices.Contains(Assets, e.Name()) {
			return Manifest{}, fmt.Errorf("%s is not one of the seven release binaries", e.Name())
		}
	}
	for name := range sums {
		if !slices.Contains(Assets, name) {
			return Manifest{}, fmt.Errorf("SHA256SUMS lists %s, which is not one of the seven release binaries", name)
		}
	}
	m := Manifest{Name: "layerdeck", Version: v, Channel: channel, Files: map[string]string{}, Tested: tested}
	for _, name := range Assets {
		sum, err := sha256File(filepath.Join(dir, name))
		if err != nil {
			return Manifest{}, fmt.Errorf("the release binary %s: %w", name, err)
		}
		if sums[name] != sum {
			return Manifest{}, fmt.Errorf("%s does not match SHA256SUMS", name)
		}
		m.Files[name] = sum
	}
	return m, nil
}

// Sign signs m with key, refusing a key whose public half is not pinned:
// otherwise every installed copy would reject its own release.
func Sign(m Manifest, key ed25519.PrivateKey, pinned string) (Doc, error) {
	pub := base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
	if pub != pinned {
		return Doc{}, fmt.Errorf("the signing key's public half is %s, not the pinned %s", pub, pinned)
	}
	text, err := json.Marshal(m)
	if err != nil {
		return Doc{}, err
	}
	return Doc{
		Signed: true, Version: m.Version, Manifest: string(text),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, text)), PublicKey: pub,
	}, nil
}

// Verify is check_signature and parse_manifest: the manifest doc signs,
// once its signature is checked with pinned. It also requires exactly the
// seven release binaries.
func Verify(doc Doc, pinned string) (Manifest, error) {
	if pinned == "" {
		return Manifest{}, errors.New("no signing key is pinned, so no signature can be checked")
	}
	if !doc.Signed {
		return Manifest{}, errors.New("the manifest is unsigned: there is no signature to check")
	}
	if doc.PublicKey != "" && doc.PublicKey != pinned {
		return Manifest{}, fmt.Errorf("the release is signed with key %s, not the one this copy trusts (%s)", doc.PublicKey, pinned)
	}
	key, err := base64.StdEncoding.Strict().DecodeString(pinned)
	if err != nil {
		return Manifest{}, fmt.Errorf("the pinned key is not valid base64 (%w)", err)
	}
	if len(key) != ed25519.PublicKeySize {
		return Manifest{}, fmt.Errorf("the pinned key is %d bytes, not an Ed25519 public key", len(key))
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(doc.Signature)
	if err != nil {
		return Manifest{}, fmt.Errorf("the signature is not valid base64 (%w)", err)
	}
	if !ed25519.Verify(ed25519.PublicKey(key), []byte(doc.Manifest), sig) {
		return Manifest{}, errors.New("the signature does not match the manifest: the release was altered or signed with another key")
	}
	var m Manifest
	if err := json.Unmarshal([]byte(doc.Manifest), &m); err != nil {
		return Manifest{}, fmt.Errorf("the manifest is not JSON (%w)", err)
	}
	names := make([]string, 0, len(m.Files))
	for name := range m.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(names, Assets) {
		return Manifest{}, fmt.Errorf("the manifest lists %s, not exactly the seven release binaries", strings.Join(names, ", "))
	}
	return m, nil
}

// VerifyRelease is Verify for the release a tag names: the version in the
// signed manifest, and the doc's own version field (which the signature
// does not cover), must both be the tag's.
func VerifyRelease(doc Doc, pinned, tag string) (Manifest, error) {
	v, err := CheckTag(tag)
	if err != nil {
		return Manifest{}, err
	}
	m, err := Verify(doc, pinned)
	if err != nil {
		return Manifest{}, err
	}
	if m.Version != v || doc.Version != v {
		return Manifest{}, fmt.Errorf("manifest.json is signed for version %q (its version field says %q), not for the tag %s", m.Version, doc.Version, tag)
	}
	return m, nil
}

// Published is the nine files a release carries: the seven binaries,
// SHA256SUMS and manifest.json.
func Published() []string {
	return append(slices.Clone(Assets), "SHA256SUMS", "manifest.json")
}

// SameFiles checks that attached (a release's downloaded assets) holds
// exactly the nine Published files, each byte for byte the file of that
// name in local, the folder that was checked and signed.
func SameFiles(local, attached string) error {
	entries, err := os.ReadDir(attached)
	if err != nil {
		return err
	}
	var problems []string
	for _, e := range entries {
		if !slices.Contains(Published(), e.Name()) {
			problems = append(problems, e.Name()+" is attached but is not a release file")
		}
	}
	for _, name := range Published() {
		want, err := os.ReadFile(filepath.Join(local, name))
		if err != nil {
			return fmt.Errorf("the checked file %s: %w", name, err)
		}
		got, err := os.ReadFile(filepath.Join(attached, name))
		switch {
		case err != nil:
			problems = append(problems, name+" is not attached")
		case !bytes.Equal(got, want):
			problems = append(problems, name+" differs from the file that was checked and signed")
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return fmt.Errorf("the release's attachments are not the signed files: %s", strings.Join(problems, ", "))
	}
	return nil
}

// CheckFiles checks every listed file in dir against its SHA-256.
func CheckFiles(m Manifest, dir string) error {
	var bad []string
	for name, want := range m.Files {
		got, err := sha256File(filepath.Join(dir, name))
		if err != nil || got != want {
			bad = append(bad, name)
		}
	}
	if len(bad) > 0 {
		slices.Sort(bad)
		return fmt.Errorf("these files do not match the manifest: %s", strings.Join(bad, ", "))
	}
	return nil
}

// ParsePrivateKeyPEM reads a PKCS#8 PEM Ed25519 key, the format the
// Layerdeck Python client's release key generator writes.
func ParsePrivateKeyPEM(data []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block in the signing key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ed, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("the signing key must be Ed25519, not %T", key)
	}
	return ed, nil
}

// ReadTested reads release/tested: one platform per line, linux, darwin or
// windows; blank lines and lines starting with # are skipped. An empty file
// is an empty list, never nil: no platform is claimed tested.
func ReadTested(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := []string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if _, ok := Platforms[line]; !ok {
			return nil, fmt.Errorf("%s: %q is not a platform. Use linux, darwin or windows", path, line)
		}
		out = append(out, line)
	}
	return out, sc.Err()
}

const notesHeader = `The Layerdeck client in one file: it records each slice as a print on
Layerdeck, keeps it safe until the server has it, links this computer to
your account, and answers the website's Test button. This is a
pre-release of 2.0, which replaces layerdeck.pyz and imports its settings
on its first run.
`

const notesInstall = `
## Install

Download the file for your computer, check it, and make it runnable:

    curl -fLO https://github.com/layerdeck/cli/releases/download/%[1]s/layerdeck_linux_amd64
    curl -fLO https://github.com/layerdeck/cli/releases/download/%[1]s/SHA256SUMS
    sha256sum -c SHA256SUMS --ignore-missing
    chmod +x layerdeck_linux_amd64 && ./layerdeck_linux_amd64 version

` + "`gh attestation verify FILE --repo layerdeck/cli`" + ` checks where a file
was built. ` + "`manifest.json`" + ` lists every file's SHA-256 and is signed
with the Layerdeck release key.
`

var (
	changelogExclude = regexp.MustCompile(`(^|: )(docs|chore|test)(\(.+\))?:`)
	changelogGroups  = []struct {
		title string
		re    *regexp.Regexp
	}{
		{"Features", regexp.MustCompile(`(^|: )feat(\(.+\))?:`)},
		{"Fixes", regexp.MustCompile(`(^|: )fix(\(.+\))?:`)},
		{"Performance", regexp.MustCompile(`(^|: )perf(\(.+\))?:`)},
		{"Build and CI", regexp.MustCompile(`(^|: )(build|ci)(\(.+\))?:`)},
		{"Other", nil},
	}
)

// Changelog formats git log lines ("<short-sha> <subject>") into the
// grouped Markdown changelog that .goreleaser.yaml produces.
func Changelog(lines []string) string {
	grouped := make([][]string, len(changelogGroups))
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		_, subject, ok := strings.Cut(line, " ")
		if !ok {
			subject = line
		}
		if changelogExclude.MatchString(subject) {
			continue
		}
		for i, g := range changelogGroups {
			if g.re == nil || g.re.MatchString(subject) {
				grouped[i] = append(grouped[i], line)
				break
			}
		}
	}
	var b strings.Builder
	for i, g := range changelogGroups {
		if len(grouped[i]) == 0 {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("## Changelog\n")
		}
		b.WriteString("### " + g.title + "\n")
		for _, item := range grouped[i] {
			b.WriteString("* " + item + "\n")
		}
	}
	return b.String()
}

// Notes is the release's text: the header, GoReleaser's changelog, how to
// install, and which platforms were tested on a real machine, taken from
// release/tested.
func Notes(tag string, tested []string, changelog string) string {
	var b strings.Builder
	b.WriteString(notesHeader)
	if c := strings.TrimSpace(changelog); c != "" {
		b.WriteString("\n" + c + "\n")
	}
	fmt.Fprintf(&b, notesInstall, tag)
	b.WriteString("\n## Tested platforms\n\n")
	b.WriteString(TestedLine(tested) + "\n")
	return b.String()
}

// TestedLine says which platforms were tested on a real machine and which
// only by CI. The release notes end with it, and README.md carries it word
// for word (a test checks), so the two always say what release/tested says.
func TestedLine(tested []string) string {
	var yes, no []string
	for _, p := range platformOrder {
		if slices.Contains(tested, p) {
			yes = append(yes, Platforms[p])
		} else {
			no = append(no, Platforms[p])
		}
	}
	says := "Tested on a real machine: none yet."
	if len(yes) > 0 {
		says = "Tested on a real machine: " + strings.Join(yes, ", ") + "."
	}
	if len(no) > 0 {
		says += " " + strings.Join(no, ", ") + ": checked by CI only, not yet tested on a real machine. It may not work. Please report what happens."
	}
	return says
}
