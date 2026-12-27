package session_test

import (
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
)

// kinds names the events, merging consecutive outputs.
func kinds(events []session.Event) []string {
	var out []string
	for _, e := range events {
		var k string
		switch e.Kind {
		case session.EventState:
			k = "state " + e.Info.State.String()
		case session.EventOutput:
			k = "output"
			if len(out) > 0 && out[len(out)-1] == k {
				continue
			}
		case session.EventInfo:
			k = "info"
		case session.EventPrompt:
			k = "prompt"
		case session.EventForward:
			k = "forward"
		}
		out = append(out, k)
	}
	return out
}

func TestPasswordLoginEventSequence(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	srv, spec := passwordServer(t)
	rec := newRecorder(t)
	id := open(t, m, spec, rec)

	p1, i := rec.prompt(t, 0)
	if !p1.Echo || !strings.Contains(p1.Text, "authenticity of host") || !strings.Contains(p1.Text, ssh.FingerprintSHA256(srv.HostKey)) {
		t.Errorf("host key prompt = %+v", p1)
	}
	if in := info(t, m, id); in.State != session.StateConnecting || in.Prompt == nil || *in.Prompt != p1 {
		t.Errorf("Info while prompting = %+v", in)
	}
	if err := m.Answer(id, p1.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	p2, _ := rec.prompt(t, i+1)
	if p2.Echo || !strings.Contains(p2.Text, "alice@127.0.0.1's password") || p2.ID <= p1.ID {
		t.Errorf("password prompt = %+v after %+v", p2, p1)
	}
	if err := m.Answer(id, p1.ID, "x"); !errors.Is(err, session.ErrNoPrompt) {
		t.Errorf("answering an old prompt: %v", err)
	}
	if err := m.Answer(id, p2.ID, password); err != nil {
		t.Fatal(err)
	}
	rec.waitOutput(t, 0, "welcome xterm-256color 80x24")
	if in := info(t, m, id); in.State != session.StateConnected || in.Prompt != nil {
		t.Errorf("Info when connected = %+v", in)
	}
	if err := m.Write(id, []byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	end, _ := rec.state(t, 0, session.StateClosed)

	want := []string{"state connecting", "info", "prompt", "prompt", "state connected", "output", "state closed"}
	events := rec.all()
	if got := kinds(events); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q\nwant %q\n%s", got, want, dump(events))
	}
	for _, e := range events {
		if e.Session != id {
			t.Errorf("event of session %d, want %d", e.Session, id)
		}
		if e.Kind == session.EventInfo && !strings.Contains(e.Text, "alice-srv") {
			t.Errorf("info = %q", e.Text)
		}
	}
	out := rec.output(0)
	if !strings.Contains(string(out), "bye") {
		t.Errorf("output = %q", out)
	}
	if end.Info.Reason != "" || end.Info.Offset != uint64(len(out)) || end.Info.Prompt != nil {
		t.Errorf("closed snapshot = %+v, output %d bytes", end.Info, len(out))
	}
}

func TestExitReasons(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ command, reason string }{
		"status 0":  {"status:0", ""},
		"status 3":  {"status:3", "remote exited with status 3"},
		"no status": {"drop", "connection lost"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newManager(t, session.Options{})
			rec := newRecorder(t)
			id := open(t, m, keyedServer(t).spec(t, c.command), rec)
			e, _ := rec.state(t, 0, session.StateClosed)
			if e.Info.Reason != c.reason || info(t, m, id).Reason != c.reason {
				t.Errorf("reason = %q, want %q", e.Info.Reason, c.reason)
			}
		})
	}
}

// refusingAddr is an address that refuses connections for the whole test: the
// port is bound, so no other test can get it, but nothing listens on it.
func refusingAddr(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(fd)
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	return "127.0.0.1:" + strconv.Itoa(sa.(*syscall.SockaddrInet4).Port)
}

func TestDialRefused(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	addr := refusingAddr(t)
	spec := session.Spec{Kind: session.KindShell, Hops: []sshclient.Hop{hopAt(t, addr, "u")}, Settings: settings(t)}
	rec := newRecorder(t)
	open(t, m, spec, rec)
	e, _ := rec.state(t, 0, session.StateClosed)
	if !strings.Contains(e.Info.Reason, "u-srv") || !strings.Contains(e.Info.Reason, "refused") {
		t.Errorf("reason = %q", e.Info.Reason)
	}
}

func TestTunnelOnlyConnectionLost(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	k := keyedServer(t)
	p := newProxy(t, k.srv.Addr)
	spec := k.spec(t, "ignored for tunnels")
	spec.Kind = session.KindTunnelOnly
	trust(t, spec.Settings.KnownHosts, p.addr, k.srv.HostKey)
	h := hopAt(t, p.addr, "u")
	h.Identity = k.key
	spec.Hops = []sshclient.Hop{h}
	spec.Forwards = []string{"L 0:127.0.0.1:1"}
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	rec.state(t, 0, session.StateConnected)
	if err := m.Write(id, []byte("x")); !errors.Is(err, session.ErrNotConnected) {
		t.Errorf("Write on a tunnel-only session: %v", err)
	}
	if err := m.Resize(id, 100, 30); err != nil {
		t.Errorf("Resize without a shell: %v", err)
	}
	p.sever()
	e, _ := rec.state(t, 0, session.StateClosed)
	if e.Info.Reason != "connection lost" {
		t.Errorf("reason = %q", e.Info.Reason)
	}
	f := forwards(t, m, id)
	eventually(t, "the forward to stop", func() bool { f = forwards(t, m, id); return f[0].Stats.State == 0 })
	if !f[0].Wanted {
		t.Error("Wanted was not kept")
	}
	if len(rec.output(0)) != 0 || len(k.srv.SizeList()) != 0 {
		t.Error("a tunnel-only session started a shell")
	}
}

func TestCloseAndRemove(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	k := keyedServer(t)
	rec := newRecorder(t)
	id := open(t, m, k.spec(t, "emit:100 hold"), rec)
	rec.waitOutputEnd(t, 100)
	for range 2 {
		if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
			t.Fatalf("Close: %v", err)
		}
		in := info(t, m, id)
		if in.State != session.StateClosed || in.Reason != "" || in.Offset != 100 {
			t.Fatalf("after Close: %+v", in)
		}
	}
	rec.state(t, 0, session.StateClosed)
	if err := m.Write(id, []byte("x")); !errors.Is(err, session.ErrNotConnected) {
		t.Errorf("Write after Close: %v", err)
	}
	// still listed, with its replay buffer
	if l := m.List(); len(l) != 1 || l[0].ID != id {
		t.Errorf("List = %+v", l)
	}
	again := newRecorder(t)
	if err := m.Attach(id, again); err != nil {
		t.Fatal(err)
	}
	again.waitOutputEnd(t, 100)
	ev := again.all()
	if ev[0].Kind != session.EventState || ev[0].Info.State != session.StateClosed || string(again.output(0)) != string(pattern(100)) {
		t.Errorf("attach to a closed session:\n%s", dump(ev))
	}
	if err := within(t, closeBound, "Remove", func() error { return m.Remove(id) }); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Info(id); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("Info after Remove: %v", err)
	}
}

// Close during a handshake that never completes.
func TestCloseWhileConnecting(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		select {
		case c := <-accepted:
			c.Close()
		default:
		}
	})
	spec := session.Spec{Kind: session.KindShell, Hops: []sshclient.Hop{hopAt(t, ln.Addr().String(), "u")}, Settings: settings(t)}
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	eventually(t, "the TCP connection", func() bool { return len(accepted) == 1 })
	if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
	if in := info(t, m, id); in.State != session.StateClosed || in.Reason != "" {
		t.Errorf("Info = %+v", in)
	}
}

// Connected precedes the output, closed follows all of it.
func TestStateEventsAreOrderedWithOutput(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{ReplayBytes: 4096, MaxChunk: 100})
	rec := newRecorder(t)
	rec.maxChunk = 100
	open(t, m, keyedServer(t).spec(t, "emit:60000"), rec)
	rec.state(t, 0, session.StateClosed)
	events := rec.all()
	want := []string{"state connecting", "info", "state connected", "output", "state closed"}
	got := kinds(events)
	// how many progress messages there are is not fixed
	var compact []string
	for _, k := range got {
		if k != "info" || len(compact) == 0 || compact[len(compact)-1] != "info" {
			compact = append(compact, k)
		}
	}
	if !reflect.DeepEqual(compact, want) {
		t.Errorf("events = %q, want %q", compact, want)
	}
	if string(rec.output(0)) != string(pattern(60000)) {
		t.Errorf("output differs: %d bytes", len(rec.output(0)))
	}
}

func TestPromptIDsAreNotInterchangeable(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	_, specA := passwordServer(t)
	_, specB := passwordServer(t)
	a := open(t, m, specA, nil)
	b := open(t, m, specB, nil)
	pa := waitPrompt(t, m, a)
	pb := waitPrompt(t, m, b)
	if pa.ID == pb.ID {
		t.Fatalf("prompt id %d used twice", pa.ID)
	}
	for name, err := range map[string]error{
		"Answer a with b's":       m.Answer(a, pb.ID, "yes"),
		"Answer b with a's":       m.Answer(b, pa.ID, "yes"),
		"Cancel a with b's":       m.CancelPrompt(a, pb.ID),
		"Answer with unknown id":  m.Answer(a, pa.ID+1000, "yes"),
		"CancelPrompt unknown id": m.CancelPrompt(a, 0),
	} {
		if !errors.Is(err, session.ErrNoPrompt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for id, p := range map[session.ID]session.Prompt{a: pa, b: pb} {
		if in := info(t, m, id); in.Prompt == nil || *in.Prompt != p || in.State != session.StateConnecting {
			t.Errorf("session %d changed: %+v", id, in)
		}
	}
}

func TestCancelPromptAndCloseDuringPrompt(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"cancel", "close"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			m := newManager(t, session.Options{})
			_, spec := passwordServer(t)
			rec := newRecorder(t)
			id := open(t, m, spec, rec)
			p, _ := rec.prompt(t, 0)
			err := within(t, closeBound, how, func() error {
				if how == "cancel" {
					return m.CancelPrompt(id, p.ID)
				}
				return m.Close(id)
			})
			if err != nil {
				t.Fatal(err)
			}
			e, _ := rec.state(t, 0, session.StateClosed)
			if how == "close" && e.Info.Reason != "" {
				t.Errorf("reason = %q", e.Info.Reason)
			}
			if in := info(t, m, id); in.Prompt != nil {
				t.Errorf("prompt still pending: %+v", in.Prompt)
			}
			if err := m.Answer(id, p.ID, "yes"); !errors.Is(err, session.ErrNoPrompt) {
				t.Errorf("Answer afterwards: %v", err)
			}
			if err := m.CancelPrompt(id, p.ID); !errors.Is(err, session.ErrNoPrompt) {
				t.Errorf("CancelPrompt afterwards: %v", err)
			}
		})
	}
}
