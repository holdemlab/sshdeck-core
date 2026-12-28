package session_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/localshell"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
)

func TestConstantsAndErrors(t *testing.T) {
	t.Parallel()
	for s, want := range map[session.State]string{
		session.StateConnecting: "connecting",
		session.StateConnected:  "connected",
		session.StateClosed:     "closed",
	} {
		if s.String() != want {
			t.Errorf("State(%d).String() = %q, want %q", s, s, want)
		}
	}
	if session.DefaultReplayBytes != 256<<10 || session.DefaultMaxChunk != 32<<10 ||
		session.MaxSize != 1000 || session.MaxQueuedEvents != 1024 {
		t.Error("the documented limits changed")
	}
	for err, want := range map[error]string{
		session.ErrShutdown:      "session: manager is shut down",
		session.ErrNotFound:      "session: no such session",
		session.ErrInvalidSpec:   "session: invalid spec",
		session.ErrBusy:          "session: connecting or connected",
		session.ErrNotConnected:  "session: not connected",
		session.ErrNoPrompt:      "session: no such pending prompt",
		session.ErrUnsupported:   "session: not supported for this kind of session",
		session.ErrForwardExists: "session: forward already exists",
		session.ErrNoForward:     "session: no such forward",
	} {
		if err.Error() != want {
			t.Errorf("error text %q, want %q", err, want)
		}
	}
	var got session.Event
	var o session.Observer = session.ObserverFunc(func(e session.Event) { got = e })
	o.Event(session.Event{Text: "x"})
	if got.Text != "x" {
		t.Error("ObserverFunc does not call the function")
	}
}

// validSpec passes validation; nothing listens on the address.
func validSpec(t *testing.T) session.Spec {
	return session.Spec{Kind: session.KindShell, Settings: settings(t),
		Hops: []sshclient.Hop{{Name: "h", Host: "127.0.0.1", Port: 1, User: "u"}}}
}

func TestOpenRejectsInvalidSpecs(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var live []int
	m := newManager(t, session.Options{OnLive: func(n int) { mu.Lock(); live = append(live, n); mu.Unlock() }})
	rec := newRecorder(t)

	local := session.Spec{Kind: session.KindLocal, Settings: settings(t)}
	cases := map[string]func() session.Spec{
		"unknown kind":  func() session.Spec { s := validSpec(t); s.Kind = session.Kind(7); return s },
		"negative kind": func() session.Spec { s := validSpec(t); s.Kind = session.Kind(-1); return s },
		"cols too big":  func() session.Spec { s := validSpec(t); s.Cols = session.MaxSize + 1; return s },
		"rows too big":  func() session.Spec { s := validSpec(t); s.Rows = session.MaxSize + 1; return s },
		"no hops":       func() session.Spec { s := validSpec(t); s.Hops = nil; return s },
		"tunnel no hops": func() session.Spec {
			s := validSpec(t)
			s.Kind, s.Hops = session.KindTunnelOnly, nil
			return s
		},
		"empty host": func() session.Spec {
			s := validSpec(t)
			s.Hops = append([]sshclient.Hop{{Name: "j", User: "u"}}, s.Hops...)
			return s
		},
		"no known_hosts": func() session.Spec { s := validSpec(t); s.Settings.KnownHosts = ""; return s },
		"bad forward":    func() session.Spec { s := validSpec(t); s.Forwards = []string{"D 1080", "L 8080"}; return s },
		"local with hops": func() session.Spec {
			s := local
			s.Hops = validSpec(t).Hops
			return s
		},
		"local with forwards": func() session.Spec { s := local; s.Forwards = []string{"D 1080"}; return s },
	}
	for name, spec := range cases {
		id, err := m.Open(spec(), rec)
		if !localshell.Supported() && spec().Kind == session.KindLocal {
			if !errors.Is(err, localshell.ErrUnsupported) {
				t.Errorf("%s: err = %v", name, err)
			}
			continue
		}
		if !errors.Is(err, session.ErrInvalidSpec) {
			t.Errorf("%s: Open = %d, %v; want ErrInvalidSpec", name, id, err)
		}
	}
	if l := m.List(); len(l) != 0 {
		t.Errorf("rejected specs left sessions: %+v", l)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(live) != 0 {
		t.Errorf("OnLive called for rejected specs: %v", live)
	}
	if rec.len() != 0 {
		t.Errorf("events for rejected specs:\n%s", dump(rec.all()))
	}
}

func TestIDsStartAtOneAndAreNotReused(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	k := keyedServer(t)
	bad := k.spec(t, "hold")
	bad.Hops = nil
	if _, err := m.Open(bad, nil); err == nil {
		t.Fatal("accepted")
	}
	a := open(t, m, k.spec(t, "hold"), nil)
	b := open(t, m, k.spec(t, "hold"), nil)
	if a != 1 || b != 2 {
		t.Fatalf("ids %d %d, want 1 2", a, b)
	}
	if err := m.Remove(b); err != nil {
		t.Fatal(err)
	}
	if c := open(t, m, k.spec(t, "hold"), nil); c != 3 {
		t.Errorf("id after Remove = %d, want 3", c)
	}
	var ids []session.ID
	for _, i := range m.List() {
		ids = append(ids, i.ID)
	}
	if !reflect.DeepEqual(ids, []session.ID{1, 3}) {
		t.Errorf("List order = %v", ids)
	}
}

// Sizes below 1 mean 80x24; MaxSize is accepted; the server sees them.
func TestOpenSizesAndTerm(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ cols, rows, wantCols, wantRows int }{
		{0, 0, 80, 24}, {-5, -1, 80, 24}, {session.MaxSize, 1, session.MaxSize, 1}, {100, 30, 100, 30},
	} {
		t.Run(fmt.Sprintf("%dx%d", c.cols, c.rows), func(t *testing.T) {
			t.Parallel()
			m := newManager(t, session.Options{})
			k := keyedServer(t)
			spec := k.spec(t, "")
			spec.Cols, spec.Rows = c.cols, c.rows
			spec.Settings.Term = ""
			spec.Settings.ConnectTimeout = 0 // means 15 s
			rec := newRecorder(t)
			id := open(t, m, spec, rec)
			rec.waitOutput(t, 0, fmt.Sprintf("welcome xterm-256color %dx%d", c.wantCols, c.wantRows))
			if i := info(t, m, id); i.Cols != c.wantCols || i.Rows != c.wantRows {
				t.Errorf("Info size %dx%d", i.Cols, i.Rows)
			}
		})
	}
}

// The first event is the connecting snapshot with the route already set.
func TestFirstEventAndRoute(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	spec := validSpec(t)
	spec.Name = "prod/web"
	spec.Hops = []sshclient.Hop{
		{Name: "j", Host: "127.0.0.1", Port: 1, User: "jumper"},
		{Name: "t", Host: "target.invalid", Port: 22, User: "deploy"},
	}
	spec.Cols, spec.Rows = 90, 25
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	first, _ := rec.find(t, 0, "any event", func(session.Event) bool { return true })
	want := session.Info{ID: id, Kind: session.KindShell, Name: "prod/web", State: session.StateConnecting,
		Route: "jumper@127.0.0.1 → deploy@target.invalid", Cols: 90, Rows: 25}
	if first.Kind != session.EventState || first.Session != id || !reflect.DeepEqual(first.Info, want) {
		t.Errorf("first event = %+v\nwant info %+v", first, want)
	}
	rec.state(t, 0, session.StateClosed)
}

// The caller's slices are copied, and equal forwards are listed once.
func TestSpecIsCopiedAndForwardsDeduplicated(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	k := keyedServer(t)
	spec := k.spec(t, "hold")
	// unknown host: the client waits at a prompt while the caller's spec changes
	spec.Settings.KnownHosts = spec.Settings.KnownHosts + ".empty"
	spec.Settings.Identities = []string{k.key}
	spec.Hops[0].Identity = ""
	spec.Forwards = []string{"L 0:localhost:80", "D 0", "0:localhost:80", "d 0"}
	id := open(t, m, spec, nil)
	p := waitPrompt(t, m, id)
	spec.Settings.Identities[0] = "/nonexistent/key"
	spec.Hops[0] = sshclient.Hop{Name: "gone", Host: "gone.invalid", User: "x"}
	spec.Forwards[0] = "R 0:localhost:1"
	if err := m.Answer(id, p.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, session.StateConnected)
	var got []string
	for _, f := range forwards(t, m, id) {
		got = append(got, f.Spec.String())
		if !f.Wanted {
			t.Errorf("%s is not wanted", f.Spec)
		}
	}
	if !reflect.DeepEqual(got, []string{"L 0:localhost:80", "D 0"}) {
		t.Errorf("forwards = %q", got)
	}
	if err := m.Close(id); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconnect(id, nil); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, session.StateConnected) // the stored hops, not the changed ones
}

func TestNewSpec(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Folders: []*config.Folder{
			{Name: "infra", Sessions: []*config.Session{{Name: "proxy", Host: "proxy.example", Defaults: config.Defaults{User: "jumper", Port: 2200}}}},
			{Name: "prod", Defaults: config.Defaults{Jump: "infra/proxy", User: "deploy"}, Sessions: []*config.Session{
				{Name: "web", Host: "10.0.0.1", Command: "htop", Forwards: []string{"D 1080", "L 8080:localhost:80"}},
			}},
		},
		Sessions: []*config.Session{
			{Name: "a", Host: "a", Defaults: config.Defaults{Jump: "b"}},
			{Name: "b", Host: "b", Defaults: config.Defaults{Jump: "a"}},
		},
	}
	target, ok := cfg.Find("prod/web")
	if !ok {
		t.Fatal("not found")
	}
	hops, err := sshclient.Plan(cfg, target)
	if err != nil || len(hops) != 2 {
		t.Fatal(hops, err)
	}
	s := settings(t)
	s.Term = "vt220"
	want := session.Spec{Kind: session.KindShell, Name: "prod/web", Hops: hops, Command: "htop",
		Forwards: []string{"D 1080", "L 8080:localhost:80"}, Settings: s}
	got, err := session.NewSpec(cfg, target, s, false)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("NewSpec = %+v, %v\nwant %+v", got, err, want)
	}
	want.Kind, want.Command = session.KindTunnelOnly, ""
	got, err = session.NewSpec(cfg, target, s, true)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("tunnel-only NewSpec = %+v, %v\nwant %+v", got, err, want)
	}

	loop, _ := cfg.Find("a")
	_, planErr := sshclient.Plan(cfg, loop)
	if _, err := session.NewSpec(cfg, loop, s, false); planErr == nil || err == nil || err.Error() != planErr.Error() {
		t.Errorf("jump loop: %v, want %v", err, planErr)
	}
}

func TestUnknownIDs(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	k := keyedServer(t)
	removed := open(t, m, k.spec(t, "hold"), nil)
	if err := within(t, closeBound, "Remove", func() error { return m.Remove(removed) }); err != nil {
		t.Fatal(err)
	}
	for _, id := range []session.ID{0, removed, 999} {
		for name, err := range everyMethod(m, id) {
			if !errors.Is(err, session.ErrNotFound) {
				t.Errorf("%s(%d) = %v, want ErrNotFound", name, id, err)
			}
		}
	}
	if len(m.List()) != 0 {
		t.Error("removed session still listed")
	}
}

// everyMethod calls every method that takes an ID.
func everyMethod(m *session.Manager, id session.ID) map[string]error {
	o := session.ObserverFunc(func(session.Event) {})
	sp := parseForward("D 1080")
	_, infoErr := m.Info(id)
	_, fwErr := m.Forwards(id)
	_, addErr := m.AddForward(id, "D 1080")
	_, keyErr := m.InstallKey(id, sshclient.PublicKey{})
	_, runErr := m.Run(context.Background(), id, "true", nil, nil, nil)
	_, besideErr := m.OpenBeside(id, session.Beside{Command: "true"}, o)
	return map[string]error{
		"OpenBeside":    besideErr,
		"Reconnect":     m.Reconnect(id, nil),
		"Close":         m.Close(id),
		"Remove":        m.Remove(id),
		"Info":          infoErr,
		"Attach":        m.Attach(id, o),
		"Detach":        m.Detach(id),
		"Write":         m.Write(id, []byte("x")),
		"Resize":        m.Resize(id, 10, 10),
		"Answer":        m.Answer(id, 1, "x"),
		"CancelPrompt":  m.CancelPrompt(id, 1),
		"Forwards":      fwErr,
		"AddForward":    addErr,
		"ToggleForward": m.ToggleForward(id, sp),
		"RemoveForward": m.RemoveForward(id, sp),
		"InstallKey":    keyErr,
		"Run":           runErr,
	}
}

func TestShutdown(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var live []int
	m := newManager(t, session.Options{OnLive: func(n int) { mu.Lock(); live = append(live, n); mu.Unlock() }})
	k := keyedServer(t)
	a := open(t, m, k.spec(t, "hold"), nil)
	rec := newRecorder(t)
	_, spec := passwordServer(t)
	b := open(t, m, spec, rec) // stays at the host key prompt
	waitState(t, m, a, session.StateConnected)
	rec.prompt(t, 0)

	within(t, 2*closeBound, "Shutdown", func() error { m.Shutdown(); return nil })
	mu.Lock()
	if len(live) == 0 || live[len(live)-1] != 0 {
		t.Errorf("OnLive after Shutdown = %v", live)
	}
	mu.Unlock()
	within(t, closeBound, "second Shutdown", func() error { m.Shutdown(); return nil })
	if len(m.List()) != 0 {
		t.Errorf("sessions left: %+v", m.List())
	}
	for _, id := range []session.ID{a, b} {
		if _, err := m.Info(id); !errors.Is(err, session.ErrNotFound) {
			t.Errorf("Info(%d) = %v", id, err)
		}
	}
	// ErrShutdown comes before validation
	for _, s := range []session.Spec{k.spec(t, "hold"), {Kind: session.Kind(9)}} {
		if _, err := m.Open(s, nil); !errors.Is(err, session.ErrShutdown) {
			t.Errorf("Open after Shutdown = %v", err)
		}
	}
}
