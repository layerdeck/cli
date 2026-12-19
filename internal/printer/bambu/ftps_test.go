package bambu

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/bambu-mqtt/ftps"
	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// countingConn counts the bytes read from the printer.
type countingConn struct {
	net.Conn
	n *atomic.Int64
}

func (c countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// ftpsFake is the fake printer with its FTPS file store, the driver that
// reaches it (counting what it reads), and the printer's settings.
func ftpsFake(t *testing.T) (*bambutest.Printer, *Driver, driver.Printer, *atomic.Int64) {
	t.Helper()
	printer, d, p := fake(t)
	d.FTPSPort = printer.FTPSPort
	read := &atomic.Int64{}
	dial := netx.Dial()
	d.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return countingConn{Conn: c, n: read}, nil
	}
	return printer, d, p, read
}

func previewWithin(t *testing.T, d *Driver, p driver.Printer, job driver.Job) (driver.Preview, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return d.preview(ctx, p, job)
}

var cubeJob = driver.Job{Name: "Cube", File: "/data/Metadata/plate_1.gcode"}

func TestAPreviewIsReadOverFTPSWithRangedReads(t *testing.T) {
	printer, d, p, read := ftpsFake(t)
	image := testPNG(strings.Repeat("x", 1000))
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": image}, 3<<20)
	printer.PutFile("/cache/Cube.gcode.3mf", data)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := d.readJob(ctx, p, cubeJob, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/cache/Cube.gcode.3mf" || got.Member != "Metadata/plate_1.png" || !bytes.Equal(got.PNG, image) ||
		got.Match != driver.MatchFile {
		t.Fatalf("got %q %q %q, %d bytes", got.Path, got.Member, got.Match, len(got.PNG))
	}
	if n := read.Load(); n >= 1<<20 {
		t.Fatalf("read %d bytes of a %d byte file", n, len(data))
	}
}

func TestWithoutRestThePreviewIsDownloaded(t *testing.T) {
	printer, d, p, read := ftpsFake(t)
	printer.Refuse("REST")
	data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("d")}, 1<<20)
	printer.PutFile("/cache/Cube.gcode.3mf", data)
	got, err := previewWithin(t, d, p, cubeJob)
	if err != nil || got.Member != "Metadata/plate_1.png" {
		t.Fatalf("got %q, %v", got.Member, err)
	}
	if n := read.Load(); n < int64(len(data)) {
		t.Fatalf("read %d bytes of a %d byte file: not downloaded", n, len(data))
	}
}

// A printer that refuses SIZE gives no size for any path, so the first
// candidate is taken and downloaded, as in Python, whose size() is -1 then
// and never None.
func TestWithoutSizeTheFirstCandidateIsDownloaded(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.Refuse("SIZE")
	printer.PutFile("/cache/Cube.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("s")}, 0))
	got, err := previewWithin(t, d, p, cubeJob)
	if err != nil || got.Path != "/cache/Cube.gcode.3mf" {
		t.Fatalf("got %q, %v", got.Path, err)
	}
	if _, err := previewWithin(t, d, p, driver.Job{Name: "Other"}); !errors.Is(err, ftps.ErrNotFound) {
		t.Fatalf("err = %v, want the first candidate's 550", err)
	}
}

func TestAPreviewFoundOnlyInTheListing(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.PutFile("/cache/CUBE.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("l")}, 0))
	got, err := previewWithin(t, d, p, cubeJob)
	if err != nil || got.Path != "/cache/CUBE.gcode.3mf" {
		t.Fatalf("got %q, %v", got.Path, err)
	}
}

func TestAListingRefusedForAPassingReasonFailsThePreview(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.Answer("NLST", "450 Requested file action not taken.")
	if _, err := previewWithin(t, d, p, cubeJob); err == nil || !strings.Contains(err.Error(), "450") {
		t.Fatalf("err = %v", err)
	}
}

func TestNoFileSaysWhereItLooked(t *testing.T) {
	_, d, p, _ := ftpsFake(t)
	_, err := previewWithin(t, d, p, cubeJob)
	if err == nil || !strings.Contains(err.Error(), "the job's 3MF is not on the printer (looked at /cache/Cube.gcode.3mf,") {
		t.Fatalf("err = %v", err)
	}
}

func TestTheFTPSPinAloneIsEnough(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.PutFile("/cache/Cube.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("f")}, 0))
	p.FTPSCertSHA256, p.CertSHA256 = strings.ToUpper(p.CertSHA256), strings.Repeat("ab", 32)
	if _, err := previewWithin(t, d, p, cubeJob); err != nil {
		t.Fatal(err)
	}
}

func TestAWrongPinFailsBeforeTheAccessCode(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.PutFile("/cache/Cube.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("w")}, 0))
	p.CertSHA256 = strings.Repeat("ab", 32)
	_, err := previewWithin(t, d, p, cubeJob)
	var trust *driver.TrustError
	sum := printer.CertificateSHA256()
	if !errors.Is(err, driver.ErrCertificateChanged) || !errors.As(err, &trust) || trust.Presented != hex.EncodeToString(sum[:]) {
		t.Fatalf("err = %v, want ErrCertificateChanged with the fingerprint", err)
	}
	msg := err.Error()
	if strings.Contains(msg, p.AccessCode) || !strings.Contains(msg, "printer "+p.Serial) || !strings.Contains(msg, "--preview-test") {
		t.Fatalf("err = %q", msg)
	}
}

func TestNoPinIsNotTrusted(t *testing.T) {
	_, d, p, _ := ftpsFake(t)
	p.CertSHA256 = ""
	if _, err := previewWithin(t, d, p, cubeJob); !errors.Is(err, driver.ErrNotTrusted) {
		t.Fatalf("err = %v, want ErrNotTrusted", err)
	}
}

func TestASessionReadsThePreviewAfterItIsClosed(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	image := testPNG("session")
	printer.PutFile("/cache/Cube.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": image}, 0))
	s := connect(t, d, p)
	next(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := s.(driver.Previewer).Preview(t.Context(), cubeJob)
	if err != nil || !bytes.Equal(got.PNG, image) {
		t.Fatalf("got %d bytes, %v", len(got.PNG), err)
	}
}

func TestACAFileReplacesThePinsForFTPS(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.PutFile("/cache/Cube.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("ca")}, 0))
	ca := filepath.Join(t.TempDir(), "printer.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: printer.Certificate().Raw})
	if err := os.WriteFile(ca, data, 0o600); err != nil {
		t.Fatal(err)
	}
	p.CAFile, p.CertSHA256 = ca, ""
	if _, err := previewWithin(t, d, p, cubeJob); err != nil {
		t.Fatal(err)
	}
	p.Serial = "01P00A000000009" // the certificate names another serial
	if _, err := previewWithin(t, d, p, cubeJob); !errors.Is(err, driver.ErrWrongPrinter) {
		t.Fatalf("err = %v, want ErrWrongPrinter", err)
	}
}

// A SIZE reply that is not a number leaves the size unknown, as Python's
// size() makes it -1, and the file is downloaded.
func TestASizeThatIsNotANumberIsUnknown(t *testing.T) {
	for _, reply := range []string{"213 lots", "213 -5", "213 12abc"} {
		printer, d, p, read := ftpsFake(t)
		printer.Answer("SIZE", reply)
		data := threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("n")}, 1<<20)
		printer.PutFile("/cache/Cube.gcode.3mf", data)
		got, err := previewWithin(t, d, p, cubeJob)
		if err != nil || got.Path != "/cache/Cube.gcode.3mf" {
			t.Fatalf("%q: got %q, %v", reply, got.Path, err)
		}
		if n := read.Load(); n < int64(len(data)) {
			t.Fatalf("%q: read %d bytes of a %d byte file: not downloaded", reply, n, len(data))
		}
	}
}

// A refusal that is not a size still fails the attempt.
func TestASizeRefusedForAPassingReasonFailsThePreview(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.Answer("SIZE", "450 Requested file action not taken.")
	if _, err := previewWithin(t, d, p, cubeJob); err == nil || !strings.Contains(err.Error(), "450") {
		t.Fatalf("err = %v", err)
	}
}

// stallingConn stops answering once it has read after bytes: a printer
// that went quiet in the middle of a transfer. A blocked read returns only
// when the connection is closed; no deadline ends it.
type stallingConn struct {
	net.Conn
	after   int64
	read    *atomic.Int64
	stalled chan<- struct{}
	closed  chan struct{}
	once    *sync.Once
}

func (c stallingConn) Read(p []byte) (int, error) {
	if c.read.Load() >= c.after {
		select {
		case c.stalled <- struct{}{}:
		default:
		}
		<-c.closed
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c stallingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// When its context ends, a preview read stops at once: its connections
// are closed, so a read blocked on the printer returns.
func TestAPreviewStopsWhenItsContextEnds(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	printer.Refuse("REST") // the whole file is downloaded on one data connection
	printer.PutFile("/cache/Cube.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": testPNG("x")}, 1<<20))
	stalled := make(chan struct{}, 1)
	var dials atomic.Int32
	dial := netx.Dial()
	d.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		after := int64(1 << 62) // the control connection keeps answering
		if dials.Add(1) > 1 {
			after = 64 << 10
		}
		return stallingConn{Conn: c, after: after, read: &atomic.Int64{}, stalled: stalled,
			closed: make(chan struct{}), once: &sync.Once{}}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := d.preview(ctx, p, cubeJob)
		done <- err
	}()
	select {
	case <-stalled:
	case err := <-done:
		t.Fatalf("the preview ended before the transfer stalled: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the transfer never stalled")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled preview succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the preview did not stop when its context ended")
	}
}

// The growth frames are drawn from the plate's G-code in the 3MF, read in
// ranges after the image; the image comes back even when they cannot be.
func TestTheGrowthFramesAreDrawnFromThePlatesGCode(t *testing.T) {
	printer, d, p, _ := ftpsFake(t)
	image := testPNG("f")
	g, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "bambu_studio_full_small.gcode"))
	if err != nil {
		t.Fatal(err)
	}
	printer.PutFile("/cache/Cube.gcode.3mf", threeMFWith(t, map[string][]byte{"Metadata/plate_1.png": image, "Metadata/plate_1.gcode": g}))
	got, err := previewWithin(t, d, p, cubeJob)
	if err != nil || !bytes.Equal(got.PNG, image) {
		t.Fatalf("got %d bytes, %v", len(got.PNG), err)
	}
	if got.Frames == nil || got.Frames.TotalLayers != 50 || got.Frames.Layers[len(got.Frames.Layers)-1] != 50 || !bytes.HasPrefix(got.Frames.PNG, pngMagic) {
		t.Fatalf("frames %+v", got.Frames)
	}
	gcodePath := filepath.Join("..", "..", "..", "testdata", "bambu_studio_full_small.gcode")
	if want, _ := gcode.HashFile(gcodePath); want == "" || got.GCodeHash != want {
		t.Fatalf("GCodeHash = %q, want %q", got.GCodeHash, want)
	}

	printer.PutFile("/cache/Cube.gcode.3mf", threeMF(t, map[string][]byte{"Metadata/plate_1.png": image}, 1<<10))
	got, err = previewWithin(t, d, p, cubeJob)
	if err != nil || !bytes.Equal(got.PNG, image) || got.Frames != nil {
		t.Fatalf("G-code of random bytes: image %d bytes, frames %v, %v", len(got.PNG), got.Frames != nil, err)
	}
}

// threeMFWith is a 3MF of the given members, deflated.
func threeMFWith(t *testing.T, members map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range members {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
