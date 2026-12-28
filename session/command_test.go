package session_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
)

// ---- server ----

// How the server treats the next session channel.
const (
	chanAccept int32 = iota
	chanRefuse       // rejected with refusal
	chanHold         // answered only once release is closed
	chanMute         // never answered; for a pty request only
)

const refusal = "no more sessions on this test server"

// cmdServer is an SSH server that sshtest cannot play: it refuses or holds back
// channels, pty and exec requests, and records terminals, window changes,
// signals and closed channels. Its shell prompts, echoes and exits on Ctrl-D
// with status 0 and on Ctrl-E with status 3. It refuses every command that
// begins with "refused".
//
// Commands: cat, say:TEXT, split, exit:N, ignore-stdin:N, both:N, signal, drop, wait,
// flood-out, flood-err, refused, mute, slow, and the key installation of InstallKey.
type cmdServer struct {
	addr    string
	hostKey ssh.PublicKey
	key     string // identity file it accepts

	mode    atomic.Int32
	pty     atomic.Int32 // the same for pty requests
	held    atomic.Int32 // channel opens and pty requests held back
	release chan struct{}

	mu      sync.Mutex
	execs   []string
	signals []string
	closed  []string // command of each channel that has ended; "" without exec
	ptys    []string // "command term WxH" of each command or shell with a terminal
	sizes   []string // "command WxH" of each window change; the command of the shell is "shell"
}

func newCmdServer(t *testing.T) *cmdServer {
	t.Helper()
	path, pub := writeKey(t, "")
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(k.Marshal(), pub.Marshal()) {
			return nil, errors.New("unknown key")
		}
		return nil, nil
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &cmdServer{addr: ln.Addr().String(), hostKey: signer.PublicKey(), key: path, release: make(chan struct{})}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, nc)
			mu.Unlock()
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					nc.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					go s.channel(nch)
				}
			}()
		}
	}()
	return s
}

func (s *cmdServer) channel(nch ssh.NewChannel) {
	switch s.mode.Load() {
	case chanRefuse:
		nch.Reject(ssh.Prohibited, refusal)
		return
	case chanHold:
		s.held.Add(1)
		<-s.release
	}
	ch, reqs, err := nch.Accept()
	if err != nil {
		return
	}
	command, label, term := "", "", ""
	for req := range reqs {
		switch req.Type {
		case "pty-req":
			var p struct {
				Term       string
				W, H, X, Y uint32
				Modes      string
			}
			ssh.Unmarshal(req.Payload, &p)
			term = fmt.Sprintf("%s %dx%d", p.Term, p.W, p.H)
			switch s.pty.Load() {
			case chanMute:
				s.held.Add(1)
				continue
			case chanHold:
				s.held.Add(1)
				<-s.release
			}
			req.Reply(s.pty.Load() != chanRefuse, nil)
		case "window-change":
			var p struct{ W, H, X, Y uint32 }
			ssh.Unmarshal(req.Payload, &p)
			s.record(&s.sizes, fmt.Sprintf("%s %dx%d", label, p.W, p.H))
		case "shell":
			label = "shell"
			s.record(&s.ptys, label+" "+term)
			req.Reply(true, nil)
			go shell(ch)
		case "exec":
			var p struct{ Command string }
			ssh.Unmarshal(req.Payload, &p)
			command, label = p.Command, p.Command
			s.record(&s.execs, command)
			if term != "" {
				s.record(&s.ptys, command+" "+term)
			}
			if command == "mute" {
				continue
			}
			if command == "slow" {
				<-s.release
			}
			ok := !strings.HasPrefix(command, "refused")
			req.Reply(ok, nil)
			if ok {
				go s.run(ch, command)
			}
		case "signal":
			var p struct{ Name string }
			ssh.Unmarshal(req.Payload, &p)
			s.record(&s.signals, p.Name)
		default:
			if req.WantReply {
				req.Reply(false, nil)
			}
		}
	}
	s.record(&s.closed, command)
}

func exitStatus(ch ssh.Channel, status int) {
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
	ch.Close()
}

// shell prompts and echoes until Ctrl-D or Ctrl-E.
func shell(ch ssh.Channel) {
	io.WriteString(ch, "$ ")
	buf := make([]byte, 256)
	for {
		n, err := ch.Read(buf)
		if bytes.IndexByte(buf[:n], 4) >= 0 {
			exitStatus(ch, 0)
			return
		}
		if bytes.IndexByte(buf[:n], 5) >= 0 {
			exitStatus(ch, 3)
			return
		}
		ch.Write(buf[:n])
		if err != nil {
			return
		}
	}
}

func (s *cmdServer) run(ch ssh.Channel, command string) {
	exit := func(status int) { exitStatus(ch, status) }
	verb, arg, _ := strings.Cut(command, ":")
	n, _ := strconv.Atoi(arg)
	switch {
	case verb == "cat", verb == "slow":
		io.Copy(ch, ch)
		exit(0)
	case verb == "say":
		io.WriteString(ch, arg)
		exit(0)
	case verb == "split":
		in, _ := io.ReadAll(ch)
		fmt.Fprintf(ch, "out:%s", in)
		fmt.Fprintf(ch.Stderr(), "err:%s", in)
		exit(0)
	case verb == "exit", verb == "ignore-stdin":
		exit(n)
	case verb == "both":
		var wg sync.WaitGroup
		for _, w := range []io.Writer{ch, ch.Stderr()} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.Write(pattern(n))
			}()
		}
		wg.Wait()
		exit(0)
	case verb == "signal":
		io.WriteString(ch, "partial")
		ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
			Signal     string
			CoreDumped bool
			Error      string
			Lang       string
		}{Signal: "KILL"}))
		ch.Close()
	case verb == "drop":
		io.WriteString(ch, "partial")
		ch.Close()
	case verb == "wait":
		io.WriteString(ch, "ready") // and never ends by itself
	case verb == "flood-out", verb == "flood-err":
		var w io.Writer = ch
		if verb == "flood-err" {
			w = ch.Stderr()
		}
		for chunk := pattern(4 << 10); ; {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	case strings.HasPrefix(command, "sh -c "):
		io.ReadAll(ch)
		io.WriteString(ch, "ADDED\n")
		exit(0)
	default:
		exit(127)
	}
}

func (s *cmdServer) record(list *[]string, v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*list = append(*list, v)
}

func (s *cmdServer) list(list *[]string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(*list)
}

// spec is a promptless shell session on the server, reached at addr.
func (s *cmdServer) spec(t *testing.T, addr string) session.Spec {
	t.Helper()
	set := settings(t)
	trust(t, set.KnownHosts, addr, s.hostKey)
	h := hopAt(t, addr, "u")
	h.Identity = s.key
	return session.Spec{Kind: session.KindShell, Name: "srv", Hops: []sshclient.Hop{h}, Settings: set}
}

// connected is a manager with one connected session on its own server.
func connected(t *testing.T) (*session.Manager, session.ID, *cmdServer) {
	t.Helper()
	s := newCmdServer(t)
	m := newManager(t, session.Options{})
	id := open(t, m, s.spec(t, s.addr), nil)
	waitState(t, m, id, session.StateConnected)
	return m, id, s
}

// waitStopped waits until the server was asked to terminate the command and
// saw its channel closed.
func (s *cmdServer) waitStopped(t *testing.T, command string) {
	t.Helper()
	eventually(t, "the channel of "+command+" to close", func() bool {
		return slices.Contains(s.list(&s.closed), command)
	})
	sig := s.list(&s.signals)
	if !slices.Contains(sig, "TERM") && !slices.Contains(sig, "KILL") {
		t.Errorf("signals = %q, want the command to be terminated", sig)
	}
}

// ---- calls ----

// sink is a writer for any goroutine; first is closed by the first write.
type sink struct {
	mu    sync.Mutex
	b     bytes.Buffer
	first chan struct{}
	once  sync.Once
}

func newSink() *sink { return &sink{first: make(chan struct{})} }

func (s *sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.once.Do(func() { close(s.first) })
	return s.b.Write(p)
}

func (s *sink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type result struct {
	status int
	err    error
}

// goRun calls Run in the background.
func goRun(ctx context.Context, m *session.Manager, id session.ID, command string, stdin []byte, stdout, stderr io.Writer) <-chan result {
	done := make(chan result, 1)
	go func() {
		status, err := m.Run(ctx, id, command, stdin, stdout, stderr)
		done <- result{status, err}
	}()
	return done
}

// finished waits for Run to return.
func finished(t *testing.T, done <-chan result) result {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(wait):
		t.Fatal("Run did not return")
		return result{}
	}
}

func run(t *testing.T, m *session.Manager, id session.ID, command string, stdin []byte, stdout, stderr io.Writer) result {
	t.Helper()
	return finished(t, goRun(context.Background(), m, id, command, stdin, stdout, stderr))
}

// running waits for ch while Run is expected to go on.
func running(t *testing.T, done <-chan result, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case r := <-done:
		t.Fatalf("Run returned %d, %v before %s", r.status, r.err, what)
	case <-time.After(wait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func until(t *testing.T, done <-chan result, what string, cond func() bool) {
	t.Helper()
	eventually(t, what, func() bool {
		if len(done) > 0 {
			r := <-done
			t.Fatalf("Run returned %d, %v before %s", r.status, r.err, what)
		}
		return cond()
	})
}

// ---- tests ----

// The command reaches the login shell as it is, stdin is sent and closed, the
// two output streams stay apart and any exit status is a result, not an error.
func TestRun(t *testing.T) {
	t.Parallel()
	m, id, s := connected(t)

	out, errOut := newSink(), newSink()
	if r := run(t, m, id, "split", []byte("in\x00put\n"), out, errOut); r != (result{}) {
		t.Errorf("split: %d, %v", r.status, r.err)
	}
	if out.String() != "out:in\x00put\n" || errOut.String() != "err:in\x00put\n" {
		t.Errorf("stdout %q, stderr %q", out.String(), errOut.String())
	}

	quoted := "find / -name '*.go' -print; echo \"$HOME\" | cat\nfalse"
	if r := run(t, m, id, quoted, nil, nil, nil); r.status != 127 || r.err != nil {
		t.Errorf("unknown command: %d, %v; want 127, nil", r.status, r.err)
	}
	if got := s.list(&s.execs); !slices.Equal(got, []string{"split", quoted}) {
		t.Errorf("the server ran %q", got)
	}

	for _, status := range []int{0, 1, 3, 255} {
		if r := run(t, m, id, fmt.Sprintf("exit:%d", status), nil, nil, nil); r.status != status || r.err != nil {
			t.Errorf("exit:%d: %d, %v", status, r.status, r.err)
		}
	}

	// more than a channel window in both directions
	big := pattern(5 << 20)
	echo := newSink()
	if r := run(t, m, id, "cat", big, echo, nil); r != (result{}) || echo.String() != string(big) {
		t.Errorf("cat: %d, %v, %d bytes of %d", r.status, r.err, len(echo.String()), len(big))
	}
	empty := newSink()
	if r := run(t, m, id, "cat", nil, empty, nil); r != (result{}) || empty.String() != "" {
		t.Errorf("cat without stdin: %d, %v, %q", r.status, r.err, empty.String())
	}
	// nil writers discard
	if r := run(t, m, id, fmt.Sprintf("both:%d", 3<<20), nil, nil, nil); r != (result{}) {
		t.Errorf("nil writers: %d, %v", r.status, r.err)
	}
	// stdin that is never read
	for _, status := range []int{0, 4} {
		r := run(t, m, id, fmt.Sprintf("ignore-stdin:%d", status), big, nil, nil)
		if r.status != status || r.err != nil {
			t.Errorf("unread stdin: %d, %v; want %d, nil", r.status, r.err, status)
		}
	}
	// one writer, safe for concurrent use, for both streams
	const n = 1 << 20
	both := newSink()
	if r := run(t, m, id, fmt.Sprintf("both:%d", n), nil, both, both); r != (result{}) || len(both.String()) != 2*n {
		t.Errorf("shared writer: %d, %v, %d bytes", r.status, r.err, len(both.String()))
	}
}

func TestRunOnTunnelOnlySession(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	m := newManager(t, session.Options{})
	spec := s.spec(t, s.addr)
	spec.Kind = session.KindTunnelOnly
	id := open(t, m, spec, nil)
	waitState(t, m, id, session.StateConnected)
	if r := run(t, m, id, "exit:2", nil, nil, nil); r.status != 2 || r.err != nil {
		t.Errorf("%d, %v", r.status, r.err)
	}
}

// A command that ends without an exit status is an error with status -1; what
// it wrote before is delivered.
func TestRunWithoutExitStatus(t *testing.T) {
	t.Parallel()
	m, id, _ := connected(t)
	for _, command := range []string{"signal", "drop"} {
		out := newSink()
		r := run(t, m, id, command, nil, out, nil)
		if r.status != -1 || r.err == nil {
			t.Errorf("%s: %d, %v; want -1 and an error", command, r.status, r.err)
		}
		if out.String() != "partial" {
			t.Errorf("%s: stdout %q", command, out.String())
		}
	}
}

func TestRunNeedsAConnectedSession(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	m := newManager(t, session.Options{})
	check := func(what string, id session.ID, want error) {
		t.Helper()
		if r := run(t, m, id, "exit:0", nil, nil, nil); !errors.Is(r.err, want) {
			t.Errorf("%s: %v, want %v", what, r.err, want)
		}
	}
	check("unknown", 99, session.ErrNotFound)

	_, spec := passwordServer(t)
	connecting := open(t, m, spec, nil)
	waitPrompt(t, m, connecting)
	check("connecting", connecting, session.ErrNotConnected)

	id := open(t, m, s.spec(t, s.addr), nil)
	waitState(t, m, id, session.StateConnected)
	if err := m.Close(id); err != nil {
		t.Fatal(err)
	}
	check("closed", id, session.ErrNotConnected)

	t.Run("local", func(t *testing.T) {
		local := open(t, m, localSpec(t, "cat"), nil)
		waitState(t, m, local, session.StateConnected)
		check("local", local, session.ErrUnsupported)
		if err := m.Close(local); err != nil {
			t.Fatal(err)
		}
		check("closed local", local, session.ErrUnsupported)
	})

	m.Shutdown()
	check("after Shutdown", id, session.ErrNotFound)
	if got := s.list(&s.execs); len(got) != 0 {
		t.Errorf("commands were run: %q", got)
	}
}

func TestRunWithEndedContext(t *testing.T) {
	t.Parallel()
	m, id, s := connected(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer stop()
	for _, ctx := range []context.Context{canceled, expired} {
		if r := finished(t, goRun(ctx, m, id, "wait", nil, nil, nil)); !errors.Is(r.err, ctx.Err()) {
			t.Errorf("%v, want %v", r.err, ctx.Err())
		}
	}
	run(t, m, id, "exit:0", nil, nil, nil) // the server has seen all that was sent before
	if got := s.list(&s.execs); !slices.Equal(got, []string{"exit:0"}) {
		t.Errorf("the server ran %q", got)
	}
}

// ctx ends a running command, also while its stdin is stuck or while the
// server has not answered the exec request.
func TestRunCanceled(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		command string
		stdin   []byte
	}{
		"running":         {command: "wait"},
		"stdin not taken": {command: "wait", stdin: make([]byte, 5<<20)},
		"exec unanswered": {command: "mute"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, id, s := connected(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			out := newSink()
			done := goRun(ctx, m, id, c.command, c.stdin, out, nil)
			if c.command == "mute" {
				until(t, done, "the exec request", func() bool { return len(s.list(&s.execs)) == 1 })
			} else {
				running(t, done, out.first, "the command to start")
			}
			cancel()
			if r := finished(t, done); !errors.Is(r.err, context.Canceled) {
				t.Errorf("%v, want context.Canceled", r.err)
			}
			if c.command == "mute" { // no command to terminate, only a channel
				eventually(t, "the channel to close", func() bool { return len(s.list(&s.closed)) == 1 })
			} else {
				s.waitStopped(t, c.command)
			}
			if r := run(t, m, id, "exit:5", nil, nil, nil); r.status != 5 || r.err != nil {
				t.Errorf("Run afterwards: %d, %v", r.status, r.err)
			}
		})
	}
}

// ctx ends the wait for a channel; one that opens later is closed unused.
func TestRunCanceledWhileOpening(t *testing.T) {
	t.Parallel()
	m, id, s := connected(t)
	s.mode.Store(chanHold)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := goRun(ctx, m, id, "wait", nil, nil, nil)
	until(t, done, "the channel open", func() bool { return s.held.Load() == 1 })
	cancel()
	if r := finished(t, done); !errors.Is(r.err, context.Canceled) {
		t.Errorf("%v, want context.Canceled", r.err)
	}
	close(s.release)
	eventually(t, "the late channel to close", func() bool { return slices.Contains(s.list(&s.closed), "") })
	if got := s.list(&s.execs); len(got) != 0 {
		t.Errorf("the server ran %q", got)
	}
	if in := info(t, m, id); in.State != session.StateConnected {
		t.Errorf("state %v %q", in.State, in.Reason)
	}
}

// heldWriter blocks in Write until release is closed.
type heldWriter struct {
	entered, release chan struct{}
	once             sync.Once
	inside, calls    atomic.Int32
}

func (w *heldWriter) Write(p []byte) (int, error) {
	w.calls.Add(1)
	w.inside.Add(1)
	defer w.inside.Add(-1)
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return len(p), nil
}

// Once Run has returned, the writers are the caller's again.
func TestRunStopsWritingWhenItReturns(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"flood-out", "flood-err"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			m, id, s := connected(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := &heldWriter{entered: make(chan struct{}), release: make(chan struct{})}
			var release sync.Once
			free := func() { release.Do(func() { close(w.release) }) }
			defer free()

			var inside, calls int32
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, err = m.Run(ctx, id, command, nil, w, w)
				inside, calls = w.inside.Load(), w.calls.Load()
			}()
			await(t, w.entered, "output")
			cancel()
			s.waitStopped(t, command)
			free()
			await(t, done, "Run")
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%v, want context.Canceled", err)
			}
			if inside != 0 {
				t.Errorf("Run returned while %d Write calls were going on", inside)
			}
			run(t, m, id, "exit:0", nil, nil, nil) // lets a leftover copier run
			if got := w.calls.Load(); got != calls {
				t.Errorf("%d writes after Run returned", got-calls)
			}
		})
	}
}

type failWriter struct{ err error }

func (w failWriter) Write([]byte) (int, error) { return 0, w.err }

// shortWriter breaks the rule of io.Writer: fewer bytes and no error.
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestRunShortWrite(t *testing.T) {
	t.Parallel()
	m, id, s := connected(t)
	if r := run(t, m, id, "flood-out", nil, shortWriter{}, nil); r.status != -1 || !errors.Is(r.err, io.ErrShortWrite) {
		t.Errorf("Run = %d, %v", r.status, r.err)
	}
	s.waitStopped(t, "flood-out")
}

// A failing writer ends Run with its error and stops the command.
func TestRunWriteError(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken writer")
	for _, command := range []string{"flood-out", "flood-err", "wait"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			m, id, s := connected(t)
			var stdout, stderr io.Writer = failWriter{broken}, nil
			if command == "flood-err" {
				stdout, stderr = nil, stdout
			}
			if r := run(t, m, id, command, nil, stdout, stderr); !errors.Is(r.err, broken) {
				t.Errorf("%v, want the writer's error", r.err)
			}
			s.waitStopped(t, command)
		})
	}
}

// A refused channel or exec is an error; the session goes on.
func TestRunRefused(t *testing.T) {
	t.Parallel()
	m, id, s := connected(t)

	s.mode.Store(chanRefuse)
	if r := run(t, m, id, "exit:0", nil, nil, nil); r.err == nil || !strings.Contains(r.err.Error(), refusal) {
		t.Errorf("refused channel: %v, want the server's reason", r.err)
	}
	s.mode.Store(chanAccept)

	// stdin may hold a secret: it does not belong in an error
	r := run(t, m, id, "refused", []byte(password), nil, nil)
	if r.err == nil || strings.Contains(r.err.Error(), password) {
		t.Errorf("refused exec: %v", r.err)
	}
	eventually(t, "the channel of the refused exec to close", func() bool { return slices.Contains(s.list(&s.closed), "refused") })
	if r := run(t, m, id, "exit:0", nil, nil, nil); r != (result{}) {
		t.Errorf("Run afterwards: %d, %v", r.status, r.err)
	}
}

// Losing the connection ends Run, whether the command runs or the channel is
// still being opened.
func TestRunConnectionClosed(t *testing.T) {
	t.Parallel()
	ends := map[string]func(*session.Manager, session.ID, *proxy) error{
		"Close":    func(m *session.Manager, id session.ID, _ *proxy) error { return m.Close(id) },
		"Remove":   func(m *session.Manager, id session.ID, _ *proxy) error { return m.Remove(id) },
		"Shutdown": func(m *session.Manager, _ session.ID, _ *proxy) error { m.Shutdown(); return nil },
		"network":  func(_ *session.Manager, _ session.ID, p *proxy) error { p.sever(); return nil },
	}
	for name, end := range ends {
		for _, opening := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s opening=%v", name, opening), func(t *testing.T) {
				t.Parallel()
				s := newCmdServer(t)
				t.Cleanup(func() { close(s.release) })
				p := newProxy(t, s.addr)
				m := newManager(t, session.Options{})
				id := open(t, m, s.spec(t, p.addr), nil)
				waitState(t, m, id, session.StateConnected)
				out := newSink()
				var done <-chan result
				if opening {
					s.mode.Store(chanHold)
					done = goRun(context.Background(), m, id, "wait", nil, out, nil)
					until(t, done, "the channel open", func() bool { return s.held.Load() == 1 })
				} else {
					done = goRun(context.Background(), m, id, "wait", nil, out, nil)
					running(t, done, out.first, "the command to start")
				}
				if err := within(t, closeBound, name, func() error { return end(m, id, p) }); err != nil {
					t.Fatal(err)
				}
				r := finished(t, done)
				if r.err == nil {
					t.Errorf("status %d without an error", r.status)
				}
				if !opening && r.status != -1 {
					t.Errorf("status %d, want -1", r.status)
				}
			})
		}
	}
}

// On a network that has gone silent no answer ever comes: ctx and Close still
// end Run.
func TestRunOnSilentNetwork(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"cancel", "Close"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			s := newCmdServer(t)
			m := newManager(t, session.Options{})
			p := newSilentProxy(t, s.addr)
			id := open(t, m, s.spec(t, p.addr), nil)
			waitState(t, m, id, session.StateConnected)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			out := newSink()
			done := goRun(ctx, m, id, "wait", nil, out, nil)
			running(t, done, out.first, "the command to start")
			p.silence()
			if how == "cancel" {
				cancel()
			} else if err := within(t, closeBound, how, func() error { return m.Close(id) }); err != nil {
				t.Fatal(err)
			}
			r := finished(t, done)
			if r.err == nil || how == "cancel" && !errors.Is(r.err, context.Canceled) {
				t.Errorf("%d, %v", r.status, r.err)
			}
		})
	}
}

// Meant for the race detector: several commands, input, resizes and a key
// installation on one session, whose output and state do not change.
func TestRunAlongsideTheSession(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	id := open(t, m, s.spec(t, s.addr), rec)
	rec.waitOutput(t, 0, "$ ")
	_, pub := writeKey(t, "")
	pk := sshclient.PublicKey{Key: pub, Line: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))}

	// a command that stays running meanwhile
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := newSink()
	long := goRun(ctx, m, id, "wait", nil, out, nil)
	running(t, long, out.first, "the command to start")

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 5 {
				in := fmt.Appendf(nil, "run %d/%d", i, j)
				echo := newSink()
				status, err := m.Run(context.Background(), id, "cat", in, echo, nil)
				if status != 0 || err != nil || echo.String() != string(in) {
					t.Errorf("Run: %d, %v, %q", status, err, echo.String())
				}
				_, keyErr := m.InstallKey(id, pk)
				if err := errors.Join(keyErr, m.Write(id, []byte("k")), m.Resize(id, 80+j, 24)); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	all := make(chan struct{})
	go func() { wg.Wait(); close(all) }()
	await(t, all, "concurrent calls")
	cancel()
	finished(t, long)

	if err := m.Write(id, []byte("end")); err != nil {
		t.Fatal(err)
	}
	want := "$ " + strings.Repeat("k", 20) + "end"
	rec.waitOutput(t, 0, "end")
	if got := string(rec.output(0)); got != want {
		t.Errorf("output of the session = %q, want %q", got, want)
	}
	if in := info(t, m, id); in.State != session.StateConnected || in.Offset != uint64(len(want)) {
		t.Errorf("Info = %+v", in)
	}
}
