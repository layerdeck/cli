package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A throwaway key from a fixed seed: never the release key.
var testKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))

func testPinned() string {
	return base64.StdEncoding.EncodeToString(testKey.Public().(ed25519.PublicKey))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// releaseDir is a release folder as the build job hands it over: the seven
// binaries, their SHA256SUMS, and GoReleaser's CHANGELOG.md.
func releaseDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range Assets {
		write(t, filepath.Join(dir, name), "binary "+name)
	}
	if err := WriteSums(dir); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "CHANGELOG.md"), "## Changelog\n")
	return dir
}

func TestTheChannelFollowsSemVer(t *testing.T) {
	for v, want := range map[string]string{"2.0.0": "stable", "2.0.0-alpha.1": "pre-release", "2.1.3-rc.2": "pre-release"} {
		if got, err := Channel(v); err != nil || got != want {
			t.Errorf("Channel(%q) = %q, %v", v, got, err)
		}
	}
	if _, err := Channel("v2.0.0"); err == nil {
		t.Error("a tag with its v is not a version")
	}
}

func TestATagMustBeAPreReleaseSemVerVersion(t *testing.T) {
	if v, err := CheckTag("v2.0.0-alpha.1"); err != nil || v != "2.0.0-alpha.1" {
		t.Errorf("CheckTag = %q, %v", v, err)
	}
	for tag, why := range map[string]string{
		"2.0.0-alpha.1":   "must start with v",
		"v2.0.0":          "stable",
		"v2.0":            "not a SemVer version",
		"v2.0.0-":         "not a SemVer version",
		"v02.0.0-alpha.1": "not a SemVer version",
		"vv2.0.0-alpha.1": "not a SemVer version",
	} {
		if _, err := CheckTag(tag); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("CheckTag(%q) = %v, want an error saying %q", tag, err, why)
		}
	}
}

// gorelDist is a GoReleaser dist folder: each binary in a build folder,
// listed in artifacts.json twice (the build's entry, named "layerdeck",
// and the release name the binary archive gives it), with paths as
// GoReleaser writes them.
func gorelDist(t *testing.T, skip string) string {
	t.Helper()
	dist := t.TempDir()
	var arts []map[string]string
	for i, name := range Assets {
		folder := filepath.Join(dist, fmt.Sprintf("layerdeck_build_%d", i))
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(folder, "layerdeck")
		write(t, path, "binary "+name)
		arts = append(arts, map[string]string{"name": "layerdeck", "path": path, "type": "Binary"})
		if name != skip {
			arts = append(arts, map[string]string{"name": name, "path": path, "type": "Binary"})
		}
	}
	arts = append(arts, map[string]string{"name": "SHA256SUMS", "path": filepath.Join(dist, "SHA256SUMS"), "type": "Checksum"})
	raw, err := json.Marshal(arts)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dist, "artifacts.json"), string(raw))
	write(t, filepath.Join(dist, "SHA256SUMS"), "sums\n")
	write(t, filepath.Join(dist, "CHANGELOG.md"), "## Changelog\n")
	return dist
}

func TestCollectTakesTheSevenBinariesByTheirReleaseNames(t *testing.T) {
	out := filepath.Join(t.TempDir(), "release")
	if err := Collect(gorelDist(t, ""), out); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := append([]string{"CHANGELOG.md", "SHA256SUMS"}, Assets...)
	slices.Sort(want)
	if !reflect.DeepEqual(names, want) {
		t.Errorf("collected %v, want %v", names, want)
	}
	if raw, _ := os.ReadFile(filepath.Join(out, "layerdeck_linux_arm")); string(raw) != "binary layerdeck_linux_arm" {
		t.Errorf("layerdeck_linux_arm holds %q", raw)
	}
	if err := Collect(gorelDist(t, "layerdeck_linux_arm"), filepath.Join(t.TempDir(), "release")); err == nil || !strings.Contains(err.Error(), "layerdeck_linux_arm") {
		t.Errorf("a missing binary: %v", err)
	}
}

func TestTheManifestListsExactlyTheSixBinaries(t *testing.T) {
	m, err := Build(releaseDir(t), "2.0.0-alpha.1", []string{"linux"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "layerdeck" || m.Version != "2.0.0-alpha.1" || m.Channel != "pre-release" || !reflect.DeepEqual(m.Tested, []string{"linux"}) {
		t.Errorf("manifest %+v", m)
	}
	var names []string
	for name, sum := range m.Files {
		names = append(names, name)
		if len(sum) != 64 {
			t.Errorf("%s: sum %q", name, sum)
		}
	}
	slices.Sort(names)
	if !reflect.DeepEqual(names, Assets) {
		t.Errorf("files %v, want %v", names, Assets)
	}
}

func TestBuildRefusesAnythingButTheSevenCheckedBinaries(t *testing.T) {
	cases := map[string]struct {
		change func(t *testing.T, dir string)
		want   string
	}{
		"a missing binary": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "layerdeck_linux_arm")); err != nil {
				t.Fatal(err)
			}
		}, "layerdeck_linux_arm"},
		"an extra binary": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "layerdeck_linux_386"), "x86")
		}, "layerdeck_linux_386"},
		"an extra launcher": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "layerdeck-bg_windows_arm64.exe"), "arm")
		}, "layerdeck-bg_windows_arm64.exe"},
		"a missing launcher": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "layerdeck-bg_windows_amd64.exe")); err != nil {
				t.Fatal(err)
			}
		}, "layerdeck-bg_windows_amd64.exe"},
		"a binary changed after SHA256SUMS": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "layerdeck_darwin_arm64"), "changed")
		}, "layerdeck_darwin_arm64"},
		"no SHA256SUMS": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "SHA256SUMS")); err != nil {
				t.Fatal(err)
			}
		}, "SHA256SUMS"},
		"an extra line in SHA256SUMS": {func(t *testing.T, dir string) {
			f, err := os.OpenFile(filepath.Join(dir, "SHA256SUMS"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteString(strings.Repeat("0", 64) + "  layerdeck_plan9_amd64\n")
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				t.Fatal(err)
			}
		}, "layerdeck_plan9_amd64"},
	}
	for name, c := range cases {
		dir := releaseDir(t)
		c.change(t, dir)
		if _, err := Build(dir, "2.0.0-alpha.1", []string{"linux"}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Build = %v, want an error naming %s", name, err, c.want)
		}
	}
}

func TestASignedManifestVerifiesAndATamperedOneDoesNot(t *testing.T) {
	dir := releaseDir(t)
	m, err := Build(dir, "2.0.0", []string{"linux"})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Sign(m, testKey, testPinned())
	if err != nil {
		t.Fatal(err)
	}
	if !doc.Signed || doc.Version != "2.0.0" || doc.PublicKey != testPinned() {
		t.Errorf("doc %+v", doc)
	}
	got, err := Verify(doc, testPinned())
	if err != nil || !reflect.DeepEqual(got, m) {
		t.Fatalf("Verify = %+v, %v", got, err)
	}
	if err := CheckFiles(got, dir); err != nil {
		t.Errorf("CheckFiles: %v", err)
	}
	write(t, filepath.Join(dir, "layerdeck_linux_arm"), "changed")
	if err := CheckFiles(got, dir); err == nil || !strings.Contains(err.Error(), "layerdeck_linux_arm") {
		t.Errorf("a changed binary passed: %v", err)
	}
	tampered := doc
	tampered.Manifest = strings.Replace(doc.Manifest, `"stable"`, `"pre-release"`, 1)
	if _, err := Verify(tampered, testPinned()); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("a tampered manifest passed: %v", err)
	}
}

func TestAnotherKeyIsRefusedOnBothSides(t *testing.T) {
	m, err := Build(releaseDir(t), "2.0.0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Sign(m, testKey, PublicKey); err == nil {
		t.Error("signed with a key that is not the pinned one")
	}
	doc, err := Sign(m, testKey, testPinned())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(doc, PublicKey); err == nil || !strings.Contains(err.Error(), "not the one this copy trusts") {
		t.Errorf("Verify with the release key: %v", err)
	}
	if _, err := Verify(Doc{Signed: false, Manifest: doc.Manifest}, testPinned()); err == nil {
		t.Error("an unsigned manifest passed")
	}
}

func TestAManifestWithoutTheSevenBinariesIsRefused(t *testing.T) {
	m := Manifest{Name: "layerdeck", Version: "2.0.0-alpha.1", Channel: "pre-release", Files: map[string]string{"layerdeck_linux_amd64": strings.Repeat("0", 64)}, Tested: []string{}}
	doc, err := Sign(m, testKey, testPinned())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(doc, testPinned()); err == nil || !strings.Contains(err.Error(), "exactly the seven") {
		t.Errorf("Verify = %v", err)
	}
}

func TestTheDocHasTheScriptsShape(t *testing.T) {
	m, err := Build(releaseDir(t), "2.0.0", []string{"linux"})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Sign(m, testKey, testPinned())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(doc)
	var keys map[string]any
	_ = json.Unmarshal(raw, &keys)
	for _, k := range []string{"signed", "version", "manifest", "signature", "public_key"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("no %q in %s", k, raw)
		}
	}
	var inner map[string]any
	_ = json.Unmarshal([]byte(doc.Manifest), &inner)
	if _, ok := inner["files"].(map[string]any); !ok || inner["channel"] != "stable" || inner["tested"] == nil {
		t.Errorf("manifest %s", doc.Manifest)
	}
}

func TestThePrivateKeyIsReadFromPKCS8PEM(t *testing.T) {
	der, _ := x509.MarshalPKCS8PrivateKey(testKey)
	key, err := ParsePrivateKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if err != nil || !key.Equal(testKey) {
		t.Errorf("key %v, %v", key, err)
	}
	if _, err := ParsePrivateKeyPEM([]byte("not a key")); err == nil {
		t.Error("garbage was read as a key")
	}
}

func TestTestedIsReadOnePlatformPerLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tested")
	write(t, path, "linux\n\n   \n# a comment\ndarwin\r\n")
	if got, err := ReadTested(path); err != nil || !reflect.DeepEqual(got, []string{"linux", "darwin"}) {
		t.Errorf("ReadTested = %q, %v", got, err)
	}
	write(t, path, "linux\nmacos\n")
	if _, err := ReadTested(path); err == nil || !strings.Contains(err.Error(), `"macos"`) {
		t.Errorf("an unknown platform passed: %v", err)
	}
}

// release/tested starts empty: an empty file is no platform, and the
// manifest then says "tested": [], not null.
func TestAnEmptyTestedFileClaimsNoPlatform(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tested")
	write(t, path, "")
	got, err := ReadTested(path)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("ReadTested = %#v, %v", got, err)
	}
	m, err := Build(releaseDir(t), "2.0.0-alpha.1", got)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Sign(m, testKey, testPinned())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Manifest, `"tested":[]`) {
		t.Errorf("manifest %s", doc.Manifest)
	}
	back, err := Verify(doc, testPinned())
	if err != nil || back.Tested == nil || len(back.Tested) != 0 {
		t.Errorf("Verify = %+v, %v", back.Tested, err)
	}
}

// The README says what the release notes say about release/tested, so the
// two cannot drift apart: change release/tested and the README together.
func TestTheReadmeSaysWhatReleaseTestedSays(t *testing.T) {
	tested, err := ReadTested(filepath.Join("..", "..", "release", "tested"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	readme := strings.Join(strings.Fields(string(raw)), " ")
	if want := TestedLine(tested); !strings.Contains(readme, want) {
		t.Errorf("README.md lacks %q (from release/tested %q)", want, tested)
	}
}

func TestTheNotesNameWhatIsUntestedFromTested(t *testing.T) {
	notes := Notes("v2.0.0-alpha.1", []string{"linux"}, "## Changelog\n* abc1234 Send the print\n")
	for _, want := range []string{
		"* abc1234 Send the print",
		"https://github.com/layerdeck/cli/releases/download/v2.0.0-alpha.1/layerdeck_linux_amd64",
		"Tested on a real machine: Linux.",
		"macOS, Windows: checked by CI only, not yet tested on a real machine.",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the notes lack %q:\n%s", want, notes)
		}
	}
	if all := Notes("v2.0.0", []string{"linux", "darwin", "windows"}, ""); strings.Contains(all, "CI only") || !strings.Contains(all, "Tested on a real machine: Linux, macOS, Windows.") {
		t.Errorf("every platform tested:\n%s", all)
	}
	for _, tested := range [][]string{nil, {}} {
		none := Notes("v2.0.0", tested, "")
		if !strings.Contains(none, "Tested on a real machine: none yet. Linux, macOS, Windows: checked by CI only") {
			t.Errorf("no platform tested:\n%s", none)
		}
	}
}

// verify --tag: a release is the tag's only when the signed version, inside
// the manifest and outside it, is the tag's.
func TestTheSignedVersionMustBeTheTags(t *testing.T) {
	m, err := Build(releaseDir(t), "2.0.0-alpha.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Sign(m, testKey, testPinned())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := VerifyRelease(doc, testPinned(), "v2.0.0-alpha.1"); err != nil || got.Version != "2.0.0-alpha.1" {
		t.Errorf("VerifyRelease = %+v, %v", got, err)
	}
	if _, err := VerifyRelease(doc, testPinned(), "v2.0.0-alpha.2"); err == nil || !strings.Contains(err.Error(), "v2.0.0-alpha.2") {
		t.Errorf("another tag passed: %v", err)
	}
	outer := doc
	outer.Version = "2.0.0-alpha.2"
	if _, err := VerifyRelease(outer, testPinned(), "v2.0.0-alpha.2"); err == nil {
		t.Error("an unsigned version field passed for the tag it names")
	}
	if _, err := VerifyRelease(doc, testPinned(), "2.0.0-alpha.1"); err == nil {
		t.Error("a tag without its v passed")
	}
}

// published is a folder with the nine release assets, as the publish job
// has them after signing (plus CHANGELOG.md, which is not uploaded).
func published(t *testing.T) string {
	t.Helper()
	dir := releaseDir(t)
	write(t, filepath.Join(dir, "manifest.json"), "{}\n")
	return dir
}

func copyTree(t *testing.T, from string, names []string) string {
	t.Helper()
	to := t.TempDir()
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(from, name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(to, name), string(raw))
	}
	return to
}

func TestTheAttachmentsMustBeTheSignedFilesByteForByte(t *testing.T) {
	if got := Published(); len(got) != 9 || !slices.Contains(got, "manifest.json") || !slices.Contains(got, "SHA256SUMS") {
		t.Fatalf("Published() = %v", got)
	}
	local := published(t)
	if err := SameFiles(local, copyTree(t, local, Published())); err != nil {
		t.Errorf("the same nine files: %v", err)
	}
	cases := map[string]struct {
		change func(t *testing.T, dir string)
		want   string
	}{
		"one byte changed": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "layerdeck_windows_amd64.exe"), "binary layerdeck_windows_amd64.exE")
		}, "layerdeck_windows_amd64.exe"},
		"a changed manifest": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "manifest.json"), "{ }\n")
		}, "manifest.json"},
		"a missing asset": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "SHA256SUMS")); err != nil {
				t.Fatal(err)
			}
		}, "SHA256SUMS"},
		"an extra asset": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "notes.txt"), "x")
		}, "notes.txt"},
	}
	for name, c := range cases {
		attached := copyTree(t, local, Published())
		c.change(t, attached)
		if err := SameFiles(local, attached); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: SameFiles = %v, want an error naming %s", name, err, c.want)
		}
	}
}

// The Windows launcher is a release binary, and GoReleaser names it the
// way install.ps1 and the updater fetch it.
func TestTheLauncherIsTheSeventhBinary(t *testing.T) {
	if len(Assets) != 7 || !slices.Contains(Assets, "layerdeck-bg_windows_amd64.exe") || !slices.IsSorted(Assets) {
		t.Fatalf("Assets = %v", Assets)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"main: ./cmd/layerdeck-bg", "-H=windowsgui", "ids: [layerdeck, layerdeck-bg]",
		"name_template: '{{ .Binary }}_{{ .Os }}_{{ .Arch }}'"} {
		if !strings.Contains(text, want) {
			t.Errorf(".goreleaser.yaml lacks %q", want)
		}
	}
}

func TestWriteSumsMatchesBuild(t *testing.T) {
	dir := t.TempDir()
	for _, name := range Assets {
		write(t, filepath.Join(dir, name), "binary:"+name)
	}
	if err := WriteSums(dir); err != nil {
		t.Fatal(err)
	}
	m, err := Build(dir, "2.0.0-alpha.9", []string{"linux", "darwin"})
	if err != nil {
		t.Fatalf("Build after WriteSums: %v", err)
	}
	if len(m.Files) != len(Assets) {
		t.Errorf("got %d files, want %d", len(m.Files), len(Assets))
	}
	if err := os.Remove(filepath.Join(dir, Assets[0])); err != nil {
		t.Fatal(err)
	}
	if err := WriteSums(dir); err == nil {
		t.Error("WriteSums succeeded with a missing binary")
	}
}

func TestChangelogGroupsAndExcludesLikeGoReleaser(t *testing.T) {
	got := Changelog([]string{
		"aaaaaaa feat: add trust hotkey",
		"bbbbbbb fix(tui): clear stale note",
		"ccccccc perf: faster flush",
		"ddddddd ci: parallel attestations",
		"eeeeeee chore: mark macOS tested",
		"fffffff docs: update readme",
		"1111111 test: add regression",
		"2222222 misc change",
	})
	want := "## Changelog\n" +
		"### Features\n* aaaaaaa feat: add trust hotkey\n" +
		"### Fixes\n* bbbbbbb fix(tui): clear stale note\n" +
		"### Performance\n* ccccccc perf: faster flush\n" +
		"### Build and CI\n* ddddddd ci: parallel attestations\n" +
		"### Other\n* 2222222 misc change\n"
	if got != want {
		t.Errorf("Changelog:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if empty := Changelog([]string{"eeeeeee chore: only chore"}); empty != "" {
		t.Errorf("expected empty changelog, got %q", empty)
	}
}
