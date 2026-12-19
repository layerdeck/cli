package bambu

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/gcode"
)

// fakeSource is the printer's file store in memory.
type fakeSource struct {
	files   map[string][]byte
	sizes   map[string]int64 // a size to report instead of the file's own
	noRest  bool
	noSizes bool // SIZE is refused: every size is unknown
	listing map[string][]string
	// rangeErr fails every ranged read; short makes them send nothing.
	rangeErr error
	short    bool

	sized     []string
	listed    []string
	ranges    [][3]int64 // offset, length asked, bytes sent
	downloads []string
}

func (f *fakeSource) Size(_ context.Context, path string) (int64, error) {
	f.sized = append(f.sized, path)
	data, ok := f.files[path]
	switch {
	case !ok:
		return 0, errNoFile
	case f.noSizes:
		return -1, nil
	}
	if n, ok := f.sizes[path]; ok {
		return n, nil
	}
	return int64(len(data)), nil
}

func (f *fakeSource) SupportsRest(context.Context) bool { return !f.noRest }

func (f *fakeSource) ReadRange(_ context.Context, path string, offset, length int64) ([]byte, error) {
	if f.rangeErr != nil {
		return nil, f.rangeErr
	}
	data := f.files[path]
	end := min(offset+length, int64(len(data)))
	if f.short || offset >= end {
		f.ranges = append(f.ranges, [3]int64{offset, length, 0})
		return nil, nil
	}
	f.ranges = append(f.ranges, [3]int64{offset, length, end - offset})
	return append([]byte(nil), data[offset:end]...), nil
}

func (f *fakeSource) ReadAll(_ context.Context, path string, limit int64, w io.Writer) (int64, error) {
	f.downloads = append(f.downloads, path)
	data := f.files[path]
	if int64(len(data)) > limit {
		_, _ = w.Write(data[:limit+1])
		return limit + 1, &previewError{msg: path + " is over the cap"}
	}
	n, err := w.Write(data)
	return int64(n), err
}

func (f *fakeSource) Names(_ context.Context, dir string) ([]string, error) {
	f.listed = append(f.listed, dir)
	return append([]string(nil), f.listing[dir]...), nil
}

func (f *fakeSource) fetched() int64 {
	var n int64
	for _, r := range f.ranges {
		n += r[2]
	}
	return n
}

// testPNG is a PNG header, an IHDR chunk and tag: what the preview code
// checks of an image.
func testPNG(tag string) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], 512)
	binary.BigEndian.PutUint32(ihdr[4:], 512)
	copy(ihdr[8:], []byte{8, 6, 0, 0, 0})
	var b bytes.Buffer
	b.Write(pngMagic)
	_ = binary.Write(&b, binary.BigEndian, uint32(len(ihdr)))
	b.WriteString("IHDR")
	b.Write(ihdr)
	_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...)))
	b.WriteString(tag)
	return b.Bytes()
}

// threeMF is a 3MF-like ZIP: the members given, compressed, after a plate
// G-code of gcodeSize random (incompressible) bytes, stored, as a sliced
// .gcode.3mf has.
func threeMF(t *testing.T, members map[string][]byte, gcodeSize int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name string, data []byte, method uint16) {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	write("[Content_Types].xml", []byte("<Types/>"), zip.Deflate)
	if gcodeSize > 0 {
		g := make([]byte, gcodeSize)
		_, _ = rand.Read(g)
		write("Metadata/plate_1.gcode", g, zip.Store)
	}
	for name, data := range members {
		write(name, data, zip.Deflate)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestTheGramsFollowThePlateEvenWithoutAPicture(t *testing.T) {
	info := []byte(`<config>
		<plate><metadata key="index" value="1"/><filament id="1" used_g="99"/></plate>
		<plate><metadata key="index" value="2"/><filament id="3" used_g="12.35"/></plate></config>`)
	for _, image := range []bool{true, false} {
		members := map[string][]byte{"Metadata/slice_info.config": info}
		if image {
			members["Metadata/plate_2.png"] = testPNG("")
		}
		src := &fakeSource{files: map[string][]byte{"/cache/Test.3mf": threeMF(t, members, 0)}}
		got, err := readPreview(context.Background(), src, "Metadata/plate_2.gcode", "Test")
		if err != nil {
			t.Fatalf("image %v: %v", image, err)
		}
		if !reflect.DeepEqual(got.FilamentG, []float64{0, 0, 12.35}) || (got.PNG != nil) != image {
			t.Errorf("image %v: grams %v, png %d bytes", image, got.FilamentG, len(got.PNG))
		}
	}
}

func TestEachCandidateIsSizedBeforeTheListingIsRead(t *testing.T) {
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("l")}, 0)
	src := &fakeSource{
		files:   map[string][]byte{"/cache/CUBE.gcode.3mf": data},
		listing: map[string][]string{"/cache": {"other.3mf", "CUBE.gcode.3mf"}},
	}
	got, err := readPreview(context.Background(), src, "", "Cube")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/cache/Cube.gcode.3mf", "/Cube.gcode.3mf", "/cache/Cube.3mf", "/Cube.3mf", "/cache/CUBE.gcode.3mf"}
	if got.Path != "/cache/CUBE.gcode.3mf" || !reflect.DeepEqual(src.sized, want) || !reflect.DeepEqual(src.listed, []string{"/cache"}) {
		t.Fatalf("path %q, sized %q, listed %q", got.Path, src.sized, src.listed)
	}
}

func TestACandidateThatIsThereIsNotLookedForInTheListing(t *testing.T) {
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("c")}, 0)
	src := &fakeSource{files: map[string][]byte{"/Cube.gcode.3mf": data}}
	got, err := readPreview(context.Background(), src, "", "Cube")
	if err != nil || got.Path != "/Cube.gcode.3mf" || len(src.listed) != 0 {
		t.Fatalf("path %q, err %v, listed %q", got.Path, err, src.listed)
	}
}

func TestRangedReadsFetchTheTailAndTheMemberOnly(t *testing.T) {
	image := testPNG(strings.Repeat("x", 1000))
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": image}, 3<<20)
	src := &fakeSource{files: map[string][]byte{"/cache/Cube.gcode.3mf": data}}
	got, err := readPreview(context.Background(), src, "/data/Metadata/plate_1.gcode", "Cube")
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/cache/Cube.gcode.3mf" || got.Member != "Metadata/plate_1.png" || !bytes.Equal(got.PNG, image) {
		t.Fatalf("got %q %q, %d bytes", got.Path, got.Member, len(got.PNG))
	}
	if n := src.fetched(); n >= 300<<10 || len(src.downloads) != 0 {
		t.Fatalf("fetched %d bytes of %d, downloads %q", n, len(data), src.downloads)
	}
	// The read that reaches the end asks for one byte more than is left.
	last := src.ranges[0]
	if last[0]+last[1] != int64(len(data))+1 {
		t.Errorf("first range %v of a %d byte file", last, len(data))
	}
}

func TestTheRangeReaderServesReadsFromWhatItFetched(t *testing.T) {
	data := bytes.Repeat(func() []byte {
		b := make([]byte, 256)
		for i := range b {
			b[i] = byte(i)
		}
		return b
	}(), 1024)
	src := &fakeSource{files: map[string][]byte{"/f": data}}
	r := &rangeReader{ctx: context.Background(), src: src, path: "/f", size: int64(len(data)), block: 4096, budget: previewRangeBudget}
	read := func(off, n int64) []byte {
		t.Helper()
		p := make([]byte, n)
		got, err := r.ReadAt(p, off)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		return p[:got]
	}
	if got := read(int64(len(data))-10, 10); !bytes.Equal(got, data[len(data)-10:]) {
		t.Fatalf("tail %v", got)
	}
	if got := read(100, 50); !bytes.Equal(got, data[100:150]) {
		t.Fatal("100:150")
	}
	if got := read(150, 5000); !bytes.Equal(got, data[150:5150]) {
		t.Fatal("150:5150")
	}
	calls := len(src.ranges)
	if got := read(120, 30); !bytes.Equal(got, data[120:150]) || len(src.ranges) != calls {
		t.Fatalf("a cached range was fetched again: %d calls, then %d", calls, len(src.ranges))
	}
	if got := read(int64(len(data))-5, 10); len(got) != 5 {
		t.Fatalf("a read past the end gave %d bytes", len(got))
	}
	tiny := &rangeReader{ctx: context.Background(), src: src, path: "/f", size: int64(len(data)), block: 4096, budget: 8192}
	_, err := tiny.ReadAt(make([]byte, 20000), 0)
	var pe *previewError
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), "needs more than 8192 bytes") {
		t.Fatalf("err = %v", err)
	}
	if _, again := tiny.ReadAt(make([]byte, 1), 0); !errors.Is(again, err) {
		t.Fatalf("a read after the failure gave %v", again)
	}
}

func TestWithoutRestTheFileIsDownloadedUnderACap(t *testing.T) {
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("d")}, 0)
	src := &fakeSource{files: map[string][]byte{"/cache/Cube.gcode.3mf": data}, noRest: true}
	got, err := readPreview(context.Background(), src, "", "Cube")
	if err != nil || got.Member != "Metadata/plate_1.png" {
		t.Fatalf("got %q, %v", got.Member, err)
	}
	if !reflect.DeepEqual(src.downloads, []string{"/cache/Cube.gcode.3mf"}) || len(src.ranges) != 0 {
		t.Fatalf("downloads %q, ranges %v", src.downloads, src.ranges)
	}
	big := &fakeSource{
		files: map[string][]byte{"/cache/Cube.gcode.3mf": data}, noRest: true,
		sizes: map[string]int64{"/cache/Cube.gcode.3mf": previewDownloadCap + 1},
	}
	_, err = readPreview(context.Background(), big, "", "Cube")
	if err == nil || !strings.Contains(err.Error(), "over the 52428800 byte cap") || len(big.downloads) != 0 {
		t.Fatalf("err = %v, downloads %q", err, big.downloads)
	}
}

func TestAnUnknownOrZeroSizeIsDownloaded(t *testing.T) {
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("u")}, 0)
	unknown := &fakeSource{files: map[string][]byte{"/Cube.3mf": data}, noSizes: true}
	if got, err := readPreview(context.Background(), unknown, "", "Cube"); err != nil || got.Path != "/Cube.3mf" {
		t.Fatalf("got %q, %v", got.Path, err)
	}
	zero := &fakeSource{files: map[string][]byte{"/Cube.3mf": data}, sizes: map[string]int64{"/Cube.3mf": 0}}
	if _, err := readPreview(context.Background(), zero, "", "Cube"); err != nil {
		t.Fatal(err)
	}
	for _, src := range []*fakeSource{unknown, zero} {
		if !reflect.DeepEqual(src.downloads, []string{"/Cube.3mf"}) || len(src.ranges) != 0 {
			t.Errorf("downloads %q, ranges %v", src.downloads, src.ranges)
		}
	}
}

func TestARangedReadThatFailsFallsBackToTheDownload(t *testing.T) {
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("f")}, 0)
	src := &fakeSource{files: map[string][]byte{"/cache/Cube.gcode.3mf": data}, rangeErr: errors.New("ftps read: connection reset")}
	got, err := readPreview(context.Background(), src, "", "Cube")
	if err != nil || got.Member != "Metadata/plate_1.png" || len(src.downloads) != 1 {
		t.Fatalf("got %q, %v, downloads %q", got.Member, err, src.downloads)
	}
}

// Python's RangeFile raises PreviewError past its budget or when the
// printer sends nothing, which read_preview does not catch: the attempt
// fails, and nothing is downloaded.
func TestAPrinterThatSendsNothingFailsTheAttempt(t *testing.T) {
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("n")}, 0)
	src := &fakeSource{files: map[string][]byte{"/cache/Cube.gcode.3mf": data}, short: true}
	_, err := readPreview(context.Background(), src, "", "Cube")
	if err == nil || !strings.Contains(err.Error(), "the printer sent nothing for /cache/Cube.gcode.3mf") || len(src.downloads) != 0 {
		t.Fatalf("err = %v, downloads %q", err, src.downloads)
	}
}

func TestADownloadOverTheSpoolGoesToATemporaryFileThatIsRemoved(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	image := testPNG("big")
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": image}, previewSpoolMax+1)
	src := &fakeSource{files: map[string][]byte{"/cache/Cube.gcode.3mf": data}, noRest: true}
	s := &spool{max: previewSpoolMax}
	if _, err := src.ReadAll(context.Background(), "/cache/Cube.gcode.3mf", previewDownloadCap, s); err != nil {
		t.Fatal(err)
	}
	if s.file == nil {
		t.Fatal("the download stayed in memory")
	}
	s.close()
	got, err := readPreview(context.Background(), src, "", "Cube")
	if err != nil || !bytes.Equal(got.PNG, image) {
		t.Fatalf("got %d bytes, %v", len(got.PNG), err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestNothingThereSaysWhereItLooked(t *testing.T) {
	src := &fakeSource{}
	_, err := readPreview(context.Background(), src, "", "Cube")
	var pe *previewError
	if !errors.As(err, &pe) || pe.tried[0] != "/cache/Cube.gcode.3mf" ||
		err.Error() != "the job's 3MF is not on the printer (looked at /cache/Cube.gcode.3mf, /Cube.gcode.3mf, /cache/Cube.3mf, /Cube.3mf)"+
			", and it lists no files in /cache or / (is a USB drive in it?)" {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(src.listed, []string{"/cache", "/"}) {
		t.Fatalf("listed %q", src.listed)
	}
}

func TestAPrinterWithOtherFilesIsNotAskedForAUSBDrive(t *testing.T) {
	src := &fakeSource{listing: map[string][]string{"/cache": {"Other.gcode.3mf"}}}
	_, err := readPreview(context.Background(), src, "", "Cube")
	if err == nil || !strings.HasSuffix(err.Error(), "/Cube.3mf)") {
		t.Fatalf("err = %v", err)
	}
}

func TestAJobWithoutANameIsNotAskedForAUSBDrive(t *testing.T) {
	_, err := readPreview(context.Background(), &fakeSource{}, "/data/Metadata/plate_1.gcode", "")
	if err == nil || strings.Contains(err.Error(), "USB") {
		t.Fatalf("err = %v", err)
	}
}

func TestAListingThatFailsFailsTheAttempt(t *testing.T) {
	src := &failingNames{fakeSource: &fakeSource{}}
	if _, err := readPreview(context.Background(), src, "", "Cube"); err == nil || !strings.Contains(err.Error(), "450") {
		t.Fatalf("err = %v", err)
	}
}

type failingNames struct{ *fakeSource }

func (f *failingNames) Names(context.Context, string) ([]string, error) {
	return nil, errors.New("ftps NLST /cache: 450 Requested file action not taken")
}

func TestAFileThatIsNotAZipIsAnError(t *testing.T) {
	for _, rest := range []bool{true, false} {
		src := &fakeSource{files: map[string][]byte{"/cache/Cube.gcode.3mf": bytes.Repeat([]byte("G1 X0\n"), 100)}, noRest: !rest}
		_, err := readPreview(context.Background(), src, "", "Cube")
		if err == nil || !strings.Contains(err.Error(), "/cache/Cube.gcode.3mf is not a 3MF") {
			t.Errorf("rest %v: err = %v", rest, err)
		}
	}
}

func TestA3MFWithoutAnImageOrGramsIsAnError(t *testing.T) {
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": []byte("<html>")}, 0)
	src := &fakeSource{files: map[string][]byte{"/cache/Cube.gcode.3mf": data}}
	_, err := readPreview(context.Background(), src, "", "Cube")
	if err == nil || err.Error() != "the 3MF has no usable image of plate 1" || len(src.downloads) != 0 {
		t.Fatalf("err = %v, downloads %q", err, src.downloads)
	}
}

func TestPNGValidation(t *testing.T) {
	for _, c := range []struct {
		data []byte
		want bool
	}{
		{testPNG(""), true},
		{nil, false},
		{[]byte("\xff\xd8\xff"), false},
		{append(testPNG(""), make([]byte, gcode.MaxPreviewBytes)...), false},
	} {
		if got := validPreview(c.data); got != c.want {
			t.Errorf("validPreview(%d bytes) = %v", len(c.data), got)
		}
	}
}

func TestThePlateNumber(t *testing.T) {
	for in, want := range map[string]int{
		"/data/Metadata/plate_3.gcode": 3, "Metadata/plate_12.gcode": 12, " /data/Metadata/PLATE_2.GCODE ": 2,
		"Cube.gcode.3mf": 0, "/data/Metadata/plate_0.gcode": 0, "plate_1234.gcode": 0,
	} {
		if got := plateFromGcodeFile(in); got != want {
			t.Errorf("plateFromGcodeFile(%q) = %d, want %d", in, got, want)
		}
	}
	if got := plateFromMembers([]string{"Metadata/plate_4.gcode", "Metadata/plate_4.png"}); got != 4 {
		t.Errorf("one plate: %d", got)
	}
	if got := plateFromMembers([]string{"Metadata/plate_1.gcode", "Metadata/plate_2.gcode"}); got != 0 {
		t.Errorf("two plates: %d", got)
	}
	if got := plateFromMembers([]string{"plate_4.gcode"}); got != 0 {
		t.Errorf("outside Metadata: %d", got)
	}
}

func TestSliceInfoMustBeOneWellFormedDocument(t *testing.T) {
	for _, doc := range []string{
		`<config><plate/></config><config/>`,
		`text<config/>`,
		`<config><plate></config>`,
		``,
	} {
		if _, err := parseXML([]byte(doc)); err == nil {
			t.Errorf("parseXML(%q) took it", doc)
		}
	}
	if _, err := parseXML([]byte("<?xml version=\"1.0\"?>\n<!-- c --><config/>\n")); err != nil {
		t.Errorf("a declaration and a comment: %v", err)
	}
}

// ElementTree takes a document that starts with a UTF-8 byte order mark,
// with or without a declaration, and so do the grams.
func TestSliceInfoMayStartWithAByteOrderMark(t *testing.T) {
	for _, doc := range []string{
		"\ufeff<config><plate><filament id=\"1\" used_g=\"2.5\"/></plate></config>",
		"\ufeff<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<config><plate><filament id=\"1\" used_g=\"2.5\"/></plate></config>",
	} {
		root, err := parseXML([]byte(doc))
		if err != nil {
			t.Fatalf("parseXML(%q) = %v", doc, err)
		}
		if got := filamentGrams(root.children("plate")[0]); !reflect.DeepEqual(got, []float64{2.5}) {
			t.Errorf("grams %v", got)
		}
	}
	if _, err := parseXML([]byte("<config/>\ufeff")); err == nil {
		t.Error("a byte order mark after the element was taken")
	}
}

// Expat refuses an element that repeats an attribute, so Python reads no
// grams from such a document; neither does this.
func TestARepeatedAttributeRefusesTheDocument(t *testing.T) {
	for _, doc := range []string{
		`<config><plate><filament id="1" used_g="2" used_g="9"/></plate></config>`,
		`<config a="1" a="1"/>`,
		`<config xmlns:x="urn:x" xmlns:y="urn:x"><plate x:k="1" y:k="2"/></config>`,
	} {
		if _, err := parseXML([]byte(doc)); err == nil {
			t.Errorf("parseXML(%q) took it", doc)
		}
	}
	if _, err := parseXML([]byte(`<config xmlns:x="urn:x"><plate k="1" x:k="2"/></config>`)); err != nil {
		t.Errorf("one name in two namespaces: %v", err)
	}
}

func TestARangeReaderThatKeepsTwoBlocksForgetsTheOlderOnes(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 1000)
	src := &fakeSource{files: map[string][]byte{"f": data}}
	r := &rangeReader{ctx: t.Context(), src: src, path: "f", size: int64(len(data)), block: 1000, budget: 1 << 20, keep: 2}
	got, err := io.ReadAll(io.NewSectionReader(r, 0, int64(len(data))))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
	if len(r.segments) != 2 {
		t.Fatalf("%d segments kept", len(r.segments))
	}
}
