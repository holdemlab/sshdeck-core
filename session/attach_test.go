package session_test

import (
	"bytes"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/holdemlab/sshdeck-core/session"
)

func attach(t *testing.T, m *session.Manager, id session.ID, o session.Observer) {
	t.Helper()
	if err := m.Attach(id, o); err != nil {
		t.Fatalf("Attach: %v", err)
	}
}

// Open detached, attach at the pending prompt, detach and attach again.
func TestAttachRedeliversPendingPrompt(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	_, spec := passwordServer(t)
	id := open(t, m, spec, nil)
	p := waitPrompt(t, m, id)

	for range 2 {
		rec := newRecorder(t)
		attach(t, m, id, rec)
		rec.find(t, 0, "prompt", func(e session.Event) bool { return e.Kind == session.EventPrompt })
		ev := rec.all()
		if len(ev) < 2 || ev[0].Kind != session.EventState || ev[0].Info.State != session.StateConnecting ||
			ev[0].Info.Offset != 0 || ev[1].Kind != session.EventPrompt || ev[1].Prompt != p {
			t.Fatalf("attach sequence:\n%s", dump(ev))
		}
		if err := m.Detach(id); err != nil {
			t.Fatal(err)
		}
	}
	rec := newRecorder(t)
	attach(t, m, id, rec)
	answerPrompts(t, m, id, rec, 0, "yes", password)
	rec.waitOutput(t, 0, "welcome")
}

// Detached, the buffer keeps exactly the last ReplayBytes bytes.
func TestDetachedKeepsTheTail(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		opts             session.Options
		total, keep, max int
	}{
		"small buffer":        {session.Options{ReplayBytes: 4096, MaxChunk: 1000}, 100000, 4096, 1000},
		"defaults":            {session.Options{}, 300000, session.DefaultReplayBytes, session.DefaultMaxChunk},
		"negative options":    {session.Options{ReplayBytes: -1, MaxChunk: -1}, 300000, session.DefaultReplayBytes, session.DefaultMaxChunk},
		"chunk capped":        {session.Options{ReplayBytes: 512, MaxChunk: 4096}, 5000, 512, 512},
		"less than a buffer":  {session.Options{ReplayBytes: 4096}, 100, 100, 4096},
		"exactly the buffer":  {session.Options{ReplayBytes: 4096}, 4096, 4096, 4096},
		"one byte over limit": {session.Options{ReplayBytes: 4096}, 4097, 4096, 4096},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newManager(t, c.opts)
			id := open(t, m, keyedServer(t).spec(t, "emit:"+strconv.Itoa(c.total)+" hold"), nil)
			waitState(t, m, id, session.StateConnected)
			waitOffset(t, m, id, uint64(c.total))

			rec := newRecorder(t)
			rec.maxChunk = c.max
			attach(t, m, id, rec)
			rec.waitOutputEnd(t, uint64(c.total))
			ev := rec.all()
			if ev[0].Kind != session.EventState || ev[0].Info.State != session.StateConnected || ev[0].Info.Offset != uint64(c.total) {
				t.Fatalf("first event:\n%s", dump(ev[:1]))
			}
			if ev[1].Kind != session.EventOutput || ev[1].Offset != uint64(c.total-c.keep) {
				t.Fatalf("replay does not start at %d:\n%s", c.total-c.keep, dump(ev[:2]))
			}
			if got := rec.output(0); !bytes.Equal(got, pattern(c.total)[c.total-c.keep:]) {
				t.Errorf("replayed %d bytes, want the last %d", len(got), c.keep)
			}
		})
	}
}

// A replacing Attach and Detach: the old observer gets at most one more call,
// the new one gets replay and live output without a gap.
func TestReplaceAndDetach(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	first := newRecorder(t)
	id := open(t, m, keyedServer(t).spec(t, "cat"), first)
	first.state(t, 0, session.StateConnected)
	write := func(s string) {
		t.Helper()
		if err := m.Write(id, []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	write("one;")
	first.waitOutput(t, 0, "one;")

	second := newRecorder(t)
	attach(t, m, id, second)
	n := first.len()
	write("two;")
	second.waitOutput(t, 0, "one;two;")
	if got := first.len(); got > n+1 {
		t.Errorf("replaced observer got %d more calls", got-n)
	}

	if err := m.Detach(id); err != nil {
		t.Fatal(err)
	}
	n = second.len()
	if err := m.Detach(id); err != nil {
		t.Errorf("second Detach: %v", err)
	}
	write("three;")
	waitOffset(t, m, id, uint64(len("one;two;three;")))
	third := newRecorder(t)
	attach(t, m, id, third)
	third.waitOutput(t, 0, "one;two;three;")
	if got := second.len(); got > n+1 {
		t.Errorf("detached observer got %d more calls", got-n)
	}
}

// Attach with everything at once: state, replay, pending prompt.
func TestAttachOrderWithReplayAndPrompt(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{ReplayBytes: 4096, MaxChunk: 500})
	k := keyedServer(t)
	id := open(t, m, k.spec(t, "emit:10000"), nil)
	waitState(t, m, id, session.StateClosed)

	_, other := passwordServer(t)
	if err := m.Reconnect(id, &other); err != nil {
		t.Fatal(err)
	}
	p := waitPrompt(t, m, id)
	rec := newRecorder(t)
	rec.maxChunk = 500
	attach(t, m, id, rec)
	got, i := rec.prompt(t, 0)
	ev := rec.all()
	if got != p || ev[0].Kind != session.EventState || ev[0].Info.Offset != 10000 {
		t.Fatalf("attach sequence:\n%s", dump(ev))
	}
	var replay []byte
	for _, e := range ev[1:i] {
		if e.Kind != session.EventOutput {
			t.Fatalf("unexpected event before the prompt:\n%s", dump(ev))
		}
		replay = append(replay, e.Data...)
	}
	if !bytes.Equal(replay, pattern(10000)[10000-4096:]) {
		t.Errorf("replay before the prompt is %d bytes", len(replay))
	}
}

// The queue of non-output events is bounded; state is never dropped.
func TestEventQueueIsBounded(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	g := newGate(t)
	rec := newRecorder(t)
	rec.hook = func(e session.Event) {
		if e.Kind == session.EventForward {
			g.block()
		}
	}
	id := open(t, m, keyedServer(t).spec(t, "hold"), rec)
	rec.state(t, 0, session.StateConnected)
	port := strconv.Itoa(busyPort(t))
	const adds = 1100
	within(t, wait, "AddForward with a blocked observer", func() error {
		for i := 1; i <= adds; i++ {
			if _, err := m.AddForward(id, "L "+port+":localhost:"+strconv.Itoa(i)); err == nil {
				return errors.New("a forward on a busy port started")
			}
		}
		return nil
	})
	await(t, g.entered, "the first forward event")
	// forward events are reported asynchronously: let them all be queued
	time.Sleep(500 * time.Millisecond)
	if err := within(t, closeBound, "Close with a full queue", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
	g.release()
	rec.state(t, 0, session.StateClosed)

	count := 0
	for _, e := range rec.all() {
		if e.Kind == session.EventForward {
			count++
		}
	}
	if count > session.MaxQueuedEvents+1 || count < 1000 {
		t.Errorf("%d forward events delivered, want at most %d (and the queue filled)", count, session.MaxQueuedEvents+1)
	}
}
