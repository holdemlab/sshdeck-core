// End-to-end scenarios over the public API only.
package e2e_test

import (
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/internal/testenv"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/sshtest"
)

const wait = 20 * time.Second

func TestMain(m *testing.M) { os.Exit(testenv.Main(m)) }

// ui is a front end's view of one session.
type ui struct {
	mu      sync.Mutex
	events  []session.Event
	changed chan struct{}
	cursor  int
}

func newUI() *ui { return &ui{changed: make(chan struct{})} }

func (u *ui) Event(e session.Event) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.events = append(u.events, e)
	close(u.changed)
	u.changed = make(chan struct{})
}

// next waits for the next event, from the cursor on, that matches.
func (u *ui) next(t *testing.T, what string, match func(session.Event) bool) session.Event {
	t.Helper()
	deadline := time.After(wait)
	for {
		u.mu.Lock()
		for u.cursor < len(u.events) {
			e := u.events[u.cursor]
			u.cursor++
			if match(e) {
				u.mu.Unlock()
				return e
			}
			if e.Kind == session.EventState && e.Info.State == session.StateClosed {
				u.mu.Unlock()
				t.Fatalf("session closed while waiting for %s: %q", what, e.Info.Reason)
			}
		}
		changed := u.changed
		u.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (u *ui) state(t *testing.T, s session.State) {
	t.Helper()
	u.next(t, s.String(), func(e session.Event) bool { return e.Kind == session.EventState && e.Info.State == s })
}

func (u *ui) prompt(t *testing.T) session.Prompt {
	t.Helper()
	return u.next(t, "prompt", func(e session.Event) bool { return e.Kind == session.EventPrompt }).Prompt
}

// output is all output received by this view.
func (u *ui) output() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var b bytes.Buffer
	for _, e := range u.events {
		if e.Kind == session.EventOutput {
			b.Write(e.Data)
		}
	}
	return b.String()
}

func (u *ui) waitOutput(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(wait)
	for {
		u.mu.Lock()
		changed := u.changed
		u.mu.Unlock()
		if strings.Contains(u.output(), want) {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("timed out waiting for %q; got %q", want, u.output())
		}
	}
}

func hostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return h, n
}

// remoteShell echoes lines, and runs "sh -c" requests (the key installation)
// in a real sh with HOME=home.
func remoteShell(home string) sshtest.ShellFunc {
	return func(ch ssh.Channel, pty sshtest.Pty, command string, resize <-chan sshtest.Pty) uint32 {
		if !strings.HasPrefix(command, "sh -c ") {
			return sshtest.EchoShell(ch, pty, command, resize)
		}
		cmd := exec.Command("sh", "-c", command)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
		if err := cmd.Run(); err != nil {
			return 1
		}
		return 0
	}
}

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
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

// A desktop user with a tree on disk, a jump host, a tunnel and a new key.
func TestDesktopScenario(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jump := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"gate": "jump-pw"}})
	target := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"deploy": "target-pw"}, Shell: remoteShell(t.TempDir())})
	jh, jp := hostPort(t, jump.Addr)
	th, tp := hostPort(t, target.Addr)

	sessionsFile := filepath.Join(dir, "sessions.yaml")
	cfg := &config.Config{Folders: []*config.Folder{
		{Name: "infra", Sessions: []*config.Session{{Name: "bastion", Host: jh, Defaults: config.Defaults{Port: jp, User: "gate"}}}},
		{Name: "prod", Defaults: config.Defaults{Jump: "infra/bastion", User: "deploy"}, Sessions: []*config.Session{
			{Name: "web", Host: th, Defaults: config.Defaults{Port: tp}},
		}},
	}}
	if err := config.Save(sessionsFile, cfg); err != nil {
		t.Fatal(err)
	}
	defaults := config.DefaultSettings()
	defaults.KnownHosts = filepath.Join(dir, "known_hosts")
	defaults.UseAgent, defaults.Identities, defaults.Keepalive = false, nil, 0

	load := func() session.Spec {
		t.Helper()
		c, err := config.Load(sessionsFile)
		if err != nil {
			t.Fatal(err)
		}
		entry, ok := c.Find("prod/web")
		if !ok {
			t.Fatal("prod/web not found")
		}
		s, err := config.LoadSettingsFrom(filepath.Join(dir, "config.yaml"), true, defaults)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := session.NewSpec(c, entry, s, false)
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}

	m := session.NewManager(session.Options{Secrets: sshclient.NewSecrets()})
	t.Cleanup(m.Shutdown)
	view := newUI()
	id, err := m.Open(load(), view)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ prompt, answer string }{
		{"authenticity of host", "yes"}, {"gate@" + jh, "jump-pw"},
		{"authenticity of host", "yes"}, {"deploy@" + th, "target-pw"},
	} {
		p := view.prompt(t)
		if !strings.Contains(p.Text, step.prompt) {
			t.Fatalf("prompt %q, want %q", p.Text, step.prompt)
		}
		if err := m.Answer(id, p.ID, step.answer); err != nil {
			t.Fatal(err)
		}
	}
	view.state(t, session.StateConnected)
	in, err := m.Info(id)
	if err != nil || in.Name != "prod/web" || in.Route != "gate@"+jh+" → deploy@"+th {
		t.Errorf("Info = %+v, %v", in, err)
	}
	view.waitOutput(t, "welcome xterm-256color 80x24")
	if err := m.Write(id, []byte("hello\r")); err != nil {
		t.Fatal(err)
	}
	view.waitOutput(t, "you said: hello")

	roundTrip := func() {
		t.Helper()
		var addr string
		deadline := time.Now().Add(wait)
		for addr == "" {
			all, err := m.Forwards(id)
			if err != nil || len(all) != 1 {
				t.Fatalf("Forwards = %+v, %v", all, err)
			}
			addr = all[0].Stats.Addr
			if addr == "" {
				if time.Now().After(deadline) {
					t.Fatalf("forward not listening: %+v", all[0])
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		c, err := net.DialTimeout("tcp", addr, wait)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(wait))
		io.WriteString(c, "ping")
		got := make([]byte, 4)
		if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
			t.Fatalf("tunnel: %q %v", got, err)
		}
	}
	if _, err := m.AddForward(id, "L 0:"+echoService(t)); err != nil {
		t.Fatal(err)
	}
	roundTrip()

	keys := filepath.Join(dir, "keys")
	keyPath := sshclient.NewKeyPathIn(keys)
	pk, err := sshclient.GenerateKey(keyPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if added, err := m.InstallKey(id, pk); err != nil || !added {
		t.Fatalf("InstallKey = %v, %v", added, err)
	}
	cfg.FolderAt([]string{"prod"}).Sessions[0].Identity = keyPath
	if err := config.Save(sessionsFile, cfg); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(id); err != nil {
		t.Fatal(err)
	}
	view.state(t, session.StateClosed)

	target.AuthorizedKeys = []ssh.PublicKey{pk.Key} // what sshd reads from authorized_keys
	fresh := load()
	if err := m.Reconnect(id, &fresh); err != nil {
		t.Fatal(err)
	}
	// no prompt: the jump password is remembered and the key is installed
	view.next(t, "connected", func(e session.Event) bool {
		if e.Kind == session.EventPrompt {
			t.Fatalf("asked %q", e.Prompt.Text)
		}
		return e.Kind == session.EventState && e.Info.State == session.StateConnected
	})
	if l := target.LoginList(); len(l) != 2 || l[1] != "deploy/publickey" {
		t.Errorf("target logins = %q", l)
	}
	roundTrip()

	m.Shutdown()
	if len(m.List()) != 0 {
		t.Error("sessions left after Shutdown")
	}
}

// A phone. Absolute paths, no agent, the window comes and goes.
// Uses t.Setenv, so it does not run in parallel.
func TestPhoneScenario(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var agentDials atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			agentDials.Add(1)
			c.Close()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)

	srv := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"me": "phone-pw"}})
	host, port := hostPort(t, srv.Addr)
	defaults := config.DefaultSettings()
	defaults.KnownHosts = filepath.Join(dir, "files", "known_hosts")
	defaults.UseAgent, defaults.Identities, defaults.Keepalive = false, nil, 0
	s, err := config.LoadSettingsFrom(filepath.Join(dir, "files", "config.yaml"), true, defaults)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var live []int
	liveNow := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), live...)
	}
	m := session.NewManager(session.Options{OnLive: func(n int) { mu.Lock(); live = append(live, n); mu.Unlock() }})
	t.Cleanup(m.Shutdown)

	poll := func(what string, cond func(session.Info) bool, id session.ID) session.Info {
		t.Helper()
		deadline := time.Now().Add(wait)
		for {
			in, err := m.Info(id)
			if err != nil {
				t.Fatal(err)
			}
			if cond(in) {
				return in
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %+v", what, in)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	attach := func(id session.ID) *ui {
		t.Helper()
		u := newUI()
		if err := m.Attach(id, u); err != nil {
			t.Fatal(err)
		}
		return u
	}

	id, err := m.Open(session.Spec{Kind: session.KindShell, Name: "phone", Settings: s,
		Hops: []sshclient.Hop{{Name: "box", Host: host, Port: port, User: "me"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	poll("a prompt", func(in session.Info) bool { return in.Prompt != nil }, id)

	view := attach(id)
	for _, answer := range []string{"yes", "phone-pw"} {
		if err := m.Answer(id, view.prompt(t).ID, answer); err != nil {
			t.Fatal(err)
		}
	}
	view.waitOutput(t, "welcome")
	if err := m.Write(id, []byte("before\r")); err != nil {
		t.Fatal(err)
	}
	view.waitOutput(t, "you said: before\r\n$ ")

	// screen off: the session goes on without a window
	if err := m.Detach(id); err != nil {
		t.Fatal(err)
	}
	seen := view.output()
	if err := m.Write(id, []byte("away\r")); err != nil {
		t.Fatal(err)
	}
	const tail = "you said: away\r\n$ "
	// the server echoes "away", then answers with a line and a new prompt
	want := uint64(len(seen) + len("away") + len("\r\n"+tail))
	poll("the output produced while detached", func(in session.Info) bool { return in.Offset >= want }, id)

	back := attach(id)
	back.waitOutput(t, tail)
	if got := back.output(); !strings.HasPrefix(got, seen) || !reflect.DeepEqual(liveNow(), []int{1}) {
		t.Errorf("replay %q does not continue %q; OnLive %v", got, seen, liveNow())
	}

	// the last session ends with no window attached
	if err := m.Detach(id); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(id, []byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	poll("closed", func(in session.Info) bool { return in.State == session.StateClosed && len(liveNow()) == 2 }, id)
	if got := liveNow(); !reflect.DeepEqual(got, []int{1, 0}) {
		t.Errorf("OnLive = %v", got)
	}
	final := attach(id)
	final.waitOutput(t, "bye")
	if n := agentDials.Load(); n != 0 {
		t.Errorf("ssh-agent contacted %d times", n)
	}
}
