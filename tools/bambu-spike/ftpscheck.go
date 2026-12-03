package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/layerdeck/bambu-mqtt/ftps"
)

// The plate preview route's limits, from layerdeck_ams.py 1.6.12.
const (
	downloadCap   = 50 << 20 // PREVIEW_DOWNLOAD_CAP: no larger file is downloaded whole
	rangeBudget   = 4 << 20  // PREVIEW_RANGE_BUDGET: ranged reads past this give up
	maxCandidates = 8        // PREVIEW_MAX_CANDIDATES
	tailBytes     = 1024
	minFile       = 3 // the range checks read at offset 1 and must stop before the end
	missingFile   = "/layerdeck-spike-no-such-file"
)

// storageDirs are listed: the top, where Bambu Studio's Send puts a job;
// /cache, where Python looks for a job's .gcode.3mf; /data, where a P2S was
// seen to print from; /sdcard, which some models report in gcode_file.
var storageDirs = []string{"/", "/cache", "/data", "/sdcard"}

const noFile = "no file of 3 bytes or more on the printer's storage. In Bambu Studio use Send (not Print) " +
	"to put a job on the printer, then run the spike again, or pass --file PATH"

var plateImage = regexp.MustCompile(`^Metadata/plate_\d{1,3}\.png$`)

// entry is one line of a LIST.
type entry struct {
	Path string
	Size int64
	Dir  bool
}

// session is one FTPS connection that is dialled again after it ends: a
// ranged read that stops early ends it on purpose.
type session struct {
	dial func() (*ftps.Client, error)
	c    *ftps.Client
}

func (s *session) get() (*ftps.Client, error) {
	if s.c != nil && !s.c.Closed() {
		return s.c, nil
	}
	c, err := s.dial()
	if err != nil {
		return nil, err
	}
	s.c = c
	return c, nil
}

func (s *session) drop() {
	if s.c != nil {
		_ = s.c.Close()
		s.c = nil
	}
}

func runFTPS(ctx context.Context, t target, rec *recorder) []check {
	var out []check
	add := func(id string, gate bool, s status, detail string) {
		out = append(out, check{ID: id, Gate: gate, Status: s, Detail: detail})
	}
	s := &session{dial: func() (*ftps.Client, error) {
		return ftps.Dial(ctx, t.Host, t.AccessCode, ftps.Options{
			Port: t.FTPSPort, Timeout: t.Timeout, Dialer: t.Dialer,
			TLSConfig: rec.config("ftps", "", t.LegacyCiphers),
		})
	}}
	defer s.drop()

	_, err := s.get()
	if hs, ok := rec.first("ftps"); ok {
		add("ftps.tls", true, pass, hs.String())
	} else {
		add("ftps.tls", true, fail, errText(err, "no TLS handshake completed"))
	}
	if err != nil {
		add("ftps.login", true, fail, err.Error())
		return out
	}
	add("ftps.login", true, pass, "USER, PASS, PBSZ 0, PROT P and TYPE I were accepted")

	entries, listing, listErr := listStorage(ctx, s)
	if rec.resumed("ftps") {
		add("ftps.resume", true, pass, "the data connection resumed the control connection's TLS session")
	} else {
		add("ftps.resume", true, fail, errText(listErr, "no data connection resumed the session"))
	}
	if listErr != nil {
		add("ftps.list", false, info, "LIST failed: "+listErr.Error())
	} else {
		add("ftps.list", false, info, listing)
	}
	out = append(out, nlstCheck(ctx, s, entries), missingCheck(ctx, s))
	restC, restOK := restCheck(ctx, s)
	restAt := len(out)
	out = append(out, restC)

	f, ok := chooseFile(t.File, entries)
	if !ok {
		add("ftps.size", false, skip, noFile)
		for _, id := range []string{"ftps.retr", "ftps.range_end", "ftps.range_early"} {
			add(id, true, skip, noFile)
		}
		return append(out, plateCheck(ctx, s, entries))
	}
	sizeC, size := sizeCheck(ctx, s, f)
	out = append(out, sizeC)
	retrC, full := retrCheck(ctx, s, f, size)
	out = append(out, retrC)
	switch {
	case full == nil:
		for _, id := range []string{"ftps.range_end", "ftps.range_early"} {
			add(id, true, skip, "needs the whole download above")
		}
	case len(full) < minFile:
		for _, id := range []string{"ftps.range_end", "ftps.range_early"} {
			add(id, true, skip, "the file is under 3 bytes; pass --file with a larger one")
		}
	default:
		// The ranged reads run unless the printer refuses REST for good: a
		// REST 0 that failed or got a 4xx proves nothing, so they stay gate
		// checks and answer on their own evidence.
		endC, refused := rangeEndCheck(ctx, s, f, full)
		if refused && !restOK {
			out[restAt].Detail = "REST is refused: the driver reads whole files up to 50 MB, as Python does without it"
			for _, id := range []string{"ftps.range_end", "ftps.range_early"} {
				add(id, false, skip, "the printer takes no REST: the driver downloads whole files up to 50 MB, as Python does")
			}
		} else {
			out = append(out, endC, rangeEarlyCheck(ctx, s, f, full))
		}
	}
	return append(out, plateCheck(ctx, s, entries))
}

func listStorage(ctx context.Context, s *session) ([]entry, string, error) {
	var all []entry
	var parts []string
	for _, dir := range storageDirs {
		c, err := s.get()
		if err != nil {
			return all, "", err
		}
		lines, err := c.List(ctx, dir)
		if err != nil {
			return all, "", fmt.Errorf("LIST %s: %w", dir, err)
		}
		es := parseList(dir, lines)
		all = append(all, es...)
		parts = append(parts, dir+": "+summarise(es))
	}
	return all, strings.Join(parts, "; "), nil
}

// parseList reads vsFTPd's ls -l lines, keeping files and folders only: a
// symlink's name reads "name -> target" and its size is the link's. The name is everything after the
// eighth field, so a name with spaces survives.
func parseList(dir string, lines []string) []entry {
	var out []entry
	for _, line := range lines {
		f := strings.Fields(line)
		if len(f) < 9 {
			continue
		}
		size, err := strconv.ParseInt(f[4], 10, 64)
		if err != nil {
			continue
		}
		name := afterFields(line, 8)
		if name == "" {
			continue
		}
		kind := f[0][0]
		if kind != '-' && kind != 'd' {
			continue // a link or a device: not a file to read
		}
		out = append(out, entry{Path: path.Join(dir, name), Size: size, Dir: kind == 'd'})
	}
	return out
}

// scrub is err's text without the file it names: the client puts the path in
// its errors and a printer may echo the name in a reply, and the report gives
// no file name.
func scrub(err error, file string) string {
	msg := strings.ReplaceAll(err.Error(), file, "the file")
	if base := path.Base(file); len(base) >= 4 {
		msg = strings.ReplaceAll(msg, base, "the file")
	}
	return msg
}

func afterFields(line string, n int) string {
	rest := line
	for range n {
		rest = strings.TrimLeft(rest, " ")
		i := strings.IndexByte(rest, ' ')
		if i < 0 {
			return ""
		}
		rest = rest[i:]
	}
	return strings.TrimLeft(rest, " ")
}

// summarise counts files by extension and folders. The report gives no file
// name: those are the owner's job names.
func summarise(es []entry) string {
	if len(es) == 0 {
		return "empty or missing"
	}
	exts := map[string]int{}
	files, dirs := 0, 0
	for _, e := range es {
		if e.Dir {
			dirs++
			continue
		}
		files++
		exts[extOf(e.Path)]++
	}
	keys := make([]string, 0, len(exts))
	for k := range exts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d %s", exts[k], k))
	}
	return fmt.Sprintf("%d files (%s), %d folders", files, joinOrNone(parts), dirs)
}

func extOf(p string) string {
	l := strings.ToLower(p)
	if strings.HasSuffix(l, ".gcode.3mf") {
		return ".gcode.3mf"
	}
	if e := path.Ext(l); e != "" {
		return e
	}
	return "without extension"
}

// chooseFile takes --file when given, else the smallest file of at least
// minFile bytes and at most downloadCap.
func chooseFile(want string, entries []entry) (entry, bool) {
	if want != "" {
		for _, e := range entries {
			if e.Path == want {
				return e, true
			}
		}
		return entry{Path: want, Size: -1}, true
	}
	var best entry
	found := false
	for _, e := range entries {
		if e.Dir || e.Size < minFile || e.Size > downloadCap {
			continue
		}
		if !found || e.Size < best.Size {
			best, found = e, true
		}
	}
	return best, found
}

func nlstCheck(ctx context.Context, s *session, entries []entry) check {
	c := check{ID: "ftps.nlst", Status: info}
	client, err := s.get()
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	names, err := client.Names(ctx, "/")
	if err != nil {
		c.Detail = "NLST / was refused or failed (the driver reads LIST instead): " + err.Error()
		return c
	}
	top := 0
	for _, e := range entries {
		if path.Dir(e.Path) == "/" {
			top++
		}
	}
	c.Detail = fmt.Sprintf("NLST / gave %d names; LIST / gave %d entries", len(names), top)
	return c
}

func missingCheck(ctx context.Context, s *session) check {
	c := check{ID: "ftps.missing", Status: info}
	client, err := s.get()
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	_, err = client.Retrieve(ctx, missingFile)
	if !errors.Is(err, ftps.ErrNotFound) {
		c.Detail = fmt.Sprintf("RETR of a missing file gave %s, not 550: the driver must treat any refusal as missing", scrub(err, missingFile))
		return c
	}
	if _, err := client.List(ctx, "/"); err != nil {
		c.Detail = "RETR of a missing file was refused with 550, but the connection did not survive it: " + err.Error()
		return c
	}
	c.Detail = "RETR of a missing file was refused with 550, and the connection stayed usable"
	return c
}

func restCheck(ctx context.Context, s *session) (check, bool) {
	c := check{ID: "ftps.rest", Status: info}
	client, err := s.get()
	if err != nil {
		c.Detail = err.Error()
		return c, false
	}
	ok, err := client.SupportsRest(ctx)
	switch {
	case err != nil:
		c.Detail = "REST 0 failed: " + err.Error() + "; the ranged reads below still run"
	case !ok:
		c.Detail = "REST 0 was not answered with 350; the ranged reads below tell whether the printer refuses REST"
	default:
		c.Detail = "REST is accepted: ranged reads work"
	}
	return c, err == nil && ok
}

func sizeCheck(ctx context.Context, s *session, f entry) (check, int64) {
	c := check{ID: "ftps.size", Status: info}
	client, err := s.get()
	if err != nil {
		c.Detail = err.Error()
		return c, f.Size
	}
	n, err := client.Size(ctx, f.Path)
	switch {
	case errors.Is(err, ftps.ErrUnsupported):
		c.Detail = "SIZE is refused: the driver uses the listed size, as Python's -1 path does"
		return c, f.Size
	case err != nil:
		c.Detail = "SIZE failed: " + scrub(err, f.Path)
		return c, f.Size
	case f.Size >= 0 && n != f.Size:
		c.Detail = fmt.Sprintf("SIZE says %d bytes, LIST says %d", n, f.Size)
	default:
		c.Detail = fmt.Sprintf("SIZE answered %d bytes for the chosen file, as LIST did", n)
	}
	return c, n
}

func retrCheck(ctx context.Context, s *session, f entry, size int64) (check, []byte) {
	c := check{ID: "ftps.retr", Gate: true, Status: fail}
	if size > downloadCap {
		c.Status, c.Detail = skip, "the chosen file is over 50 MB; pass --file with a smaller one"
		return c, nil
	}
	client, err := s.get()
	if err != nil {
		c.Detail = err.Error()
		return c, nil
	}
	var buf bytes.Buffer
	n, err := client.RetrieveTo(ctx, f.Path, &buf, downloadCap)
	switch {
	case err != nil:
		c.Detail = "RETR failed: " + scrub(err, f.Path)
		return c, nil
	case size >= 0 && n != size:
		c.Detail = fmt.Sprintf("RETR gave %d bytes; SIZE said %d", n, size)
		return c, nil
	}
	if _, err := client.List(ctx, "/"); err != nil {
		c.Detail = "the whole download worked, but the connection did not survive it: " + err.Error()
		return c, nil
	}
	c.Status = pass
	c.Detail = fmt.Sprintf("RETR downloaded the chosen file whole (%d bytes) and the connection stayed usable", n)
	return c, buf.Bytes()
}

// rangeEndCheck reads the end of the file from an offset, asking for one
// byte more than remains, so the transfer ends by itself and the connection
// stays usable: how the driver reads a 3MF's central directory.
//
// refused is true when the printer answered REST with a 5xx reply (the client's
// ErrUnsupported): it takes no ranges, which is not a failure.
func rangeEndCheck(ctx context.Context, s *session, f entry, full []byte) (c check, refused bool) {
	c = check{ID: "ftps.range_end", Gate: true, Status: fail}
	size := int64(len(full))
	off := size - min(tailBytes, size-1) // at least 1, so REST is sent
	client, err := s.get()
	if err != nil {
		c.Detail = err.Error()
		return c, false
	}
	data, complete, err := client.RetrieveRange(ctx, f.Path, off, size-off+1)
	switch {
	case err != nil:
		c.Detail = fmt.Sprintf("REST %d + RETR failed: %s", off, scrub(err, f.Path))
		return c, errors.Is(err, ftps.ErrUnsupported)
	case !complete:
		c.Detail = "a read to the end of the file did not complete"
		return c, false
	case !bytes.Equal(data, full[off:]):
		c.Detail = fmt.Sprintf("the bytes from offset %d differ from the whole download", off)
		return c, false
	}
	if _, err := client.List(ctx, "/"); err != nil {
		c.Detail = "the connection did not survive a ranged read to the end: " + err.Error()
		return c, false
	}
	c.Status = pass
	c.Detail = fmt.Sprintf("REST %d + RETR read the last %d bytes, they match, and the connection stayed usable", off, size-off)
	return c, false
}

// rangeEarlyCheck stops a read before the end, as reading a 3MF's member
// does, and checks that the printer takes a new login straight after.
func rangeEarlyCheck(ctx context.Context, s *session, f entry, full []byte) check {
	c := check{ID: "ftps.range_early", Gate: true, Status: fail}
	client, err := s.get()
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	data, complete, err := client.RetrieveRange(ctx, f.Path, 1, 1)
	switch {
	case err != nil:
		c.Detail = "REST 1 + RETR failed: " + scrub(err, f.Path)
		return c
	case complete || !client.Closed():
		c.Detail = "a one-byte read from offset 1 should stop early and end the connection"
		return c
	case !bytes.Equal(data, full[1:2]):
		c.Detail = "the byte at offset 1 differs from the whole download"
		return c
	}
	again, err := s.get()
	if err != nil {
		c.Detail = "logging in again after a read stopped early failed: " + err.Error()
		return c
	}
	if _, err := again.List(ctx, "/"); err != nil {
		c.Detail = "after a read stopped early, the new connection could not list: " + err.Error()
		return c
	}
	c.Status = pass
	c.Detail = "a read stopped early ended the connection, and a new one logged in and listed"
	return c
}

// plateCheck looks inside up to 8 .3mf files for Metadata/plate_N.png,
// reading only each ZIP's central directory: the route Python's preview
// takes.
func plateCheck(ctx context.Context, s *session, entries []entry) check {
	c := check{ID: "ftps.plate", Status: info}
	var archives []entry
	for _, e := range entries {
		if !e.Dir && strings.HasSuffix(strings.ToLower(e.Path), ".3mf") && len(archives) < maxCandidates {
			archives = append(archives, e)
		}
	}
	if len(archives) == 0 {
		c.Detail = "no .3mf on the printer's storage, so the plate image route has nothing to read here; Python's preview fails the same way"
		return c
	}
	withPlate, failed := 0, 0
	var lastErr string
	for _, a := range archives {
		ok, err := hasPlateImage(ctx, s, a)
		switch {
		case err != nil:
			failed++
			lastErr = scrub(err, a.Path)
		case ok:
			withPlate++
		}
	}
	c.Detail = fmt.Sprintf("%d .3mf files read: %d hold Metadata/plate_N.png", len(archives)-failed, withPlate)
	if failed > 0 {
		c.Detail += fmt.Sprintf("; %d could not be read (%s)", failed, lastErr)
	}
	return c
}

func hasPlateImage(ctx context.Context, s *session, a entry) (bool, error) {
	if a.Size <= 0 {
		return false, errors.New("its size is unknown")
	}
	zr, err := zip.NewReader(&remoteFile{ctx: ctx, s: s, path: a.Path, size: a.Size, budget: rangeBudget}, a.Size)
	if err != nil {
		return false, err
	}
	for _, zf := range zr.File {
		if plateImage.MatchString(zf.Name) {
			return true, nil
		}
	}
	return false, nil
}

// remoteFile is an io.ReaderAt over a printer file, made of ranged reads,
// for archive/zip, as Python's RangeFile is for zipfile. A read that ends
// before the end of the file ends the connection, and the next read dials
// again. Reads past budget bytes in all fail.
type remoteFile struct {
	ctx    context.Context
	s      *session
	path   string
	size   int64
	budget int64
	read   int64
}

func (f *remoteFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.size {
		return 0, io.EOF
	}
	want := min(int64(len(p)), f.size-off)
	if f.read+want > f.budget {
		return 0, fmt.Errorf("reading it needs more than %d bytes", f.budget)
	}
	ask := want
	if off+want >= f.size {
		ask = want + 1 // to the end: the transfer completes, the connection stays
	}
	client, err := f.s.get()
	if err != nil {
		return 0, err
	}
	data, _, err := client.RetrieveRange(f.ctx, f.path, off, ask)
	if err != nil {
		return 0, err
	}
	f.read += int64(len(data))
	n := copy(p, data)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
