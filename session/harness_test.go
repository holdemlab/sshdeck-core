package session_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/sshtest"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

// wait bounds every wait for an event; -race on a loaded machine is slow.
const wait = 20 * time.Second

// closeBound is the longest Close may take.
const closeBound = 5 * time.Second

const password = "s3cret-Pa55w0rd-zq"

// ---- recorder ----

// recorder is an Observer that keeps every event of one session and checks the
// per-attachment guarantees: sequential calls and contiguous output.
type recorder struct {
	mu      sync.Mutex
	events  []session.Event
	changed chan struct{}
	inCall  int
	next    uint64 // expected offset of the next output event
	sawOut  bool
	problem string

	maxChunk int // 0: DefaultMaxChunk

	// hook runs inside the callback, after the event was recorded.
	hook func(session.Event)
}

func newRecorder(t *testing.T) *recorder {
	r := &recorder{changed: make(chan struct{})}
	t.Cleanup(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.problem != "" {
			t.Error(r.problem)
		}
	})
	return r
}

func (r *recorder) Event(e session.Event) {
	r.mu.Lock()
	r.inCall++
	if r.inCall != 1 {
		r.problem = "Observer.Event was called concurrently"
	}
	if e.Kind == session.EventOutput {
		limit := r.maxChunk
		if limit == 0 {
			limit = session.DefaultMaxChunk
		}
		if len(e.Data) < 1 || len(e.Data) > limit {
			r.problem = fmt.Sprintf("output event of %d bytes, want 1..%d", len(e.Data), limit)
		}
		if r.sawOut && e.Offset != r.next {
			r.problem = fmt.Sprintf("output gap: offset %d, want %d", e.Offset, r.next)
		}
		r.sawOut, r.next = true, e.Offset+uint64(len(e.Data))
	}
	r.events = append(r.events, e) // Data is kept: the receiver owns it
	close(r.changed)
	r.changed = make(chan struct{})
	hook := r.hook
	r.mu.Unlock()
	if hook != nil {
		hook(e)
	}
	r.mu.Lock()
	r.inCall--
	r.mu.Unlock()
}

func (r *recorder) all() []session.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]session.Event(nil), r.events...)
}

func (r *recorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// find waits for the first event at index >= from that matches.
func (r *recorder) find(t *testing.T, from int, what string, match func(session.Event) bool) (session.Event, int) {
	t.Helper()
	deadline := time.After(wait)
	for {
		r.mu.Lock()
		for i := from; i < len(r.events); i++ {
			if match(r.events[i]) {
				e := r.events[i]
				r.mu.Unlock()
				return e, i
			}
		}
		from = max(from, len(r.events))
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("timed out waiting for %s; events:\n%s", what, dump(r.all()))
		}
	}
}

func (r *recorder) state(t *testing.T, from int, s session.State) (session.Event, int) {
	t.Helper()
	return r.find(t, from, "state "+s.String(), func(e session.Event) bool {
		return e.Kind == session.EventState && e.Info.State == s
	})
}

// prompt waits for a prompt; a session that closes first is a failure.
func (r *recorder) prompt(t *testing.T, from int) (session.Prompt, int) {
	t.Helper()
	e, i := r.find(t, from, "prompt", func(e session.Event) bool {
		return e.Kind == session.EventPrompt || e.Kind == session.EventState && e.Info.State == session.StateClosed
	})
	if e.Kind != session.EventPrompt {
		t.Fatalf("closed instead of prompting: %q", e.Info.Reason)
	}
	return e.Prompt, i
}

// output concatenates the output events at index >= from.
func (r *recorder) output(from int) []byte {
	var b []byte
	for _, e := range r.all()[from:] {
		if e.Kind == session.EventOutput {
			b = append(b, e.Data...)
		}
	}
	return b
}

// waitOutput waits until the output at index >= from contains want.
func (r *recorder) waitOutput(t *testing.T, from int, want string) {
	t.Helper()
	var acc []byte
	r.find(t, from, "output containing "+strconv.Quote(want), func(e session.Event) bool {
		if e.Kind == session.EventOutput {
			acc = append(acc, e.Data...)
		}
		return bytes.Contains(acc, []byte(want))
	})
}

// waitOutputEnd waits until an output event ends at stream offset end.
func (r *recorder) waitOutputEnd(t *testing.T, end uint64) {
	t.Helper()
	r.find(t, 0, fmt.Sprintf("output up to %d", end), func(e session.Event) bool {
		return e.Kind == session.EventOutput && e.Offset+uint64(len(e.Data)) >= end
	})
}

func dump(events []session.Event) string {
	var b strings.Builder
	if len(events) > 30 {
		events = events[len(events)-30:]
	}
	for _, e := range events {
		switch e.Kind {
		case session.EventState:
			fmt.Fprintf(&b, "  state %v reason=%q offset=%d\n", e.Info.State, e.Info.Reason, e.Info.Offset)
		case session.EventOutput:
			fmt.Fprintf(&b, "  output @%d %d bytes %.60q\n", e.Offset, len(e.Data), e.Data)
		case session.EventPrompt:
			fmt.Fprintf(&b, "  prompt %d echo=%v %q\n", e.Prompt.ID, e.Prompt.Echo, e.Prompt.Text)
		default:
			fmt.Fprintf(&b, "  kind %d %q failed=%v\n", e.Kind, e.Text, e.Failed)
		}
	}
	return b.String()
}

// gate blocks an observer callback until released. Release is idempotent and
// also happens at cleanup.
type gate struct {
	once    sync.Once
	entered chan struct{}
	enter   sync.Once
	free    chan struct{}
}

func newGate(t *testing.T) *gate {
	g := &gate{entered: make(chan struct{}), free: make(chan struct{})}
	t.Cleanup(g.release)
	return g
}

func (g *gate) block() {
	g.enter.Do(func() { close(g.entered) })
	<-g.free
}

func (g *gate) release() { g.once.Do(func() { close(g.free) }) }

func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(wait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// within fails if fn does not return in time.
func within(t *testing.T, d time.Duration, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
		return nil
	}
}

// eventually polls a condition that has no event to wait for.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---- manager ----

// newManager shuts the manager down at the end of the test. Register it before
// gates so that gates are released first.
func newManager(t *testing.T, opts session.Options) *session.Manager {
	t.Helper()
	// Cleanups run last first: the first TempDir call registers the removal, so
	// it must come before Shutdown. Otherwise sessions still connecting write
	// known_hosts into a directory that is being removed.
	t.TempDir()
	m := session.NewManager(opts)
	t.Cleanup(func() {
		within(t, wait, "Shutdown", func() error { m.Shutdown(); return nil })
	})
	return m
}

func open(t *testing.T, m *session.Manager, spec session.Spec, o session.Observer) session.ID {
	t.Helper()
	id, err := m.Open(spec, o)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return id
}

func info(t *testing.T, m *session.Manager, id session.ID) session.Info {
	t.Helper()
	i, err := m.Info(id)
	if err != nil {
		t.Fatalf("Info(%d): %v", id, err)
	}
	return i
}

func waitState(t *testing.T, m *session.Manager, id session.ID, s session.State) session.Info {
	t.Helper()
	var i session.Info
	eventually(t, "state "+s.String(), func() bool {
		i = info(t, m, id)
		if i.State == session.StateClosed && s != session.StateClosed {
			t.Fatalf("session closed while waiting for %v: %q", s, i.Reason)
		}
		return i.State == s
	})
	return i
}

func waitPrompt(t *testing.T, m *session.Manager, id session.ID) session.Prompt {
	t.Helper()
	var p session.Prompt
	eventually(t, "a pending prompt", func() bool {
		if i := info(t, m, id); i.Prompt != nil {
			p = *i.Prompt
			return true
		}
		return false
	})
	return p
}

func waitOffset(t *testing.T, m *session.Manager, id session.ID, off uint64) {
	t.Helper()
	eventually(t, fmt.Sprintf("offset %d", off), func() bool { return info(t, m, id).Offset >= off })
}

func forwards(t *testing.T, m *session.Manager, id session.ID) []session.Forward {
	t.Helper()
	f, err := m.Forwards(id)
	if err != nil {
		t.Fatalf("Forwards: %v", err)
	}
	return f
}

// waitForward waits for the i-th forward to reach the tunnel state.
func waitForward(t *testing.T, m *session.Manager, id session.ID, i int, s tunnel.State) session.Forward {
	t.Helper()
	var f session.Forward
	eventually(t, fmt.Sprintf("forward %d in state %d", i, s), func() bool {
		all := forwards(t, m, id)
		if i >= len(all) {
			return false
		}
		f = all[i]
		return f.Stats.State == s
	})
	return f
}

// ---- servers and specs ----

// pattern is n bytes in which every position is recognisable.
func pattern(n int) []byte {
	b := make([]byte, 0, n+16)
	for i := 0; len(b) < n; i++ {
		b = fmt.Appendf(b, "%015d\n", i)
	}
	return b[:n]
}

// commands is the test server's shell, driven by the command of the session:
//
//	""            sshtest.EchoShell
//	"sh -c …"     a real sh with HOME=home (for key installation)
//	words, run in order:
//	  emit:N      write pattern(N), then close emitted
//	  cat         echo input bytes unchanged until EOF
//	  hold        wait for EOF of the input
//	  status:N    exit with status N
//	  drop        close the channel without an exit status
type commands struct {
	home    string
	emitted chan struct{} // closed once an emit has been fully written
	once    sync.Once
}

func newCommands() *commands { return &commands{emitted: make(chan struct{})} }

func (c *commands) shell(ch ssh.Channel, pty sshtest.Pty, command string, resize <-chan sshtest.Pty) uint32 {
	if command == "" {
		return sshtest.EchoShell(ch, pty, command, resize)
	}
	if strings.HasPrefix(command, "sh -c ") {
		return runSh(ch, c.home, command)
	}
	for _, word := range strings.Fields(command) {
		verb, arg, _ := strings.Cut(word, ":")
		n, _ := strconv.Atoi(arg)
		switch verb {
		case "emit":
			if _, err := ch.Write(pattern(n)); err != nil {
				return 1
			}
			c.once.Do(func() { close(c.emitted) })
		case "cat":
			io.Copy(ch, ch)
		case "hold":
			io.Copy(io.Discard, ch)
		case "status":
			return uint32(n)
		case "drop":
			ch.Close()
			return 0
		}
	}
	return 0
}

func runSh(ch ssh.Channel, home, command string) uint32 {
	if home == "" {
		return 127
	}
	cmd := exec.Command("sh", "-c", command)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return uint32(ee.ExitCode())
		}
		return 1
	}
	return 0
}

func writeKey(t *testing.T, passphrase string) (string, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_test")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return path, sp
}

// settings keeps everything inside a temp dir: no agent, no default keys.
func settings(t *testing.T) config.Settings {
	t.Helper()
	s := config.DefaultSettings()
	s.KnownHosts = filepath.Join(t.TempDir(), "known_hosts")
	s.UseAgent = false
	s.Identities = nil
	s.Keepalive = 0
	s.ConnectTimeout = config.Duration(10 * time.Second)
	s.RememberPasswords = false
	return s
}

func hopAt(t *testing.T, addr, user string) sshclient.Hop {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	return sshclient.Hop{Name: user + "-srv", Host: host, Port: p, User: user}
}

func trust(t *testing.T, knownHosts, addr string, key ssh.PublicKey) {
	t.Helper()
	f, err := os.OpenFile(knownHosts, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintln(f, knownhosts.Line([]string{knownhosts.Normalize(addr)}, key))
}

// keyed is a server that a session logs into without any prompt.
type keyed struct {
	srv  *sshtest.Server
	cmds *commands
	key  string
}

func keyedServer(t *testing.T) *keyed {
	t.Helper()
	path, pub := writeKey(t, "")
	c := newCommands()
	srv := sshtest.Start(t, &sshtest.Server{AuthorizedKeys: []ssh.PublicKey{pub}, Shell: c.shell})
	return &keyed{srv: srv, cmds: c, key: path}
}

// spec is a promptless shell session on the server.
func (k *keyed) spec(t *testing.T, command string) session.Spec {
	t.Helper()
	s := settings(t)
	trust(t, s.KnownHosts, k.srv.Addr, k.srv.HostKey)
	h := hopAt(t, k.srv.Addr, "u")
	h.Identity = k.key
	return session.Spec{Kind: session.KindShell, Name: "srv", Hops: []sshclient.Hop{h}, Command: command, Settings: s}
}

// passwordServer asks for a host key answer and a password.
func passwordServer(t *testing.T) (*sshtest.Server, session.Spec) {
	t.Helper()
	srv := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"alice": password}})
	return srv, session.Spec{Kind: session.KindShell, Name: "srv",
		Hops: []sshclient.Hop{hopAt(t, srv.Addr, "alice")}, Settings: settings(t)}
}

// answerPrompts answers the next prompts seen by r, in order.
func answerPrompts(t *testing.T, m *session.Manager, id session.ID, r *recorder, from int, answers ...string) int {
	t.Helper()
	for _, a := range answers {
		p, i := r.prompt(t, from)
		from = i + 1
		if err := m.Answer(id, p.ID, a); err != nil {
			t.Fatalf("Answer: %v", err)
		}
	}
	return from
}

// proxy forwards TCP to addr until severed.
type proxy struct {
	addr  string
	mu    sync.Mutex
	conns []net.Conn
}

func newProxy(t *testing.T, to string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{addr: ln.Addr().String()}
	t.Cleanup(func() { ln.Close(); p.sever() })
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
			p.mu.Lock()
			p.conns = append(p.conns, in, out)
			p.mu.Unlock()
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
	return p
}

func (p *proxy) sever() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

// echoService answers every line with "echo: <line>".
func echoService(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 256)
				for {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					c.Write(append([]byte("echo: "), buf[:n]...))
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func expectEcho(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	c.SetDeadline(time.Now().Add(wait))
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatalf("write through the tunnel: %v", err)
	}
	want := "echo: " + msg
	got := make([]byte, len(want))
	if _, err := io.ReadFull(c, got); err != nil || string(got) != want {
		t.Fatalf("through the tunnel: %q, %v; want %q", got, err, want)
	}
}

func dialEcho(t *testing.T, addr, msg string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, wait)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer c.Close()
	expectEcho(t, c, msg)
}

// busyPort is a listening port that a forward cannot bind.
func busyPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}
