// Regression tests: input dead after Reconnect, and Close hanging on a silent
// network.
package session_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/holdemlab/sshdeck-core/localshell"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

// silentProxy forwards TCP until silence is called. The connections open at
// that moment then stay up but carry nothing more, like after a change of
// network on a phone. Later connections work.
type silentProxy struct {
	addr  string
	dead  chan struct{}
	mu    sync.Mutex
	conns []net.Conn
	links []*atomic.Bool // silenced
}

func newSilentProxy(t *testing.T, to string) *silentProxy {
	t.Helper()
	// Loopback's segments of 64 KiB give a socket megabytes of send buffer,
	// which would swallow a whole SSH window. With the segment size of a real
	// network and a small receive buffer, unread data blocks the sender.
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var opt error
		err := c.Control(func(fd uintptr) {
			opt = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 32<<10)
			if runtime.GOOS == "linux" { // macOS refuses more than 512 here
				opt = errors.Join(opt, syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG, 1400))
			}
		})
		return errors.Join(err, opt)
	}}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &silentProxy{addr: ln.Addr().String(), dead: make(chan struct{})}
	t.Cleanup(func() {
		ln.Close()
		close(p.dead)
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			c.Close() // releases whatever is still blocked on the network
		}
	})
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				continue
			}
			silent := &atomic.Bool{}
			p.mu.Lock()
			p.conns = append(p.conns, in, out)
			p.links = append(p.links, silent)
			p.mu.Unlock()
			go p.pipe(out, in, silent)
			go p.pipe(in, out, silent)
		}
	}()
	return p
}

func (p *silentProxy) pipe(dst, src net.Conn, silent *atomic.Bool) {
	defer dst.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if silent.Load() {
			<-p.dead
			return
		}
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *silentProxy) silence() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.links {
		s.Store(true)
	}
}

// throughJumpHost is a promptless session whose path to the jump host can go
// silent. Call it after newManager, so that the network is released before
// Shutdown runs.
func throughJumpHost(t *testing.T, command string) (session.Spec, *silentProxy) {
	t.Helper()
	jump, target := keyedServer(t), keyedServer(t)
	p := newSilentProxy(t, jump.srv.Addr)
	spec := target.spec(t, command)
	trust(t, spec.Settings.KnownHosts, p.addr, jump.srv.HostKey)
	h := hopAt(t, p.addr, "j")
	h.Identity = jump.key
	spec.Hops = append([]sshclient.Hop{h}, spec.Hops...)
	return spec, p
}

// stuckWrite starts a write that the far end does not take and makes sure it
// has not returned.
func stuckWrite(t *testing.T, m *session.Manager, id session.ID) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- m.Write(id, make([]byte, 4<<20)) }()
	select {
	case err := <-done:
		t.Fatalf("setup: the large write returned (%v)", err)
	case <-time.After(700 * time.Millisecond):
	}
}

// Input of a reconnected session works although a write (and a
// resize) of the previous connection never returned.
func TestInputAfterReconnectFromSilentNetwork(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	spec, p := throughJumpHost(t, "cat")
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	rec.state(t, 0, session.StateConnected)

	p.silence()
	stuckWrite(t, m, id)
	go m.Resize(id, 100, 30) // may block on the dead connection

	if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
	from := rec.len()
	if err := m.Reconnect(id, nil); err != nil {
		t.Fatal(err)
	}
	rec.state(t, from, session.StateConnected)
	if err := within(t, closeBound, "Write after Reconnect", func() error {
		return m.Write(id, []byte("ping"))
	}); err != nil {
		t.Fatal(err)
	}
	rec.waitOutput(t, from, "ping")
	if err := within(t, closeBound, "Resize after Reconnect", func() error {
		return m.Resize(id, 90, 25)
	}); err != nil {
		t.Fatal(err)
	}
}

// Close, Remove and Shutdown return within 5 s with a jump host, a
// listening remote forward and a write backlog on a silent network.
func TestCloseOnSilentNetwork(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*session.Manager, session.ID) error{
		"Close":    func(m *session.Manager, id session.ID) error { return m.Close(id) },
		"Remove":   func(m *session.Manager, id session.ID) error { return m.Remove(id) },
		"Shutdown": func(m *session.Manager, _ session.ID) error { m.Shutdown(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newManager(t, session.Options{})
			spec, p := throughJumpHost(t, "cat")
			// the remote forward first: it must not keep the local one open
			spec.Forwards = []string{"R 0:127.0.0.1:1", "L 0:127.0.0.1:1"}
			id := open(t, m, spec, nil)
			waitState(t, m, id, session.StateConnected)
			waitForward(t, m, id, 0, tunnel.Listening)
			local := waitForward(t, m, id, 1, tunnel.Listening).Stats.Addr

			p.silence()
			stuckWrite(t, m, id)
			if err := within(t, closeBound, name, func() error { return end(m, id) }); err != nil {
				t.Fatal(err)
			}
			refused(t, local)
			if name != "Close" {
				if l := m.List(); len(l) != 0 {
					t.Errorf("still listed: %+v", l)
				}
				return
			}
			if in := info(t, m, id); in.State != session.StateClosed || in.Reason != "" {
				t.Errorf("Info = %+v", in)
			}
			// forward calls are not held up by the dead connection either
			if err := within(t, closeBound, "AddForward after Close", func() error {
				_, err := m.AddForward(id, "D 0")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := m.Reconnect(id, nil); err != nil {
				t.Fatal(err)
			}
			waitState(t, m, id, session.StateConnected)
			waitForward(t, m, id, 1, tunnel.Listening)
			waitForward(t, m, id, 2, tunnel.Listening)
		})
	}
}

const (
	stuckLocalEnv = "SSHDECK_CORE_STUCK_LOCAL_HELPER"
	stuckLocalOK  = "stuck-local-input: ok"
)

// TestStuckLocalInputHelper is the body of TestLocalInputAfterReconnect. It
// runs in its own process, which takes the never-returning pty write (and its
// thread: Close cannot interrupt it) with it.
func TestStuckLocalInputHelper(t *testing.T) {
	if os.Getenv(stuckLocalEnv) == "" {
		t.Skip("helper for TestLocalInputAfterReconnect")
	}
	// a program that never reads its terminal; raw mode, or input is discarded
	spec := localSpec(t, "stty raw -echo; echo ready; exec sleep 60")
	m := session.NewManager(session.Options{})
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	rec.waitOutput(t, 0, "ready")
	stuckWrite(t, m, id)
	if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
	spec.Command = "read x; echo got-$x"
	from := rec.len()
	if err := m.Reconnect(id, &spec); err != nil {
		t.Fatal(err)
	}
	rec.state(t, from, session.StateConnected)
	if err := within(t, closeBound, "Write after Reconnect", func() error {
		return m.Write(id, []byte("again\r"))
	}); err != nil {
		t.Fatal(err)
	}
	rec.waitOutput(t, from, "got-again")
	rec.state(t, from, session.StateClosed)
	fmt.Println(stuckLocalOK)
}

// The same for a local shell.
func TestLocalInputAfterReconnect(t *testing.T) {
	t.Parallel()
	if !localshell.Supported() {
		t.Skip("no pty here")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStuckLocalInputHelper$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), stuckLocalEnv+"=1", "GORACE=atexit_sleep_ms=0")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), stuckLocalOK) || err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}
