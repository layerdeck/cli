// Command release-manifest checks release tags, signs and checks
// manifest.json, and writes the release notes. Only publish.yml, run from
// main in the release environment, signs, with the key from
// $RELEASE_SIGNING_KEY.
//
//	go run ./tools/release-manifest check-tag --tag v2.0.0-alpha.1
//	go run ./tools/release-manifest collect --dist build/dist --dir build/release
//	go run ./tools/release-manifest sign --dir DIR --tag v2.0.0-alpha.1 --tested release/tested
//	go run ./tools/release-manifest verify --dir DIR [--tag v2.0.0-alpha.1]
//	go run ./tools/release-manifest compare --dir DIR --attached DOWNLOADED
//	go run ./tools/release-manifest notes --tag v2.0.0-alpha.1 --tested release/tested --changelog DIR/CHANGELOG.md --out FILE
//	go run ./tools/release-manifest selftest --out FILE
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/layerdeck/cli/internal/release"
)

const usage = "usage: release-manifest check-tag|collect|sums|sign|verify|compare|notes|selftest [flags]"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "release-manifest:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) < 1 {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	dir := fs.String("dir", "", "the folder with the release's files")
	dist := fs.String("dist", "build/dist", "collect: GoReleaser's dist folder")
	tag := fs.String("tag", "", "the release tag, like v2.0.0-alpha.1; verify: the tag the signed version must be")
	attached := fs.String("attached", "", "compare: the release's downloaded assets")
	tested := fs.String("tested", "release/tested", "the platforms tested on a real machine, one per line")
	changelog := fs.String("changelog", "", "notes: GoReleaser's CHANGELOG.md")
	commits := fs.String("commits", "", "notes: file with '<short-sha> <subject>' git log lines")
	out := fs.String("out", "", "notes, selftest: the file to write")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "check-tag":
		v, err := release.CheckTag(*tag)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, v)
	case "collect":
		if err := release.Collect(*dist, *dir); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "collected %d binaries, SHA256SUMS and CHANGELOG.md into %s\n", len(release.Assets), *dir)
	case "sums":
		if err := release.WriteSums(*dir); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "wrote SHA256SUMS for %d binaries in %s\n", len(release.Assets), *dir)
	case "sign":
		v, err := release.CheckTag(*tag)
		if err != nil {
			return err
		}
		key, err := release.ParsePrivateKeyPEM([]byte(os.Getenv("RELEASE_SIGNING_KEY")))
		if err != nil {
			return fmt.Errorf("reading $RELEASE_SIGNING_KEY: %w", err)
		}
		list, err := release.ReadTested(*tested)
		if err != nil {
			return err
		}
		m, err := release.Build(*dir, v, list)
		if err != nil {
			return fmt.Errorf("building the manifest: %w", err)
		}
		doc, err := release.Sign(m, key, release.PublicKey)
		if err != nil {
			return fmt.Errorf("signing: %w", err)
		}
		if err := writeDoc(filepath.Join(*dir, "manifest.json"), doc); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "signed %s (%s): %d files\n", m.Version, m.Channel, len(m.Files))
	case "verify":
		raw, err := os.ReadFile(filepath.Join(*dir, "manifest.json"))
		if err != nil {
			return err
		}
		var doc release.Doc
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("reading manifest.json: %w", err)
		}
		var m release.Manifest
		if *tag != "" {
			m, err = release.VerifyRelease(doc, release.PublicKey, *tag)
		} else {
			m, err = release.Verify(doc, release.PublicKey)
		}
		if err != nil {
			return fmt.Errorf("verifying: %w", err)
		}
		if err := release.CheckFiles(m, *dir); err != nil {
			return err
		}
		tested := strings.Join(m.Tested, ", ")
		if tested == "" {
			tested = "none yet"
		}
		fmt.Fprintf(stdout, "verified %s (%s): %d files; tested on a real machine: %s\n", m.Version, m.Channel, len(m.Files), tested)
	case "compare":
		if *dir == "" || *attached == "" {
			return errors.New("compare needs --dir and --attached")
		}
		if err := release.SameFiles(*dir, *attached); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "the %d attached files are the checked and signed ones, byte for byte\n", len(release.Published()))
	case "notes":
		if _, err := release.CheckTag(*tag); err != nil {
			return err
		}
		list, err := release.ReadTested(*tested)
		if err != nil {
			return err
		}
		text := ""
		switch {
		case *changelog != "":
			raw, err := os.ReadFile(*changelog)
			if err != nil {
				return err
			}
			text = string(raw)
		case *commits != "":
			raw, err := os.ReadFile(*commits)
			if err != nil {
				return err
			}
			text = release.Changelog(strings.Split(string(raw), "\n"))
		}
		return os.WriteFile(*out, []byte(release.Notes(*tag, list, text)), 0o644)
	case "selftest":
		// A manifest signed with a fresh throwaway key, for CI to check with
		// Python's check_signature.
		return selftest(*out)
	default:
		return errors.New(usage)
	}
	return nil
}

func selftest(out string) error {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "release-selftest")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for _, name := range release.Assets {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte("selftest "+name), 0o644); err != nil {
			return err
		}
	}
	if err := release.WriteSums(tmp); err != nil {
		return err
	}
	m, err := release.Build(tmp, "2.0.0-alpha.0", nil)
	if err != nil {
		return err
	}
	doc, err := release.Sign(m, key, base64.StdEncoding.EncodeToString(pub))
	if err != nil {
		return err
	}
	return writeDoc(out, doc)
}

func writeDoc(path string, doc release.Doc) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}
