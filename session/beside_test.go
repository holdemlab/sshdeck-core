package session_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
)

// ---- helpers ----

func beside(t *testing.T, m *session.Manager, parent session.ID, command string, o session.Observer) session.ID {
	t.Helper()
	id, err := m.OpenBeside(parent, session.Beside{Name: "side", Command: command, Cols: 80, Rows: 24}, o)
	if err != nil {
		t.Fatalf("OpenBeside(%q): %v", command, err)
	}
	return id
}

// besideUp is beside, connected.
func besideUp(t *testing.T, m *session.Manager, parent session.ID, command string, o session.Observer) session.ID {
	t.Helper()
	id := beside(t, m, parent, command, o)
	waitState(t, m, id, session.StateConnected)
	return id
}

// echoes writes text to the session and waits for it to come back.
func echoes(t *testing.T, m *session.Manager, id session.ID, r *recorder, text string) {
	t.Helper()
	from := r.len()
	if err := m.Write(id, []byte(text)); err != nil {
		t.Fatalf("Write(%d): %v", id, err)
	}
	r.waitOutput(t, from, text)
}

func count(list []string, v string) (n int) {
	for _, s := range list {
		if s == v {
			n++
		}
	}
	return n
}

// unsupported checks what a session beside another one cannot do.
func unsupported(t *testing.T, m *session.Manager, id session.ID, update session.Spec) {
	t.Helper()
	sp := parseForward("D 1080")
	_, fwErr := m.Forwards(id)
	_, addErr := m.AddForward(id, "D 1080")
	_, keyErr := m.InstallKey(id, sshclient.PublicKey{})
	_, runErr := m.Run(context.Background(), id, "exit:0", nil, nil, nil)
	_, besideErr := m.OpenBeside(id, session.Beside{Command: "cat"}, nil)
	for name, err := range map[string]error{
		"Reconnect":             m.Reconnect(id, nil),
		"Reconnect with a spec": m.Reconnect(id, &update),
		"Forwards":              fwErr,
		"AddForward":            addErr,
		"ToggleForward":         m.ToggleForward(id, sp),
		"RemoveForward":         m.RemoveForward(id, sp),
		"InstallKey":            keyErr,
		"Run":                   runErr,
		"OpenBeside":            besideErr,
	} {
		if !errors.Is(err, session.ErrUnsupported) {
			t.Errorf("%s(%d) = %v, want ErrUnsupported", name, id, err)
		}
	}
}

// ---- SSH parent ----

// A command beside a shell has a channel, a terminal, input, output and a size
// of its own, and the parent notices nothing of it.
func TestBeside(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	var mu sync.Mutex
	var live int
	m := newManager(t, session.Options{OnLive: func(n int) { mu.Lock(); live = n; mu.Unlock() }})
	lives := func() int { mu.Lock(); defer mu.Unlock(); return live }

	spec := s.spec(t, s.addr)
	spec.Settings.Term = "xterm-test"
	spec.Forwards = []string{fmt.Sprintf("D 127.0.0.1:%d", busyPort(t))}
	parentRec := newRecorder(t)
	parent := open(t, m, spec, parentRec)
	parentRec.waitOutput(t, 0, "$ ")
	parentRec.find(t, 0, "the forward to fail", func(e session.Event) bool {
		return e.Kind == session.EventForward && e.Failed
	})
	if err := m.Resize(parent, 120, 40); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the parent's size", func() bool { return slices.Contains(s.list(&s.sizes), "shell 120x40") })
	quiet := parentRec.len()

	rec := newRecorder(t)
	id, err := m.OpenBeside(parent, session.Beside{Name: "notes.txt", Command: "cat", Cols: 90, Rows: 20}, rec)
	if err != nil || id != parent+1 {
		t.Fatalf("OpenBeside = %d, %v; want %d", id, err, parent+1)
	}
	rec.state(t, 0, session.StateConnected)
	if first := rec.all()[0]; first.Kind != session.EventState || first.Info.State != session.StateConnecting ||
		first.Info.Kind != session.KindCommand || first.Session != id {
		t.Errorf("first event = %+v", first)
	}
	in := info(t, m, id)
	want := session.Info{ID: id, Kind: session.KindCommand, Name: "notes.txt", State: session.StateConnected,
		Route: info(t, m, parent).Route, Cols: 90, Rows: 20, Parent: parent}
	if in != want {
		t.Errorf("Info = %+v, want %+v", in, want)
	}
	if f := reflect.TypeFor[session.Info](); f.Field(f.NumField()-1).Name != "Parent" {
		t.Error("Parent is not the last field of Info")
	}
	if list := m.List(); len(list) != 2 || list[0].ID != parent || list[0].Parent != 0 ||
		list[1].ID != id || list[1].Parent != parent {
		t.Errorf("List = %+v", list)
	}
	if n := lives(); n != 2 {
		t.Errorf("live = %d, want 2", n)
	}
	if got := s.list(&s.ptys); !slices.Contains(got, "cat xterm-test 90x20") {
		t.Errorf("terminals = %q", got)
	}

	echoes(t, m, id, rec, "typed beside")
	if err := m.Resize(id, 100, 30); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new size", func() bool { return slices.Contains(s.list(&s.sizes), "cat 100x30") })
	// a size may be sent twice, but never to the other channel
	if got := slices.Compact(s.list(&s.sizes)); !slices.Equal(got, []string{"shell 120x40", "cat 100x30"}) {
		t.Errorf("window changes = %q", got)
	}
	if p := info(t, m, parent); p.Cols != 120 || p.Rows != 40 || p.State != session.StateConnected {
		t.Errorf("parent = %+v", p)
	}
	if got := parentRec.all()[quiet:]; len(got) != 0 {
		t.Errorf("events of the parent:\n%s", dump(got))
	}
	if got := string(parentRec.output(0)); got != "$ " {
		t.Errorf("output of the parent = %q", got)
	}
	for _, e := range rec.all() {
		if e.Kind != session.EventState && e.Kind != session.EventOutput {
			t.Errorf("event of kind %d beside: %q", e.Kind, e.Text)
		}
	}

	if err := m.Close(id); err != nil {
		t.Fatal(err)
	}
	if in := waitState(t, m, id, session.StateClosed); in.Reason != "" {
		t.Errorf("reason after Close = %q", in.Reason)
	}
	eventually(t, "the channel to close", func() bool { return slices.Contains(s.list(&s.closed), "cat") })
	if err := m.Write(id, []byte("x")); !errors.Is(err, session.ErrNotConnected) {
		t.Errorf("Write after Close = %v", err)
	}
	if n := lives(); n != 1 {
		t.Errorf("live = %d, want 1", n)
	}
	if err := m.Remove(id); err != nil {
		t.Fatal(err)
	}
	echoes(t, m, parent, parentRec, "still here")
}

// The command reaches the server as it is. It closes the session with the
// reasons of a shell session, after all its output.
func TestBesideCommandEnds(t *testing.T) {
	t.Parallel()
	quoted := "vi '+3' '/tmp/a b;$(x).txt'\necho \"$HOME\" | cat"
	m, parent, s := connected(t)
	for _, c := range []struct{ command, output, reason string }{
		{"exit:0", "", ""},
		{"say:bye", "bye", ""},
		{"exit:3", "", "remote exited with status 3"},
		{quoted, "", "remote exited with status 127"},
		{"signal", "partial", "remote exited with status 137"},
		{"drop", "partial", "connection lost"},
	} {
		rec := newRecorder(t)
		beside(t, m, parent, c.command, rec)
		e, i := rec.state(t, 0, session.StateClosed)
		if e.Info.Reason != c.reason {
			t.Errorf("%q: reason %q, want %q", c.command, e.Info.Reason, c.reason)
		}
		var out []byte
		for _, ev := range rec.all()[:i] {
			out = append(out, ev.Data...)
		}
		if string(out) != c.output {
			t.Errorf("%q: output before the end %q, want %q", c.command, out, c.output)
		}
	}
	if got := s.list(&s.execs); !slices.Contains(got, quoted) {
		t.Errorf("the server ran %q", got)
	}
	if in := info(t, m, parent); in.State != session.StateConnected {
		t.Errorf("parent = %+v", in)
	}
}

// A server that refuses the channel, the terminal or the command closes the
// new session with a reason; the parent goes on.
func TestBesideRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		refuse  func(*cmdServer, bool)
		command string
		reason  string
		absent  string // part of the command that must not be in the reason
		execs   int
	}{
		"channel": {refuse: func(s *cmdServer, on bool) {
			if on {
				s.mode.Store(chanRefuse)
			} else {
				s.mode.Store(chanAccept)
			}
		}, command: "cat", reason: refusal},
		"terminal": {refuse: func(s *cmdServer, on bool) {
			if on {
				s.pty.Store(chanRefuse)
			} else {
				s.pty.Store(chanAccept)
			}
		}, command: "cat"},
		"command": {refuse: func(*cmdServer, bool) {}, command: "refused 'Zq7-private-path'",
			absent: "Zq7-private-path", execs: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, parent, s := connected(t)
			c.refuse(s, true)
			rec := newRecorder(t)
			id := beside(t, m, parent, c.command, rec)
			e, _ := rec.state(t, 0, session.StateClosed)
			if e.Info.Reason == "" || !strings.Contains(e.Info.Reason, c.reason) {
				t.Errorf("reason = %q, want it to contain %q", e.Info.Reason, c.reason)
			}
			if c.absent != "" && strings.Contains(e.Info.Reason, c.absent) {
				t.Errorf("reason holds the command: %q", e.Info.Reason)
			}
			if got := s.list(&s.execs); len(got) != c.execs {
				t.Errorf("the server ran %q", got)
			}
			if err := m.Write(id, []byte("x")); !errors.Is(err, session.ErrNotConnected) {
				t.Errorf("Write = %v", err)
			}
			c.refuse(s, false)
			if in := info(t, m, parent); in.State != session.StateConnected {
				t.Errorf("parent = %+v", in)
			}
			besideUp(t, m, parent, "cat", nil)
		})
	}
}

// OpenBeside does not wait for the server. Meanwhile the session takes a size,
// and it can be closed, with or through the parent.
func TestBesideWhileOpening(t *testing.T) {
	t.Parallel()
	held := func(t *testing.T) (*session.Manager, session.ID, session.ID, *cmdServer, func()) {
		m, parent, s := connected(t)
		var once sync.Once
		release := func() { once.Do(func() { close(s.release) }) }
		t.Cleanup(release)
		s.mode.Store(chanHold)
		id := beside(t, m, parent, "cat", nil)
		eventually(t, "the channel open", func() bool { return s.held.Load() == 1 })
		return m, parent, id, s, release
	}
	t.Run("resize", func(t *testing.T) {
		t.Parallel()
		m, _, id, s, release := held(t)
		if err := m.Write(id, []byte("x")); !errors.Is(err, session.ErrNotConnected) {
			t.Errorf("Write = %v", err)
		}
		if err := m.Resize(id, 100, 30); err != nil {
			t.Fatal(err)
		}
		if in := info(t, m, id); in.State != session.StateConnecting || in.Cols != 100 || in.Rows != 30 {
			t.Errorf("Info = %+v", in)
		}
		release()
		waitState(t, m, id, session.StateConnected)
		eventually(t, "the size on the server", func() bool {
			return slices.Contains(s.list(&s.sizes), "cat 100x30") ||
				slices.ContainsFunc(s.list(&s.ptys), func(p string) bool { return strings.HasSuffix(p, " 100x30") && strings.HasPrefix(p, "cat ") })
		})
	})
	for name, target := range map[string]bool{"Close": false, "Close of the parent": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, parent, id, s, release := held(t)
			closing := id
			if target {
				closing = parent
			}
			if err := within(t, closeBound, name, func() error { return m.Close(closing) }); err != nil {
				t.Fatal(err)
			}
			if in := waitState(t, m, id, session.StateClosed); in.Reason != "" {
				t.Errorf("reason = %q", in.Reason)
			}
			release()
			if !target { // the parent's connection goes on: the late channel is closed
				eventually(t, "the late channel to close", func() bool { return slices.Contains(s.list(&s.closed), "") })
			}
			if got := s.list(&s.execs); len(got) != 0 {
				t.Errorf("the server ran %q", got)
			}
		})
	}
}

// A size set while the server has not yet answered for the terminal or the
// command reaches the command.
func TestBesideResizeWhileStarting(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		command string
		pty     int32
		asked   func(*cmdServer) bool
	}{
		"terminal": {command: "cat", pty: chanHold, asked: func(s *cmdServer) bool { return s.held.Load() == 1 }},
		"command":  {command: "slow", asked: func(s *cmdServer) bool { return slices.Contains(s.list(&s.execs), "slow") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, parent, s := connected(t)
			var once sync.Once
			release := func() { once.Do(func() { close(s.release) }) }
			t.Cleanup(release)
			s.pty.Store(c.pty)
			id := beside(t, m, parent, c.command, nil)
			eventually(t, "the request", func() bool { return c.asked(s) })
			if err := m.Resize(id, 100, 30); err != nil {
				t.Fatal(err)
			}
			release()
			waitState(t, m, id, session.StateConnected)
			eventually(t, "the new size", func() bool {
				return slices.Contains(s.list(&s.sizes), c.command+" 100x30")
			})
		})
	}
}

// lostParent is a manager whose sessions reach a server through a proxy that
// can cut the connection, again and again.
func lostParent(t *testing.T) (*cmdServer, *proxy, *session.Manager, func() session.ID) {
	t.Helper()
	s := newCmdServer(t)
	t.Cleanup(func() { close(s.release) })
	p := newProxy(t, s.addr)
	m := newManager(t, session.Options{})
	spec := s.spec(t, p.addr)
	return s, p, m, func() session.ID {
		t.Helper()
		id := open(t, m, spec, nil)
		waitState(t, m, id, session.StateConnected)
		return id
	}
}

// A connection lost at any step of the opening is "connection lost". The child
// and the parent notice it at once, in either order: hence the rounds.
func TestBesideLostWhileOpening(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		command   string
		mode, pty int32
		rounds    int
		asked     func(s *cmdServer, round int) bool
	}{
		"channel": {command: "cat", mode: chanHold, rounds: 40,
			asked: func(s *cmdServer, round int) bool { return int(s.held.Load()) == round }},
		"terminal": {command: "cat", pty: chanMute, rounds: 40,
			asked: func(s *cmdServer, round int) bool { return int(s.held.Load()) == round }},
		"command": {command: "mute", rounds: 10,
			asked: func(s *cmdServer, round int) bool { return len(s.list(&s.execs)) == round }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, p, m, connect := lostParent(t)
			wrong := map[string]int{}
			for round := 1; round <= c.rounds; round++ {
				parent := connect()
				s.mode.Store(c.mode)
				s.pty.Store(c.pty)
				id := beside(t, m, parent, c.command, nil)
				eventually(t, "the "+name+" request", func() bool { return c.asked(s, round) })
				p.sever()
				if in := waitState(t, m, id, session.StateClosed); in.Reason != "connection lost" {
					wrong[in.Reason]++
				}
				s.mode.Store(chanAccept)
				s.pty.Store(chanAccept)
				if err := errors.Join(m.Remove(id), m.Remove(parent)); err != nil {
					t.Fatal(err)
				}
			}
			if len(wrong) != 0 {
				t.Errorf("other reasons than \"connection lost\" in %d rounds: %v", c.rounds, wrong)
			}
		})
	}
}

// Several connected commands lose their connection together. None may take it
// for a clean end. A wrong order of the two ends is rare, so this finds it only
// by chance: many sessions make the chance fair.
func TestBesideLostTogether(t *testing.T) {
	t.Parallel()
	const rounds, sessions = 150, 8
	_, p, m, connect := lostParent(t)
	wrong := map[string]int{}
	for range rounds {
		parent := connect()
		var ids [sessions]session.ID
		for i := range ids {
			ids[i] = besideUp(t, m, parent, "cat", nil)
		}
		p.sever()
		for _, id := range ids {
			if in := waitState(t, m, id, session.StateClosed); in.Reason != "connection lost" {
				wrong[in.Reason]++
			}
			if err := m.Remove(id); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Remove(parent); err != nil {
			t.Fatal(err)
		}
	}
	if len(wrong) != 0 {
		t.Errorf("other reasons than \"connection lost\" in %d sessions: %v", rounds*sessions, wrong)
	}
}

// A command opened in the moment in which the connection breaks meets the error
// of the socket, before the client library has noticed the loss.
func TestBesideOpenedWhileLosing(t *testing.T) {
	t.Parallel()
	const rounds = 30
	_, p, m, connect := lostParent(t)
	wrong := map[string]int{}
	total := 0
	for range rounds {
		parent := connect()
		cut := make(chan struct{})
		go func() { defer close(cut); p.sever() }()
		var ids []session.ID
		for {
			id, err := m.OpenBeside(parent, session.Beside{Command: "cat"}, nil)
			if errors.Is(err, session.ErrNotConnected) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		<-cut
		total += len(ids)
		for _, id := range ids {
			if in := waitState(t, m, id, session.StateClosed); in.Reason != "connection lost" {
				wrong[in.Reason]++
			}
			if err := m.Remove(id); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Remove(parent); err != nil {
			t.Fatal(err)
		}
	}
	if len(wrong) != 0 {
		t.Errorf("other reasons than \"connection lost\" in %d sessions: %v", total, wrong)
	}
}

// The sessions beside a connection end with it, stay listed and keep their
// output. Only a lost connection is a reason.
func TestBesideEndsWithTheParent(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		end    func(*session.Manager, session.ID, *proxy) error
		reason string
		gone   error // OpenBeside on the parent afterwards
	}{
		"Close": {end: func(m *session.Manager, id session.ID, _ *proxy) error { return m.Close(id) },
			gone: session.ErrNotConnected},
		"Remove": {end: func(m *session.Manager, id session.ID, _ *proxy) error { return m.Remove(id) },
			gone: session.ErrNotFound},
		"Shutdown": {end: func(m *session.Manager, _ session.ID, _ *proxy) error { m.Shutdown(); return nil },
			gone: session.ErrShutdown},
		"shell ends": {end: func(m *session.Manager, id session.ID, _ *proxy) error { return m.Write(id, []byte{4}) },
			gone: session.ErrNotConnected},
		"shell fails": {end: func(m *session.Manager, id session.ID, _ *proxy) error { return m.Write(id, []byte{5}) },
			gone: session.ErrNotConnected},
		"connection lost": {end: func(_ *session.Manager, _ session.ID, p *proxy) error { p.sever(); return nil },
			reason: "connection lost", gone: session.ErrNotConnected},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newCmdServer(t)
			p := newProxy(t, s.addr)
			m := newManager(t, session.Options{})
			parent := open(t, m, s.spec(t, p.addr), nil)
			waitState(t, m, parent, session.StateConnected)
			var ids [2]session.ID
			for i := range ids {
				rec := newRecorder(t)
				ids[i] = besideUp(t, m, parent, "cat", rec)
				echoes(t, m, ids[i], rec, "kept")
			}
			if err := within(t, closeBound, name, func() error { return c.end(m, parent, p) }); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the channels to close", func() bool { return count(s.list(&s.closed), "cat") == 2 })
			if name != "Shutdown" {
				for _, id := range ids {
					in := waitState(t, m, id, session.StateClosed)
					if in.Reason != c.reason || in.Parent != parent {
						t.Errorf("reason %q, parent %d; want %q, %d", in.Reason, in.Parent, c.reason, parent)
					}
					rec := newRecorder(t)
					attach(t, m, id, rec)
					rec.waitOutput(t, 0, "kept")
				}
				if name != "Remove" {
					waitState(t, m, parent, session.StateClosed)
				}
			} else if list := m.List(); len(list) != 0 {
				t.Errorf("List = %+v", list)
			}
			if _, err := m.OpenBeside(parent, session.Beside{Command: "cat"}, nil); !errors.Is(err, c.gone) {
				t.Errorf("OpenBeside afterwards = %v, want %v", err, c.gone)
			}
		})
	}
}

// On a network that has gone silent, Close of either session still returns.
func TestBesideOnSilentNetwork(t *testing.T) {
	t.Parallel()
	for name, closeParent := range map[string]bool{"Close": false, "Close of the parent": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newCmdServer(t)
			m := newManager(t, session.Options{})
			p := newSilentProxy(t, s.addr)
			parent := open(t, m, s.spec(t, p.addr), nil)
			waitState(t, m, parent, session.StateConnected)
			id := besideUp(t, m, parent, "cat", nil)
			p.silence()
			closing := id
			if closeParent {
				closing = parent
			}
			if err := within(t, closeBound, name, func() error { return m.Close(closing) }); err != nil {
				t.Fatal(err)
			}
			if in := waitState(t, m, id, session.StateClosed); in.Reason != "" {
				t.Errorf("reason = %q", in.Reason)
			}
		})
	}
}

// A new connection of the parent does not bring the old sessions back, and new
// ones use it, with the parent's terminal type of now.
func TestBesideAfterReconnect(t *testing.T) {
	t.Parallel()
	m, parent, s := connected(t)
	old := besideUp(t, m, parent, "cat", nil)
	if err := m.Close(parent); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, old, session.StateClosed)
	update := s.spec(t, s.addr)
	update.Settings.Term = "vt-new"
	if err := m.Reconnect(parent, &update); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, parent, session.StateConnected)
	if in := info(t, m, old); in.State != session.StateClosed {
		t.Errorf("old session = %+v", in)
	}
	rec := newRecorder(t)
	id := besideUp(t, m, parent, "cat", rec)
	echoes(t, m, id, rec, "again")
	if got := s.list(&s.ptys); !slices.Contains(got, "cat vt-new 80x24") || !slices.Contains(got, "cat xterm-256color 80x24") {
		t.Errorf("terminals = %q", got)
	}
}

// Reconnect, forwards, Run and another session beside it are not for these
// sessions, live or closed.
func TestBesideUnsupported(t *testing.T) {
	t.Parallel()
	m, parent, s := connected(t)
	id := besideUp(t, m, parent, "cat", nil)
	unsupported(t, m, id, s.spec(t, s.addr))
	if err := m.Close(id); err != nil {
		t.Fatal(err)
	}
	unsupported(t, m, id, s.spec(t, s.addr))
	if got := s.list(&s.execs); !slices.Equal(got, []string{"cat"}) {
		t.Errorf("the server ran %q", got)
	}
}

func TestBesideErrors(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	m := newManager(t, session.Options{})
	refused := func(what string, parent session.ID, command string, cols, rows int, want error) {
		t.Helper()
		before := len(m.List())
		id, err := m.OpenBeside(parent, session.Beside{Name: "n", Command: command, Cols: cols, Rows: rows}, nil)
		if !errors.Is(err, want) || id != 0 {
			t.Errorf("%s: %d, %v; want 0, %v", what, id, err, want)
		}
		if n := len(m.List()); n != before {
			t.Errorf("%s: %d sessions, want %d", what, n, before)
		}
	}
	refused("unknown parent", 99, "cat", 80, 24, session.ErrNotFound)
	_, spec := passwordServer(t)
	connecting := open(t, m, spec, nil)
	waitPrompt(t, m, connecting)
	refused("connecting parent", connecting, "cat", 80, 24, session.ErrNotConnected)

	tunnels := s.spec(t, s.addr)
	tunnels.Kind = session.KindTunnelOnly
	tunnel := open(t, m, tunnels, nil)
	waitState(t, m, tunnel, session.StateConnected)
	refused("tunnel-only parent", tunnel, "cat", 80, 24, session.ErrUnsupported)

	parent := open(t, m, s.spec(t, s.addr), nil)
	waitState(t, m, parent, session.StateConnected)
	for what, command := range map[string]string{"empty command": "", "blank command": " \t\n"} {
		refused(what, parent, command, 80, 24, session.ErrInvalidSpec)
	}
	refused("too wide", parent, "cat", session.MaxSize+1, 24, session.ErrInvalidSpec)
	refused("too high", parent, "cat", 80, session.MaxSize+1, session.ErrInvalidSpec)
	if _, err := m.Open(session.Spec{Kind: session.KindCommand}, nil); !errors.Is(err, session.ErrInvalidSpec) {
		t.Errorf("Open of KindCommand = %v", err)
	}
	if got := s.list(&s.execs); len(got) != 0 {
		t.Errorf("commands were run: %q", got)
	}

	// limits of the size, as for Open; the refusals used up no id
	for i, c := range []struct{ cols, rows, wantCols, wantRows int }{
		{session.MaxSize, session.MaxSize, session.MaxSize, session.MaxSize},
		{1, 1, 1, 1},
		{0, -5, 80, 24},
	} {
		id, err := m.OpenBeside(parent, session.Beside{Command: "cat", Cols: c.cols, Rows: c.rows}, nil)
		if err != nil || id != parent+session.ID(i+1) {
			t.Fatalf("size %dx%d: %d, %v", c.cols, c.rows, id, err)
		}
		if in := waitState(t, m, id, session.StateConnected); in.Cols != c.wantCols || in.Rows != c.wantRows || in.Name != "" {
			t.Errorf("size %dx%d: Info = %+v", c.cols, c.rows, in)
		}
	}

	if err := m.Close(parent); err != nil {
		t.Fatal(err)
	}
	refused("closed parent", parent, "cat", 80, 24, session.ErrNotConnected)
	if err := m.Remove(parent); err != nil {
		t.Fatal(err)
	}
	refused("removed parent", parent, "cat", 80, 24, session.ErrNotFound)
	m.Shutdown()
	refused("after Shutdown", tunnel, "cat", 80, 24, session.ErrShutdown)
}

// The new session keeps the tail of its output within the manager's limit.
func TestBesideReplay(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	m := newManager(t, session.Options{ReplayBytes: 64})
	parent := open(t, m, s.spec(t, s.addr), nil)
	waitState(t, m, parent, session.StateConnected)
	text := strings.Repeat("0123456789", 30)
	id := beside(t, m, parent, "say:"+text, nil)
	if in := waitState(t, m, id, session.StateClosed); in.Offset != uint64(len(text)) {
		t.Errorf("Offset = %d, want %d", in.Offset, len(text))
	}
	rec := newRecorder(t)
	rec.maxChunk = 64
	attach(t, m, id, rec)
	rec.waitOutputEnd(t, uint64(len(text)))
	if got := string(rec.output(0)); got != text[len(text)-64:] {
		t.Errorf("replay = %q", got)
	}
}

// An observer that does not take the output holds up neither the parent nor
// Close.
func TestBesideSlowObserver(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	m := newManager(t, session.Options{ReplayBytes: 8 << 10})
	parentRec := newRecorder(t)
	parent := open(t, m, s.spec(t, s.addr), parentRec)
	parentRec.waitOutput(t, 0, "$ ")
	g := newGate(t)
	id := beside(t, m, parent, "flood-out", session.ObserverFunc(func(e session.Event) {
		if e.Kind == session.EventOutput {
			g.block()
		}
	}))
	await(t, g.entered, "output")
	echoes(t, m, parent, parentRec, "not held up")
	if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, session.StateClosed)
}

func TestBesideFromObserver(t *testing.T) {
	t.Parallel()
	s := newCmdServer(t)
	m := newManager(t, session.Options{})
	type opened struct {
		id  session.ID
		err error
	}
	done := make(chan opened, 1)
	var once sync.Once
	parent := open(t, m, s.spec(t, s.addr), session.ObserverFunc(func(e session.Event) {
		if e.Kind == session.EventOutput {
			once.Do(func() {
				id, err := m.OpenBeside(e.Session, session.Beside{Command: "cat"}, nil)
				done <- opened{id, err}
			})
		}
	}))
	var got opened
	eventually(t, "OpenBeside inside the callback", func() bool {
		select {
		case got = <-done:
			return true
		default:
			return false
		}
	})
	if got.err != nil || got.id != parent+1 {
		t.Fatalf("OpenBeside = %d, %v", got.id, got.err)
	}
	waitState(t, m, got.id, session.StateConnected)
}

// Meant for the race detector: several sessions beside one, each with its own
// streams.
func TestBesideSeveral(t *testing.T) {
	t.Parallel()
	m, parent, _ := connected(t)
	const n = 6
	var recs [n]*recorder
	for i := range recs {
		recs[i] = newRecorder(t)
	}
	var ids [n]session.ID
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			ids[i], err = m.OpenBeside(parent, session.Beside{Command: "cat"}, recs[i])
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for i, id := range ids {
		waitState(t, m, id, session.StateConnected)
		echoes(t, m, id, recs[i], fmt.Sprintf("<%d>", i))
	}
	for i, r := range recs {
		if got, want := string(r.output(0)), fmt.Sprintf("<%d>", i); got != want {
			t.Errorf("output %d = %q, want %q", i, got, want)
		}
	}
	list := m.List()
	if len(list) != n+1 || !slices.IsSortedFunc(list, func(a, b session.Info) int { return int(a.ID) - int(b.ID) }) {
		t.Errorf("List = %+v", list)
	}
}

// Meant for the race detector: whatever OpenBeside returns while the parent
// goes away is closed with it.
func TestBesideWhileTheParentGoes(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*session.Manager, session.ID){
		"Close":    func(m *session.Manager, id session.ID) { _ = m.Close(id) },
		"Remove":   func(m *session.Manager, id session.ID) { _ = m.Remove(id) },
		"Shutdown": func(m *session.Manager, _ session.ID) { m.Shutdown() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, parent, _ := connected(t)
			var wg sync.WaitGroup
			first := make(chan struct{})
			var once sync.Once
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer once.Do(func() { close(first) })
					for range 5 {
						id, err := m.OpenBeside(parent, session.Beside{Command: "cat"}, nil)
						once.Do(func() { close(first) })
						if err != nil && !errors.Is(err, session.ErrNotConnected) &&
							!errors.Is(err, session.ErrNotFound) && !errors.Is(err, session.ErrShutdown) {
							t.Errorf("OpenBeside = %v", err)
							return
						}
						if err == nil && id <= parent {
							t.Errorf("OpenBeside = %d without an error", id)
							return
						}
					}
				}()
			}
			await(t, first, "an OpenBeside")
			end(m, parent)
			wg.Wait()
			eventually(t, "every session to close", func() bool {
				return !slices.ContainsFunc(m.List(), func(i session.Info) bool { return i.State != session.StateClosed })
			})
			for _, in := range m.List() {
				if in.ID != parent && (in.Reason != "" || in.Parent != parent) {
					t.Errorf("Info = %+v", in)
				}
			}
			if name == "Shutdown" && len(m.List()) != 0 {
				t.Errorf("List = %+v", m.List())
			}
		})
	}
}

// Not parallel: it counts the goroutines of the process.
func TestBesideLeavesNoGoroutine(t *testing.T) {
	m, parent, s := connected(t)
	cycle := func() {
		for _, command := range []string{"exit:0", "cat", "refused"} {
			id := beside(t, m, parent, command, session.ObserverFunc(func(session.Event) {}))
			if command == "cat" {
				waitState(t, m, id, session.StateConnected)
			} else {
				waitState(t, m, id, session.StateClosed)
			}
			if err := m.Remove(id); err != nil {
				t.Fatal(err)
			}
		}
		s.mode.Store(chanRefuse)
		id := beside(t, m, parent, "cat", nil)
		waitState(t, m, id, session.StateClosed)
		s.mode.Store(chanAccept)
		if err := m.Remove(id); err != nil {
			t.Fatal(err)
		}
	}
	cycle() // whatever starts once
	before := runtime.NumGoroutine()
	for range 3 {
		cycle()
	}
	eventually(t, "the goroutines to end", func() bool { return runtime.NumGoroutine() <= before })

	// ended through the parent
	id := besideUp(t, m, parent, "cat", nil)
	if err := m.Close(parent); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, session.StateClosed)
	if err := errors.Join(m.Remove(id), m.Remove(parent)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the goroutines to end", func() bool { return runtime.NumGoroutine() < before })
}

// ---- local parent ----

// pidOf waits for "pid=N." in the output of the session.
func pidOf(t *testing.T, r *recorder) int {
	t.Helper()
	r.waitOutput(t, 0, ".\r\n")
	_, rest, _ := strings.Cut(string(r.output(0)), "pid=")
	var pid int
	if _, err := fmt.Sscanf(rest, "%d.", &pid); err != nil || pid <= 1 {
		t.Fatalf("no pid in %q: %v", r.output(0), err)
	}
	return pid
}

func gone(t *testing.T, pid int) {
	t.Helper()
	eventually(t, fmt.Sprintf("process %d to end", pid), func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

// Beside a local shell the command is a process of its own, run by /bin/sh
// with the parent's terminal type.
func TestBesideLocal(t *testing.T) {
	t.Parallel()
	spec := localSpec(t, "cat")
	spec.Settings.Term = "xterm-test"
	m := newManager(t, session.Options{})
	parentRec := newRecorder(t)
	parent := open(t, m, spec, parentRec)
	parentRec.state(t, 0, session.StateConnected)
	quiet := parentRec.len()

	rec := newRecorder(t)
	id, err := m.OpenBeside(parent, session.Beside{Command: `printf '%s\n' "term=$TERM"; stty size; echo ready; read x; stty size; exit 4`, Cols: 90, Rows: 20}, rec)
	if err != nil {
		t.Fatal(err)
	}
	rec.waitOutput(t, 0, "ready")
	if in := info(t, m, id); in.Kind != session.KindCommand || in.Route != info(t, m, parent).Route || in.Parent != parent || in.Cols != 90 || in.Rows != 20 {
		t.Errorf("Info = %+v", in)
	}
	unsupported(t, m, id, spec)
	if err := errors.Join(m.Resize(id, 100, 30), m.Write(id, []byte("go\r"))); err != nil {
		t.Fatal(err)
	}
	e, _ := rec.state(t, 0, session.StateClosed)
	if e.Info.Reason != "the shell exited with status 4" {
		t.Errorf("reason = %q", e.Info.Reason)
	}
	out := string(rec.output(0))
	for _, want := range []string{"term=xterm-test", "20 90", "30 100"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
	unsupported(t, m, id, spec)
	if got := parentRec.all()[quiet:]; len(got) != 0 {
		t.Errorf("events of the parent:\n%s", dump(got))
	}
	ok := beside(t, m, parent, "true", nil)
	if in := waitState(t, m, ok, session.StateClosed); in.Reason != "" {
		t.Errorf("status 0: reason %q", in.Reason)
	}

	// Close hangs up the command
	rec = newRecorder(t)
	id = beside(t, m, parent, "echo pid=$$.; exec sleep 100", rec)
	pid := pidOf(t, rec)
	if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
	gone(t, pid)
	if in := info(t, m, id); in.State != session.StateClosed || in.Reason != "" {
		t.Errorf("Info = %+v", in)
	}
	if in := info(t, m, parent); in.State != session.StateConnected {
		t.Errorf("parent = %+v", in)
	}
}

// Set in the process that TestBesideLocalEndedAtOnce starts.
const hangUpEnv = "SSHDECK_CORE_HANGUP_HELPER"

// A command beside a local shell is not started once its session was ended.
// It runs in a process of its own, which ignores the hang-up, as one started
// with nohup does: a command started late then runs to its end and leaves its
// mark. With one processor, Close comes before the new session gets to run:
// almost always, so a single command that ran may be the scheduler's doing,
// while all of them mean the defect.
func TestBesideLocalEndedAtOnce(t *testing.T) {
	if os.Getenv(hangUpEnv) == "" {
		t.Parallel()
		cmd := exec.Command(os.Args[0], "-test.run=^TestBesideLocalEndedAtOnce$", "-test.count=1", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), hangUpEnv+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
		return
	}
	signal.Ignore(syscall.SIGHUP)
	runtime.GOMAXPROCS(1)
	spec := localSpec(t, "cat")
	m := newManager(t, session.Options{})
	const rounds = 3 // each closed parent takes the 2 s until it is killed
	for _, ended := range []string{"the session", "its parent"} {
		ran := 0
		var parent session.ID
		for i := range rounds {
			if i == 0 || ended == "its parent" {
				parent = open(t, m, spec, nil)
				waitState(t, m, parent, session.StateConnected)
			}
			mark := filepath.Join(t.TempDir(), fmt.Sprint(i))
			runtime.Gosched() // a fresh time slice: no preemption before Close
			id := beside(t, m, parent, ": > '"+mark+"'", nil)
			closing := id
			if ended == "its parent" {
				closing = parent
			}
			if err := m.Close(closing); err != nil {
				t.Fatal(err)
			}
			waitState(t, m, id, session.StateClosed)
			if _, err := os.Stat(mark); err == nil {
				ran++
			}
			if err := m.Remove(id); err != nil {
				t.Fatal(err)
			}
		}
		if ran != 0 {
			t.Errorf("Close of %s at once: the command still ran %d of %d times", ended, ran, rounds)
		}
	}
}

// The command ends with a local parent too: no process is left behind.
func TestBesideEndsWithALocalParent(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*session.Manager, session.ID) error{
		"Close":       func(m *session.Manager, id session.ID) error { return m.Close(id) },
		"Remove":      func(m *session.Manager, id session.ID) error { return m.Remove(id) },
		"Shutdown":    func(m *session.Manager, _ session.ID) error { m.Shutdown(); return nil },
		"shell ends":  func(m *session.Manager, id session.ID) error { return m.Write(id, []byte("0\r")) },
		"shell fails": func(m *session.Manager, id session.ID) error { return m.Write(id, []byte("3\r")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			spec := localSpec(t, "read x; exit $x")
			m := newManager(t, session.Options{})
			parent := open(t, m, spec, nil)
			waitState(t, m, parent, session.StateConnected)
			rec := newRecorder(t)
			id := beside(t, m, parent, "echo pid=$$.; exec sleep 100", rec)
			pid := pidOf(t, rec)
			if err := within(t, closeBound, name, func() error { return end(m, parent) }); err != nil {
				t.Fatal(err)
			}
			gone(t, pid)
			if name != "Shutdown" {
				if in := waitState(t, m, id, session.StateClosed); in.Reason != "" || in.Parent != parent {
					t.Errorf("Info = %+v", in)
				}
			}
			if name == "Close" {
				if _, err := m.OpenBeside(parent, session.Beside{Command: "true"}, nil); !errors.Is(err, session.ErrNotConnected) {
					t.Errorf("OpenBeside on a closed local parent = %v", err)
				}
			}
		})
	}
}
