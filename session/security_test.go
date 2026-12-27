package session_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/sshtest"
)

// known_hosts is the caller's file, private to the user.
func TestKnownHostsAtTheCallersPath(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	srv, spec := passwordServer(t)
	spec.Settings.KnownHosts = filepath.Join(t.TempDir(), "app", "data", "hosts")
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	answerPrompts(t, m, id, rec, 0, "yes", password)
	rec.state(t, 0, session.StateConnected)
	for p, mode := range map[string]os.FileMode{spec.Settings.KnownHosts: 0o600, filepath.Dir(spec.Settings.KnownHosts): 0o700} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v; want %v", p, st, err, mode)
		}
	}
	data, _ := os.ReadFile(spec.Settings.KnownHosts)
	if !strings.Contains(string(data), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(srv.HostKey)))) {
		t.Errorf("known_hosts = %q", data)
	}
}

func TestChangedHostKeyIsRefusedWithoutAPrompt(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	srv, spec := passwordServer(t)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := ssh.NewPublicKey(pub)
	trust(t, spec.Settings.KnownHosts, srv.Addr, other)
	rec := newRecorder(t)
	open(t, m, spec, rec)
	e, _ := rec.state(t, 0, session.StateClosed)
	if !strings.Contains(e.Info.Reason, "HAS CHANGED") {
		t.Errorf("reason = %q", e.Info.Reason)
	}
	for _, e := range rec.all() {
		if e.Kind == session.EventPrompt {
			t.Errorf("prompted: %q", e.Prompt.Text)
		}
	}
	if len(srv.LoginList()) != 0 {
		t.Error("logged in")
	}
}

func TestRejectedHostIsNotRecorded(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	srv, spec := passwordServer(t)
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	answerPrompts(t, m, id, rec, 0, "no")
	e, _ := rec.state(t, 0, session.StateClosed)
	if !strings.Contains(e.Info.Reason, "host key verification failed") {
		t.Errorf("reason = %q", e.Info.Reason)
	}
	if data, _ := os.ReadFile(spec.Settings.KnownHosts); len(data) != 0 {
		t.Errorf("known_hosts = %q", data)
	}
	if len(srv.LoginList()) != 0 {
		t.Error("logged in")
	}
}

// Prompt answers never appear in an event, a reason or a snapshot.
func TestSecretsDoNotLeak(t *testing.T) {
	t.Parallel()
	const phrase, wrong = "pass-phrase-Qx81", "wrong-answer-Zt53"
	m := newManager(t, session.Options{})
	keyPath, pub := writeKey(t, phrase)

	// wrong passphrase, right one, then a server that refuses the key
	ok := sshtest.Start(t, &sshtest.Server{AuthorizedKeys: []ssh.PublicKey{pub}})
	keySpec := session.Spec{Kind: session.KindShell, Settings: settings(t)}
	h := hopAt(t, ok.Addr, "u")
	h.Identity = keyPath
	keySpec.Hops = append(keySpec.Hops, h)
	keyRec := newRecorder(t)
	keyID := open(t, m, keySpec, keyRec)
	answerPrompts(t, m, keyID, keyRec, 0, "yes", wrong, phrase)
	keyRec.waitOutput(t, 0, "welcome")

	// wrong password until the client gives up
	_, pwSpec := passwordServer(t)
	pwRec := newRecorder(t)
	pwID := open(t, m, pwSpec, pwRec)
	from := answerPrompts(t, m, pwID, pwRec, 0, "yes")
	for {
		e, i := pwRec.find(t, from, "another prompt or the end", func(e session.Event) bool {
			return e.Kind == session.EventPrompt || e.Kind == session.EventState && e.Info.State == session.StateClosed
		})
		if e.Kind != session.EventPrompt {
			if e.Info.Reason == "" {
				t.Error("a failed authentication has no reason")
			}
			break
		}
		from = i + 1
		if err := m.Answer(pwID, e.Prompt.ID, wrong); err != nil {
			t.Fatal(err)
		}
	}

	// and a password that is accepted
	_, good := passwordServer(t)
	goodRec := newRecorder(t)
	answerPrompts(t, m, open(t, m, good, goodRec), goodRec, 0, "yes", password)
	goodRec.waitOutput(t, 0, "welcome")

	var all strings.Builder
	for _, e := range append(append(keyRec.all(), pwRec.all()...), goodRec.all()...) {
		fmt.Fprintf(&all, "%+v %s\n", e, e.Data)
		if e.Info.Prompt != nil {
			fmt.Fprintf(&all, "%+v\n", *e.Info.Prompt)
		}
	}
	fmt.Fprintf(&all, "%+v\n", m.List())
	for _, secret := range []string{phrase, wrong, password} {
		if strings.Contains(all.String(), secret) {
			t.Errorf("%q appears in the events", secret)
		}
	}
}

// Uses t.Setenv, so it does not run in parallel.
func TestAgentUntouchedWhenDisabled(t *testing.T) {
	dials := agentTrap(t)
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	open(t, m, keyedServer(t).spec(t, "status:0"), rec)
	rec.state(t, 0, session.StateClosed)
	if n := dials.Load(); n != 0 {
		t.Errorf("the agent socket was contacted %d times", n)
	}
}

// agentTrap points SSH_AUTH_SOCK at a socket that only counts connections.
func agentTrap(t *testing.T) *atomic.Int32 {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "a") // short: macOS allows 103 bytes
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	t.Setenv("SSH_AUTH_SOCK", sock)
	dials := &atomic.Int32{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			c.Close()
		}
	}()
	return dials
}

// Agent keys, encrypted keys, one-time codes and two hops through Manager.
func TestAuthenticationMethods(t *testing.T) {
	t.Run("agent", func(t *testing.T) {
		keyPath, pub := writeKey(t, "")
		serveAgent(t, keyPath)
		m := newManager(t, session.Options{})
		srv := sshtest.Start(t, &sshtest.Server{AuthorizedKeys: []ssh.PublicKey{pub}})
		s := settings(t)
		s.UseAgent = true
		trust(t, s.KnownHosts, srv.Addr, srv.HostKey)
		rec := newRecorder(t)
		open(t, m, specFor(t, s, srv.Addr, "u"), rec)
		rec.waitOutput(t, 0, "welcome")
		if l := srv.LoginList(); len(l) != 1 || l[0] != "u/publickey" {
			t.Errorf("logins = %q", l)
		}
	})
	t.Run("keyboard-interactive with a code", func(t *testing.T) {
		m := newManager(t, session.Options{})
		srv := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"u": password}, KeyboardInteractive: true, OTP: "123456"})
		rec := newRecorder(t)
		id := open(t, m, specFor(t, settings(t), srv.Addr, "u"), rec)
		answerPrompts(t, m, id, rec, 0, "yes", password, "123456")
		rec.waitOutput(t, 0, "welcome")
		if l := srv.LoginList(); len(l) != 1 || l[0] != "u/keyboard-interactive" {
			t.Errorf("logins = %q", l)
		}
	})
	t.Run("two hops", func(t *testing.T) {
		m := newManager(t, session.Options{})
		jump := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"j": "jp"}})
		target := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"t": "tp"}})
		spec := specFor(t, settings(t), jump.Addr, "j")
		spec.Hops = append(spec.Hops, hopAt(t, target.Addr, "t"))
		rec := newRecorder(t)
		id := open(t, m, spec, rec)
		answerPrompts(t, m, id, rec, 0, "yes", "jp", "yes", "tp")
		rec.waitOutput(t, 0, "welcome")
		if in := info(t, m, id); in.Route != "j@127.0.0.1 → t@127.0.0.1" {
			t.Errorf("route = %q", in.Route)
		}
		if l := target.LoginList(); len(l) != 1 || l[0] != "t/password" {
			t.Errorf("target logins = %q", l)
		}
	})
}

func specFor(t *testing.T, s config.Settings, addr, user string) session.Spec {
	t.Helper()
	return session.Spec{Kind: session.KindShell, Settings: s, Hops: []sshclient.Hop{hopAt(t, addr, user)}}
}

// serveAgent runs an ssh-agent holding the key file and points the test at it.
func serveAgent(t *testing.T, keyPath string) {
	t.Helper()
	data, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := ssh.ParseRawPrivateKey(data)
	if err != nil {
		t.Fatal(err)
	}
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "a") // short: macOS allows 103 bytes
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	t.Setenv("SSH_AUTH_SOCK", sock)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { agent.ServeAgent(keyring, c); c.Close() }()
		}
	}()
}
