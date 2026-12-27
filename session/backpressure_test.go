package session_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/holdemlab/sshdeck-core/session"
)

const (
	flood     = 8 << 20
	floodCmd  = "emit:8388608 hold"
	smallRing = 64 << 10
)

// stuck opens a flooding session whose observer blocks in its first output.
func stuck(t *testing.T, m *session.Manager) (session.ID, *recorder, *gate, *commands) {
	t.Helper()
	g := newGate(t)
	rec := newRecorder(t)
	rec.hook = func(e session.Event) {
		if e.Kind == session.EventOutput {
			g.block()
		}
	}
	k := keyedServer(t)
	id := open(t, m, k.spec(t, floodCmd), rec)
	await(t, g.entered, "the first output")
	return id, rec, g, k.cmds
}

func notFinished(t *testing.T, c *commands, d time.Duration) {
	t.Helper()
	select {
	case <-c.emitted:
		t.Fatal("the server wrote everything although the observer is blocked")
	case <-time.After(d):
	}
}

// Nothing is lost and the remote is not read ahead of the observer.
func TestBlockedObserverStopsTheRemote(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{ReplayBytes: smallRing})
	id, rec, g, cmds := stuck(t, m)
	notFinished(t, cmds, time.Second)

	var in session.Info
	within(t, closeBound, "Info, List, Resize, Write with a blocked observer", func() error {
		in = info(t, m, id)
		m.List()
		if err := m.Resize(id, 100, 30); err != nil {
			return err
		}
		return m.Write(id, []byte("x"))
	})
	delivered := len(rec.output(0))
	if limit := uint64(delivered + smallRing + session.DefaultMaxChunk); in.Offset > limit {
		t.Errorf("accepted %d bytes with %d delivered, limit %d", in.Offset, delivered, limit)
	}
	// another session is not affected
	other := newRecorder(t)
	open(t, m, keyedServer(t).spec(t, "emit:200000"), other)
	other.state(t, 0, session.StateClosed)

	g.release()
	rec.waitOutputEnd(t, flood)
	await(t, cmds.emitted, "the server to finish")
	if got := rec.output(0); !bytes.Equal(got, pattern(flood)) {
		t.Errorf("output differs: %d bytes, want %d", len(got), flood)
	}
}

func TestDetachReleasesTheRemote(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{ReplayBytes: smallRing})
	id, _, g, cmds := stuck(t, m)
	if err := within(t, closeBound, "Detach", func() error { return m.Detach(id) }); err != nil {
		t.Fatal(err)
	}
	await(t, cmds.emitted, "the server to finish after Detach")
	waitOffset(t, m, id, flood)
	g.release()
	rec := newRecorder(t)
	attach(t, m, id, rec)
	rec.waitOutputEnd(t, flood)
	if got := rec.output(0); !bytes.Equal(got, pattern(flood)[flood-smallRing:]) {
		t.Errorf("replay of %d bytes is not the tail", len(got))
	}
}

func TestCloseRemoveShutdownWithBlockedObserver(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*session.Manager, session.ID) error{
		"Close":    func(m *session.Manager, id session.ID) error { return m.Close(id) },
		"Remove":   func(m *session.Manager, id session.ID) error { return m.Remove(id) },
		"Shutdown": func(m *session.Manager, _ session.ID) error { m.Shutdown(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newManager(t, session.Options{ReplayBytes: smallRing})
			id, _, _, _ := stuck(t, m)
			if err := within(t, closeBound, name, func() error { return end(m, id) }); err != nil {
				t.Fatal(err)
			}
			if name == "Close" {
				if in := info(t, m, id); in.State != session.StateClosed || in.Reason != "" {
					t.Errorf("Info = %+v", in)
				}
			} else if len(m.List()) != 0 {
				t.Error("session still listed")
			}
		})
	}
}
