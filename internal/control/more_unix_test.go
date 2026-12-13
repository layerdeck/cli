//go:build unix

package control

import (
	"encoding/json"
	"net"
	"testing"
)

// restarter answers daemon.restart and records when its restart starts.
type restarter struct {
	counter
	started chan struct{}
}

func (r *restarter) Restart() (RestartInfo, func()) {
	return RestartInfo{Executable: "/x/layerdeck", Now: true}, func() { close(r.started) }
}

// The restart starts only once the client has read the answer and hung
// up: a daemon that stops first would cut its own answer off.
func TestARestartStartsOnlyAfterItsAnswerIsRead(t *testing.T) {
	r := &restarter{started: make(chan struct{})}
	serveHandler(t, r)
	conn, err := net.Dial("unix", Path())
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(conn)
	dec := json.NewDecoder(conn)
	var hello, reply Message
	if err := enc.Encode(Message{Type: "handshake", Version: ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&hello); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(Message{Type: "daemon.restart"}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&reply); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.started:
		t.Error("the restart started before the client hung up")
	default:
	}
	if reply.Type != "ok" || reply.Restart == nil || reply.Restart.Executable != "/x/layerdeck" {
		t.Errorf("reply %+v", reply)
	}
	_ = conn.Close()
	<-r.started
}
