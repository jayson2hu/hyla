package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"hyla/internal/proto"
)

// flakySocket is a socket of a test's whose connections fail to be taken
// a few times, as a queue with no room for the one that came does, and
// are taken after that.
type flakySocket struct {
	mu    sync.Mutex
	fails int
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *flakySocket) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.fails > 0 {
		l.fails--
		l.mu.Unlock()
		return nil, errors.New("no room for the connection that came")
	}
	l.mu.Unlock()
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *flakySocket) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *flakySocket) Addr() net.Addr { return &net.UnixAddr{Name: "hylad.sock", Net: "unix"} }

// TestAcceptSocketSurvivesAnError checks that the socket takes the
// connections that come after one its listener could not take, rather
// than ending on it: a daemon that stopped taking them runs, answers
// none, and leaves every client of it waiting on an i/o timeout that
// never ends.
func TestAcceptSocketSurvivesAnError(t *testing.T) {
	d := testDaemon(t)
	var logged strings.Builder
	d.log = log.New(&logged, "", 0)
	ln := &flakySocket{fails: 2, conns: make(chan net.Conn, 1), done: make(chan struct{})}
	ended := make(chan struct{})
	go func() {
		d.acceptSocket(ln)
		close(ended)
	}()
	t.Cleanup(func() { ln.Close() })

	// The connection that follows the errors is served: its welcome comes
	// back, as the app's does on connecting.
	client, server := net.Pipe()
	defer client.Close()
	ln.conns <- server
	client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(client, `{"kind":"control3"}`+"\n"); err != nil {
		t.Fatalf("the connection after the accept errors was not taken: %v (hylad logged %q)", err, logged.String())
	}
	line, err := bufio.NewReader(client).ReadString('\n')
	if err != nil {
		t.Fatalf("no welcome after the accept errors: %v (hylad logged %q)", err, logged.String())
	}
	var w proto.Welcome
	if err := json.Unmarshal([]byte(line), &w); err != nil {
		t.Fatalf("welcome %q: %v", line, err)
	}
	if w.PID != os.Getpid() {
		t.Errorf("the welcome is of pid %d, not of this hylad's %d", w.PID, os.Getpid())
	}
	if !strings.Contains(logged.String(), "trying again") {
		t.Errorf("the errors are not logged: %q", logged.String())
	}

	// Closing the socket ends it.
	ln.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop takes connections after its socket closed")
	}
}
