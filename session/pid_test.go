package session_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/holdemlab/sshdeck-core/session"
)

// printedPid waits for "pid=N." in the output of the session.
func printedPid(t *testing.T, r *recorder, from int) (pid int) {
	t.Helper()
	r.waitOutput(t, from, ".\r\n")
	_, rest, _ := strings.Cut(string(r.output(from)), "pid=")
	if _, err := fmt.Sscanf(rest, "%d.", &pid); err != nil || pid <= 1 {
		t.Fatalf("no pid in %q: %v", r.output(from), err)
	}
	return pid
}

// Info.PID is the process of a local shell or of a command beside one, while
// it runs.
func TestPIDOfLocalSessions(t *testing.T) {
	t.Parallel()
	if f := reflect.TypeFor[session.Info](); f.Field(f.NumField()-1).Name != "PID" {
		t.Error("PID is not the last field of Info")
	}
	const command = "echo pid=$$.; read x"
	m := newManager(t, session.Options{})
	rec := newRecorder(t)
	id := open(t, m, localSpec(t, command), rec)
	check := func(what string, r *recorder, from int, id session.ID) int {
		t.Helper()
		pid := printedPid(t, r, from)
		connected, _ := r.state(t, from, session.StateConnected)
		if got := info(t, m, id); got.PID != pid || connected.Info.PID != pid {
			t.Errorf("%s: PID %d, in the event %d, want %d", what, got.PID, connected.Info.PID, pid)
		}
		return pid
	}
	ended := func(what string, r *recorder, from int, id session.ID) {
		t.Helper()
		e, _ := r.state(t, from, session.StateClosed)
		if got := info(t, m, id); got.PID != 0 || e.Info.PID != 0 {
			t.Errorf("%s: PID %d, in the event %d, want 0", what, got.PID, e.Info.PID)
		}
	}
	pid := check("local", rec, 0, id)
	if first := rec.all()[0]; first.Info.State != session.StateConnecting || first.Info.PID != 0 {
		t.Errorf("first event = %+v", first.Info)
	}

	side := newRecorder(t)
	beside := beside(t, m, id, command, side)
	if other := check("beside", side, 0, beside); other == pid {
		t.Errorf("the command has the PID %d of the shell", pid)
	}
	if err := m.Close(beside); err != nil {
		t.Fatal(err)
	}
	ended("beside, closed", side, 0, beside)

	if err := m.Write(id, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	ended("local, exited", rec, 0, id)
	from := rec.len()
	if err := m.Reconnect(id, nil); err != nil {
		t.Fatal(err)
	}
	check("reconnected", rec, from, id)
}

func TestPIDOfSSHSessionsIsZero(t *testing.T) {
	t.Parallel()
	m, id, _ := connected(t)
	side := besideUp(t, m, id, "cat", nil)
	for _, i := range m.List() {
		if i.PID != 0 {
			t.Errorf("session %d: PID %d", i.ID, i.PID)
		}
	}
	if len(m.List()) != 2 || side == id {
		t.Errorf("List = %+v", m.List())
	}
}
