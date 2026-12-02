package outbox

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type answer struct {
	status int
	body   string
	header map[string]string
}

type request struct {
	Method, Path, Auth string
	Raw                []byte
	Body               map[string]any
}

// fakeServer answers in order, then 201 {}; Server in test_outbox.py.
type fakeServer struct {
	mu       sync.Mutex
	answers  []answer
	requests []request
	delay    time.Duration
	hang     bool          // never answer: wait for the client to give up
	gate     chan struct{} // when set, answer only once it is closed
	started  chan struct{} // one value per request, as it arrives
	url      string
}

func newServer(t *testing.T, delay time.Duration, answers ...answer) *fakeServer {
	t.Helper()
	s := &fakeServer{answers: answers, delay: delay, started: make(chan struct{}, 1000)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		s.mu.Lock()
		s.requests = append(s.requests, request{r.Method, r.URL.Path, r.Header.Get("Authorization"), raw, body})
		next := answer{status: 201, body: "{}"}
		if len(s.answers) > 0 {
			next, s.answers = s.answers[0], s.answers[1:]
		}
		hang, delay, gate := s.hang, s.delay, s.gate
		s.mu.Unlock()
		select {
		case s.started <- struct{}{}:
		default:
		}
		if hang {
			<-r.Context().Done()
			return
		}
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		time.Sleep(delay)
		for k, v := range next.header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

// hold keeps every request open until release is called.
func (s *fakeServer) hold() (release func()) {
	gate := make(chan struct{})
	s.mu.Lock()
	s.gate = gate
	s.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

// stall makes the server take requests and never answer them.
func (s *fakeServer) stall() {
	s.mu.Lock()
	s.hang = true
	s.mu.Unlock()
}

func (s *fakeServer) reqs() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]request(nil), s.requests...)
}

func (s *fakeServer) keys() []string {
	var out []string
	for _, r := range s.reqs() {
		k, _ := r.Body["key"].(string)
		out = append(out, k)
	}
	return out
}

// freeURL is a server address nothing listens on.
func freeURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr
}

// captureSaid is captureLog that also forgets what sayOnce already said in
// this process.
func captureSaid(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := captureLog(t)
	resetSaid()
	return buf
}
