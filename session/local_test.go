package session_test

import (
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/holdemlab/sshdeck-core/localshell"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
)

func localSpec(t *testing.T, command string) session.Spec {
	t.Helper()
	if !localshell.Supported() {
		t.Skip("no pty here")
	}
	return session.Spec{Kind: session.KindLocal, Name: "local", Command: command, Settings: settings(t)}
}

// A command in a pty, resized, with its exit status.
func TestLocalShell(t *testing.T) {
	t.Parallel()
	command := `read line; stty size; echo "term=$TERM"; exit 4`
	spec := localSpec(t, command)
	spec.Settings.KnownHosts = "" // not needed without SSH
	spec.Settings.Term = "xterm-test"
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	rec.state(t, 0, session.StateConnected)
	if in := info(t, m, id); in.Route != "local: "+command || in.Kind != session.KindLocal {
		t.Errorf("Info = %+v", in)
	}
	if err := m.Resize(id, 100, 30); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(id, []byte("go\r")); err != nil {
		t.Fatal(err)
	}
	e, _ := rec.state(t, 0, session.StateClosed)
	if e.Info.Reason != "the shell exited with status 4" {
		t.Errorf("reason = %q", e.Info.Reason)
	}
	if out := string(rec.output(0)); !strings.Contains(out, "30 100") || !strings.Contains(out, "term=xterm-test") {
		t.Errorf("output = %q", out)
	}
}

func TestLocalExitAndReconnect(t *testing.T) {
	t.Parallel()
	for name, command := range map[string]string{"exit 0": "stty size", "killed by a signal": "stty size; kill -TERM $$"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			spec := localSpec(t, command)
			m := newManager(t, session.Options{})
			rec := newRecorder(t)
			id := open(t, m, spec, rec)
			e, i := rec.state(t, 0, session.StateClosed)
			if e.Info.Reason != "" || !strings.Contains(string(rec.output(0)), "24 80") {
				t.Errorf("reason %q, output %q", e.Info.Reason, rec.output(0))
			}
			if err := m.Reconnect(id, nil); err != nil {
				t.Fatal(err)
			}
			_, j := rec.state(t, i+1, session.StateClosed)
			if j <= i || !strings.Contains(string(rec.output(i)), "24 80") {
				t.Errorf("after Reconnect: %q", rec.output(i))
			}
		})
	}
}

func TestLocalUnsupportedMethods(t *testing.T) {
	t.Parallel()
	spec := localSpec(t, "read x")
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	rec.state(t, 0, session.StateConnected)
	_, ferr := m.Forwards(id)
	_, aerr := m.AddForward(id, "D 0")
	_, ierr := m.InstallKey(id, sshclient.PublicKey{})
	for name, err := range map[string]error{
		"Forwards":      ferr,
		"AddForward":    aerr,
		"ToggleForward": m.ToggleForward(id, parseForward("D 0")),
		"RemoveForward": m.RemoveForward(id, parseForward("D 0")),
		"InstallKey":    ierr,
	} {
		if !errors.Is(err, session.ErrUnsupported) {
			t.Errorf("%s = %v", name, err)
		}
	}
	if err := m.Write(id, []byte("done\r")); err != nil {
		t.Fatal(err)
	}
	rec.state(t, 0, session.StateClosed)
}

// Uses t.Setenv, so it does not run in parallel.
func TestLocalLoginShellFromEnvironment(t *testing.T) {
	spec := localSpec(t, "")
	t.Setenv("SHELL", "/nonexistent/sshdeck-shell")
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	open(t, m, spec, rec)
	e, _ := rec.state(t, 0, session.StateClosed)
	if e.Info.Route != "local: sshdeck-shell" || !strings.Contains(e.Info.Reason, "/nonexistent/sshdeck-shell") {
		t.Errorf("route %q, reason %q", e.Info.Route, e.Info.Reason)
	}
}

func TestLocalClose(t *testing.T) {
	t.Parallel()
	spec := localSpec(t, "echo ready; exec sleep 30")
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	rec.waitOutput(t, 0, "ready")
	if err := within(t, closeBound, "Close", func() error { return m.Close(id) }); err != nil {
		t.Fatal(err)
	}
	if in := info(t, m, id); in.State != session.StateClosed || in.Reason != "" {
		t.Errorf("Info = %+v", in)
	}
}

// Addendum 1: Resize while the local program exits is nil or os.ErrClosed, and
// the session still ends cleanly.
func TestLocalResizeDuringExit(t *testing.T) {
	t.Parallel()
	spec := localSpec(t, "sleep 0.01")
	m := newManager(t, session.Options{})
	id := open(t, m, spec, nil)
	for round := range 20 {
		if round > 0 {
			if err := m.Reconnect(id, nil); err != nil {
				t.Fatal(err)
			}
		}
		deadline := time.Now().Add(wait)
		for info(t, m, id).State != session.StateClosed {
			if err := m.Resize(id, 80+round, 24); err != nil && !errors.Is(err, os.ErrClosed) {
				t.Fatalf("round %d: Resize = %v", round, err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d: the session did not close", round)
			}
			runtime.Gosched()
		}
		if in := info(t, m, id); in.Reason != "" {
			t.Fatalf("round %d: reason %q", round, in.Reason)
		}
	}
}
