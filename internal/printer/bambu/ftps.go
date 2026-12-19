package bambu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/bambu-mqtt/ftps"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/printer/driver"
)

const (
	// previewTotal bounds one whole attempt at a job's preview.
	previewTotal = 60 * time.Second
	// previewStep bounds the handshake and each command.
	previewStep = 10 * time.Second
)

// ftpsSource is the printer's file store over FTPS on 990: implicit TLS
// with the printer's pin (the MQTT one, or the one pinned for FTPS) or its
// CA file, checked before the access code is sent (Python 1.6.13's
// FtpsSource). It dials on first use, and again after a call left the
// connection closed: a ranged read cut short closes it. Each step has
// previewStep, and none goes past the deadline. abort closes every
// connection it opened, from any goroutine, so a read blocked on the
// printer returns at once.
type ftpsSource struct {
	d        *Driver
	p        driver.Printer
	deadline time.Time
	client   *ftps.Client

	mu      sync.Mutex
	conns   []net.Conn
	aborted bool
}

var _ fileSource = (*ftpsSource)(nil)

// clock is ftps's: a step's deadline is previewStep from now, or the
// attempt's deadline when that is sooner.
func (s *ftpsSource) clock() time.Time {
	now := time.Now()
	if latest := s.deadline.Add(-previewStep); now.After(latest) {
		return latest
	}
	return now
}

func (s *ftpsSource) conn(ctx context.Context) (*ftps.Client, error) {
	if s.client != nil && !s.client.Closed() {
		return s.client, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t := &trust{}
	cfg, err := t.config(s.p, s.p.CertSHA256, s.p.FTPSCertSHA256)
	if err != nil {
		return nil, err
	}
	c, err := ftps.Dial(ctx, s.p.Address, s.p.AccessCode, ftps.Options{
		Port: s.d.FTPSPort, Timeout: previewStep, TLSConfig: cfg, Dialer: dialer(s.dial), Now: s.clock,
	})
	if err != nil {
		if refused := t.refused(); refused != nil {
			return nil, s.untrusted(refused)
		}
		return nil, err
	}
	s.client = c
	return c, nil
}

// dial opens a control or a data connection and keeps it for abort. One
// that opens after abort is closed at once.
func (s *ftpsSource) dial(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := s.d.dialer()(ctx, network, address)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aborted {
		_ = c.Close()
		return nil, context.Canceled
	}
	s.conns = append(s.conns, c)
	return c, nil
}

// abort closes every connection: the attempt's context ended.
func (s *ftpsSource) abort() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aborted = true
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
}

// untrusted says which printer's FTPS server was refused, and how a person
// reviews a certificate it presents that is not the pinned one.
func (s *ftpsSource) untrusted(err error) error {
	err = fmt.Errorf("the FTPS server of printer %s: %w", s.p.Serial, err)
	if errors.Is(err, driver.ErrCertificateChanged) {
		return fmt.Errorf("%w. The access code was not sent. Review the certificate with %s", err,
			hint.Command("ams", "--serial", s.p.Serial, "--preview-test", "preview.png"))
	}
	return err
}

// Size is the file's length: errNoFile for 550, -1 when the printer does
// not know SIZE or answers it with something that is not a length (Python's
// size()).
func (s *ftpsSource) Size(ctx context.Context, path string) (int64, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return 0, err
	}
	n, err := c.Size(ctx, path)
	switch {
	case errors.Is(err, ftps.ErrNotFound):
		return 0, errNoFile
	case errors.Is(err, ftps.ErrUnsupported), err != nil && notALength(c, path, err):
		return -1, nil
	}
	return n, err
}

// notALength is ftps's error for a SIZE that succeeded (a 2xx reply, the
// connection still open) but gave no length: "ftps SIZE <path>: 213 ...".
// ftps gives it no type of its own; a refusal reads "ftps SIZE <path>:"
// followed by a reply of another class.
func notALength(c *ftps.Client, path string, err error) bool {
	return !c.Closed() && strings.HasPrefix(err.Error(), "ftps SIZE "+path+": 2")
}

// SupportsRest is false too when the printer cannot be asked: the
// download that follows then reports why.
func (s *ftpsSource) SupportsRest(ctx context.Context) bool {
	c, err := s.conn(ctx)
	if err != nil {
		return false
	}
	ok, err := c.SupportsRest(ctx)
	return err == nil && ok
}

func (s *ftpsSource) ReadRange(ctx context.Context, path string, offset, length int64) ([]byte, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return nil, err
	}
	data, _, err := c.RetrieveRange(ctx, path, offset, length)
	return data, err
}

func (s *ftpsSource) ReadAll(ctx context.Context, path string, limit int64, w io.Writer) (int64, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return 0, err
	}
	n, err := c.RetrieveTo(ctx, path, w, limit)
	if errors.Is(err, ftps.ErrTooLarge) {
		return n, &previewError{msg: fmt.Sprintf("%s is over %d MB. Not downloading it", path, limit>>20)}
	}
	return n, err
}

// Names lists a folder. A printer that does not know NLST has an empty
// one, as in Python; a passing fault (4xx) is an error, so it never reads
// as no files.
func (s *ftpsSource) Names(ctx context.Context, dir string) ([]string, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return nil, err
	}
	names, err := c.Names(ctx, dir)
	if errors.Is(err, ftps.ErrUnsupported) {
		return nil, nil
	}
	return names, err
}

func (s *ftpsSource) Close() {
	if s.client != nil {
		_ = s.client.Close()
	}
}

// preview reads a job's plate image and grams from printer p over FTPS,
// within previewTotal.
func (d *Driver) preview(ctx context.Context, p driver.Printer, job driver.Job) (driver.Preview, error) {
	return d.readJob(ctx, p, job, true)
}

// readJob is preview, with the growth frames only when frames is true.
func (d *Driver) readJob(ctx context.Context, p driver.Printer, job driver.Job, frames bool) (driver.Preview, error) {
	deadline := time.Now().Add(previewTotal)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	src := &ftpsSource{d: d, p: p, deadline: deadline}
	defer src.Close()
	stop := context.AfterFunc(ctx, src.abort)
	defer stop()
	got, err := readPreviewFrames(ctx, src, job.File, job.Name, frames)
	if err == nil {
		got.Match = driver.MatchFile
	}
	return got, err
}
