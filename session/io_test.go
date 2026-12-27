package session_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/sshtest"
)

func TestWriteOrderAndStates(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	_, spec := passwordServer(t)
	connecting := open(t, m, spec, nil)
	waitPrompt(t, m, connecting)
	if err := m.Write(connecting, []byte("x")); !errors.Is(err, session.ErrNotConnected) {
		t.Errorf("Write while connecting: %v", err)
	}

	rec := newRecorder(t)
	id := open(t, m, keyedServer(t).spec(t, "cat"), rec)
	rec.state(t, 0, session.StateConnected)
	if err := m.Write(id, nil); err != nil {
		t.Errorf("empty Write: %v", err)
	}
	var want strings.Builder
	for i := range 300 {
		chunk := fmt.Sprintf("%04d;", i)
		want.WriteString(chunk)
		if err := m.Write(id, []byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	rec.waitOutputEnd(t, uint64(want.Len()))
	if got := string(rec.output(0)); got != want.String() {
		t.Errorf("echo differs: %d bytes, want %d", len(got), want.Len())
	}
}

func TestResize(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	k := keyedServer(t)
	id := open(t, m, k.spec(t, "hold"), nil)
	waitState(t, m, id, session.StateConnected)
	for _, bad := range [][2]int{{0, 10}, {10, 0}, {-1, 10}, {session.MaxSize + 1, 10}, {10, session.MaxSize + 1}} {
		if err := m.Resize(id, bad[0], bad[1]); !errors.Is(err, session.ErrInvalidSpec) {
			t.Errorf("Resize%v = %v", bad, err)
		}
	}
	last := func(w, h int) {
		t.Helper()
		eventually(t, fmt.Sprintf("the server to see %dx%d", w, h), func() bool {
			s := k.srv.SizeList()
			return len(s) > 0 && s[len(s)-1].Width == w && s[len(s)-1].Height == h
		})
		if in := info(t, m, id); in.Cols != w || in.Rows != h {
			t.Errorf("Info size %dx%d, want %dx%d", in.Cols, in.Rows, w, h)
		}
	}
	for _, s := range [][2]int{{1, 1}, {session.MaxSize, session.MaxSize}, {120, 40}} {
		if err := m.Resize(id, s[0], s[1]); err != nil {
			t.Fatal(err)
		}
		last(s[0], s[1])
	}
	if err := m.Close(id); err != nil {
		t.Fatal(err)
	}
	if err := m.Resize(id, 132, 43); err != nil {
		t.Errorf("Resize while closed: %v", err)
	}
	if err := m.Reconnect(id, nil); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, session.StateConnected)
	last(132, 43)
}

// The key goes into authorized_keys over the live connection.
func TestInstallKey(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	pk, err := sshclient.GenerateKey(filepath.Join(t.TempDir(), "id"), "")
	if err != nil {
		t.Fatal(err)
	}
	_, spec := passwordServer(t)
	connecting := open(t, m, spec, nil)
	waitPrompt(t, m, connecting)
	if _, err := m.InstallKey(connecting, pk); !errors.Is(err, session.ErrNotConnected) {
		t.Errorf("while connecting: %v", err)
	}
	for _, kind := range []session.Kind{session.KindShell, session.KindTunnelOnly} {
		k := keyedServer(t)
		k.cmds.home = t.TempDir()
		s := k.spec(t, "")
		s.Kind = kind
		id := open(t, m, s, nil)
		waitState(t, m, id, session.StateConnected)
		if added, err := m.InstallKey(id, pk); err != nil || !added {
			t.Fatalf("kind %d: InstallKey = %v, %v", kind, added, err)
		}
		if added, err := m.InstallKey(id, pk); err != nil || added {
			t.Errorf("kind %d: second InstallKey = %v, %v", kind, added, err)
		}
		data, _ := os.ReadFile(filepath.Join(k.cmds.home, ".ssh", "authorized_keys"))
		if strings.TrimSpace(string(data)) != pk.Line {
			t.Errorf("authorized_keys = %q", data)
		}
		if err := m.Close(id); err != nil {
			t.Fatal(err)
		}
		if _, err := m.InstallKey(id, pk); !errors.Is(err, session.ErrNotConnected) {
			t.Errorf("after Close: %v", err)
		}
	}
}

type liveLog struct {
	mu         sync.Mutex
	got        []int
	inCall     atomic.Int32
	concurrent atomic.Bool
}

func (l *liveLog) add(n int) {
	if l.inCall.Add(1) != 1 {
		l.concurrent.Store(true)
	}
	l.mu.Lock()
	l.got = append(l.got, n)
	l.mu.Unlock()
	l.inCall.Add(-1)
}

func (l *liveLog) list() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]int(nil), l.got...)
}

func (l *liveLog) wait(t *testing.T, want ...int) {
	t.Helper()
	eventually(t, fmt.Sprintf("OnLive %v", want), func() bool { return len(l.list()) >= len(want) })
	if got := l.list(); !reflect.DeepEqual(got, want) {
		t.Fatalf("OnLive = %v, want %v", got, want)
	}
}

// Live sessions are counted with no observer at all.
func TestOnLive(t *testing.T) {
	t.Parallel()
	live := &liveLog{}
	m := newManager(t, session.Options{OnLive: live.add})
	a := open(t, m, keyedServer(t).spec(t, "cat"), nil)
	live.wait(t, 1)
	_, spec := passwordServer(t)
	b := open(t, m, spec, nil)
	live.wait(t, 1, 2)
	waitState(t, m, a, session.StateConnected) // connecting → connected is no change

	if err := m.Close(a); err != nil {
		t.Fatal(err)
	}
	// Close returns after the call for its change
	if got := live.list(); !reflect.DeepEqual(got, []int{1, 2, 1}) {
		t.Fatalf("after Close: %v", got)
	}
	if err := m.Close(a); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconnect(a, nil); err != nil {
		t.Fatal(err)
	}
	live.wait(t, 1, 2, 1, 2)
	if err := m.Remove(b); err != nil {
		t.Fatal(err)
	}
	live.wait(t, 1, 2, 1, 2, 1)
	waitState(t, m, a, session.StateConnected)
	if err := m.Remove(a); err != nil {
		t.Fatal(err)
	}
	live.wait(t, 1, 2, 1, 2, 1, 0)

	// a session that ends by itself
	open(t, m, keyedServer(t).spec(t, "status:0"), nil)
	live.wait(t, 1, 2, 1, 2, 1, 0, 1, 0)
	if live.concurrent.Load() {
		t.Error("OnLive was called concurrently")
	}
}

func TestSecrets(t *testing.T) {
	t.Parallel()
	for _, remember := range []bool{true, false} {
		t.Run(fmt.Sprintf("remember=%v", remember), func(t *testing.T) {
			t.Parallel()
			sec := sshclient.NewSecrets()
			m := newManager(t, session.Options{Secrets: sec})
			_, spec := passwordServer(t)
			spec.Settings.RememberPasswords = remember
			rec := newRecorder(t)
			id := open(t, m, spec, rec)
			answerPrompts(t, m, id, rec, 0, "yes", password)
			rec.state(t, 0, session.StateConnected)

			second := newRecorder(t)
			id2 := open(t, m, spec, second)
			if !remember {
				answerPrompts(t, m, id2, second, 0, password)
			}
			second.state(t, 0, session.StateConnected)
			want := 0
			if remember {
				want = 1
				for _, e := range second.all() {
					if e.Kind == session.EventPrompt {
						t.Errorf("asked again: %q", e.Prompt.Text)
					}
				}
			}
			if p, k := sec.Count(); p != want || k != 0 {
				t.Errorf("Count = %d, %d", p, k)
			}
		})
	}
}

// Without Options.Secrets nothing is remembered even when the setting is on.
func TestNoSecretsStore(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	_, spec := passwordServer(t)
	spec.Settings.RememberPasswords = true
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	answerPrompts(t, m, id, rec, 0, "yes", password)
	rec.state(t, 0, session.StateConnected)
	second := newRecorder(t)
	id2 := open(t, m, spec, second)
	answerPrompts(t, m, id2, second, 0, password)
	second.state(t, 0, session.StateConnected)
}

// Three sessions at once, each with its own output, prompts and state.
func TestThreeSessions(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	var ids [3]session.ID
	var recs [3]*recorder
	for i := range ids {
		srv := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"u": password}})
		spec := session.Spec{Kind: session.KindShell, Name: fmt.Sprint(i), Settings: settings(t),
			Hops: []sshclient.Hop{hopAt(t, srv.Addr, "u")}}
		recs[i] = newRecorder(t)
		ids[i] = open(t, m, spec, recs[i])
	}
	for _, i := range []int{2, 0, 1} {
		answerPrompts(t, m, ids[i], recs[i], 0, "yes", password)
		recs[i].waitOutput(t, 0, "welcome")
	}
	for i, id := range ids {
		if err := m.Write(id, fmt.Appendf(nil, "from-%d\r", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range ids {
		recs[i].waitOutput(t, 0, fmt.Sprintf("you said: from-%d", i))
		for j := range ids {
			if i != j && bytes.Contains(recs[i].output(0), fmt.Appendf(nil, "from-%d", j)) {
				t.Errorf("session %d got output of %d", i, j)
			}
		}
	}
	if err := m.Close(ids[1]); err != nil {
		t.Fatal(err)
	}
	l := m.List()
	if len(l) != 3 || l[0].State != session.StateConnected || l[1].State != session.StateClosed || l[2].State != session.StateConnected {
		t.Errorf("List = %+v", l)
	}
}

// Every method may be called from inside Observer.Event.
func TestCallingTheManagerFromTheCallback(t *testing.T) {
	t.Parallel()
	for name, last := range map[string]func(*session.Manager, session.ID) error{
		"Close":    func(m *session.Manager, id session.ID) error { return m.Close(id) },
		"Remove":   func(m *session.Manager, id session.ID) error { return m.Remove(id) },
		"Detach":   func(m *session.Manager, id session.ID) error { return m.Detach(id) },
		"Shutdown": func(m *session.Manager, _ session.ID) error { m.Shutdown(); return nil },
		"Attach": func(m *session.Manager, id session.ID) error {
			return m.Attach(id, session.ObserverFunc(func(session.Event) {}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newManager(t, session.Options{})
			_, spec := passwordServer(t)
			done := make(chan error, 1)
			var once sync.Once
			o := session.ObserverFunc(func(e session.Event) {
				switch e.Kind {
				case session.EventPrompt:
					answer := password
					if e.Prompt.Echo {
						answer = "yes"
					}
					if err := m.Answer(e.Session, e.Prompt.ID, answer); err != nil {
						once.Do(func() { done <- err })
					}
				case session.EventOutput:
					once.Do(func() {
						_, err := m.Info(e.Session)
						m.List()
						err = errors.Join(err, m.Write(e.Session, []byte("x")), m.Resize(e.Session, 90, 30))
						_, ferr := m.AddForward(e.Session, "D 0")
						done <- errors.Join(err, ferr, last(m, e.Session))
					})
				}
			})
			open(t, m, spec, o)
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(wait):
				t.Fatal("deadlock")
			}
		})
	}
}

// Meant for the race detector: all methods are safe for concurrent use.
func TestConcurrentUse(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{ReplayBytes: 4096})
	id := open(t, m, keyedServer(t).spec(t, "cat"), nil)
	waitState(t, m, id, session.StateConnected)
	sp := parseForward("D 0")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				errs := []error{
					m.Attach(id, session.ObserverFunc(func(session.Event) {})),
					m.Write(id, []byte("data")),
					m.Resize(id, 80+i%10, 24),
					m.Detach(id),
				}
				m.List()
				m.Info(id)
				m.Forwards(id)
				if _, err := m.AddForward(id, "D 0"); err != nil && !errors.Is(err, session.ErrForwardExists) {
					errs = append(errs, err)
				}
				for _, err := range []error{m.ToggleForward(id, sp), m.RemoveForward(id, sp)} {
					if !errors.Is(err, session.ErrNoForward) {
						errs = append(errs, err)
					}
				}
				if err := errors.Join(errs...); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	await(t, done, "concurrent calls")
	if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
}
