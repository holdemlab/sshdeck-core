package session_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
)

func TestReconnectBusy(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	_, spec := passwordServer(t)
	id := open(t, m, spec, nil)
	waitPrompt(t, m, id)
	if err := m.Reconnect(id, nil); !errors.Is(err, session.ErrBusy) {
		t.Errorf("while connecting: %v", err)
	}
	other := open(t, m, keyedServer(t).spec(t, "hold"), nil)
	waitState(t, m, other, session.StateConnected)
	if err := m.Reconnect(other, nil); !errors.Is(err, session.ErrBusy) {
		t.Errorf("while connected: %v", err)
	}
}

// The same observer keeps receiving; offsets continue and the buffer is kept.
func TestReconnectSameSpec(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	id := open(t, m, keyedServer(t).spec(t, "emit:1000 status:3"), rec)
	_, i := rec.state(t, 0, session.StateClosed)

	if err := m.Reconnect(id, nil); err != nil {
		t.Fatal(err)
	}
	e, j := rec.state(t, i+1, session.StateConnecting)
	if e.Info.Reason != "" || e.Info.Offset != 1000 {
		t.Errorf("connecting snapshot = %+v", e.Info)
	}
	end, _ := rec.state(t, j, session.StateClosed)
	if end.Info.Reason != "remote exited with status 3" || end.Info.Offset != 2000 {
		t.Errorf("closed snapshot = %+v", end.Info)
	}
	want := append(pattern(1000), pattern(1000)...)
	if !bytes.Equal(rec.output(0), want) {
		t.Errorf("output %d bytes", len(rec.output(0)))
	}
	replay := newRecorder(t)
	attach(t, m, id, replay)
	replay.waitOutputEnd(t, 2000)
	if !bytes.Equal(replay.output(0), want) {
		t.Errorf("replay %d bytes", len(replay.output(0)))
	}
}

func TestReconnectWithUpdate(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	a, b := keyedServer(t), keyedServer(t)
	spec := a.spec(t, "status:0")
	spec.Forwards = []string{"D 0"}
	spec.Cols, spec.Rows = 100, 30
	id := open(t, m, spec, nil)
	waitState(t, m, id, session.StateClosed)

	bad := b.spec(t, "hold")
	bad.Kind = session.KindTunnelOnly
	if err := m.Reconnect(id, &bad); !errors.Is(err, session.ErrInvalidSpec) {
		t.Errorf("kind mismatch: %v", err)
	}
	for name, mutate := range map[string]func(*session.Spec){
		"no hops":        func(s *session.Spec) { s.Hops = nil },
		"no known_hosts": func(s *session.Spec) { s.Settings.KnownHosts = "" },
	} {
		bad := b.spec(t, "hold")
		mutate(&bad)
		if err := m.Reconnect(id, &bad); !errors.Is(err, session.ErrInvalidSpec) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if in := info(t, m, id); in.State != session.StateClosed || in.Name != "srv" {
		t.Errorf("after rejected updates: %+v", in)
	}

	next := b.spec(t, "emit:64 hold")
	next.Name = "renamed"
	next.Hops = []sshclient.Hop{next.Hops[0]}
	next.Hops[0].User = "v"
	next.Forwards = []string{"D 1", "L 0:localhost:1"} // ignored
	next.Cols, next.Rows = 10, 10                      // ignored
	if err := m.Reconnect(id, &next); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, session.StateConnected)
	waitOffset(t, m, id, 64)
	in := info(t, m, id)
	if in.Name != "renamed" || in.Route != "v@127.0.0.1" || in.Cols != 100 || in.Rows != 30 {
		t.Errorf("Info = %+v", in)
	}
	f := waitForward(t, m, id, 0, 1) // Listening
	if all := forwards(t, m, id); len(all) != 1 || f.Spec.String() != "D 0" {
		t.Errorf("forwards = %+v", all)
	}
	if s := b.srv.SizeList(); len(s) != 1 || s[0].Width != 100 || s[0].Height != 30 {
		t.Errorf("sizes on the new server = %+v", s)
	}
}

// Reconnect does not wait for the connection.
func TestReconnectReturnsBeforeConnected(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	id := open(t, m, keyedServer(t).spec(t, "status:0"), nil)
	waitState(t, m, id, session.StateClosed)
	_, other := passwordServer(t)
	if err := within(t, closeBound, "Reconnect", func() error { return m.Reconnect(id, &other) }); err != nil {
		t.Fatal(err)
	}
	waitPrompt(t, m, id)
	if in := info(t, m, id); in.State != session.StateConnecting || in.Reason != "" {
		t.Errorf("Info = %+v", in)
	}
}
