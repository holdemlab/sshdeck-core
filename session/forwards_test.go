package session_test

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

// socksEcho reaches the echo service through a SOCKS5 listener.
func socksEcho(t *testing.T, proxy, dest, msg string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, wait)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(wait))
	c.Write([]byte{5, 1, 0})
	resp := make([]byte, 2)
	if _, err := io.ReadFull(c, resp); err != nil || resp[1] != 0 {
		t.Fatalf("SOCKS greeting: %v %v", resp, err)
	}
	_, ps, _ := net.SplitHostPort(dest)
	port, _ := strconv.Atoi(ps)
	c.Write(binary.BigEndian.AppendUint16([]byte{5, 1, 0, 1, 127, 0, 0, 1}, uint16(port)))
	reply := make([]byte, 10)
	if _, err := io.ReadFull(c, reply); err != nil || reply[1] != 0 {
		t.Fatalf("SOCKS connect: %v %v", reply, err)
	}
	expectEcho(t, c, msg)
}

func refused(t *testing.T, addr string) {
	t.Helper()
	eventually(t, "port "+addr+" to close", func() bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return true
		}
		c.Close()
		return false
	})
}

// L, R and D start on connect, stop on close and return after Reconnect.
func TestForwardLifecycle(t *testing.T) {
	t.Parallel()
	for name, kind := range map[string]session.Kind{"shell": session.KindShell, "tunnel only": session.KindTunnelOnly} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newManager(t, session.Options{})
			svc := echoService(t)
			spec := keyedServer(t).spec(t, "")
			spec.Kind = kind
			spec.Forwards = []string{"L 0:" + svc, "R 0:" + svc, "D 0"}
			rec := newRecorder(t)
			id := open(t, m, spec, rec)
			rec.state(t, 0, session.StateConnected)

			check := func() []session.Forward {
				t.Helper()
				if kind == session.KindTunnelOnly {
					// connected only after the forwards were started
					for _, f := range forwards(t, m, id) {
						if f.Stats.State != tunnel.Listening {
							t.Errorf("%s not listening when connected: %+v", f.Spec, f.Stats)
						}
					}
				}
				var all []session.Forward
				for i := range 3 {
					all = append(all, waitForward(t, m, id, i, tunnel.Listening))
				}
				dialEcho(t, all[0].Stats.Addr, "local")
				_, port, _ := net.SplitHostPort(all[1].Stats.Addr)
				dialEcho(t, "127.0.0.1:"+port, "remote")
				socksEcho(t, all[2].Stats.Addr, svc, "dynamic")
				return all
			}
			all := check()
			for i, want := range spec.Forwards {
				if all[i].Spec.String() != want || !all[i].Wanted {
					t.Errorf("forward %d = %+v, want %q in creation order", i, all[i], want)
				}
				rec.find(t, 0, "event of forward "+want, func(e session.Event) bool {
					return e.Kind == session.EventForward && e.Spec == all[i].Spec && !e.Failed && e.Text != ""
				})
			}

			if err := m.Close(id); err != nil {
				t.Fatal(err)
			}
			for _, f := range forwards(t, m, id) {
				if f.Stats.State == tunnel.Listening || !f.Wanted {
					t.Errorf("after Close: %+v", f)
				}
			}
			refused(t, all[0].Stats.Addr)
			refused(t, all[2].Stats.Addr)

			if err := m.Reconnect(id, nil); err != nil {
				t.Fatal(err)
			}
			waitState(t, m, id, session.StateConnected)
			check()
		})
	}
}

func connectedShell(t *testing.T, m *session.Manager) session.ID {
	t.Helper()
	id := open(t, m, keyedServer(t).spec(t, "hold"), nil)
	waitState(t, m, id, session.StateConnected)
	return id
}

func TestAddToggleRemove(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	id := connectedShell(t, m)
	svc := echoService(t)

	sp, err := m.AddForward(id, "L 0:"+svc)
	if err != nil || sp != parseForward("L 0:"+svc) {
		t.Fatalf("AddForward = %v, %v", sp, err)
	}
	f := forwards(t, m, id)[0]
	if f.Stats.State != tunnel.Listening || !f.Wanted {
		t.Fatalf("not started by AddForward: %+v", f)
	}
	dialEcho(t, f.Stats.Addr, "added")

	if dup, err := m.AddForward(id, "0:"+svc); !errors.Is(err, session.ErrForwardExists) || dup != sp {
		t.Errorf("duplicate = %v, %v", dup, err)
	}
	if _, err := m.AddForward(id, "L 8080"); !errors.Is(err, session.ErrInvalidSpec) {
		t.Errorf("bad spec: %v", err)
	}
	unknown := parseForward("D 1")
	if err := m.ToggleForward(id, unknown); !errors.Is(err, session.ErrNoForward) {
		t.Errorf("toggle unknown: %v", err)
	}
	if err := m.RemoveForward(id, unknown); !errors.Is(err, session.ErrNoForward) {
		t.Errorf("remove unknown: %v", err)
	}

	if err := m.ToggleForward(id, sp); err != nil {
		t.Fatal(err)
	}
	if g := forwards(t, m, id)[0]; g.Wanted || g.Stats.State == tunnel.Listening {
		t.Errorf("toggled off: %+v", g)
	}
	refused(t, f.Stats.Addr)
	if err := m.ToggleForward(id, sp); err != nil {
		t.Fatal(err)
	}
	g := forwards(t, m, id)[0]
	if !g.Wanted || g.Stats.State != tunnel.Listening {
		t.Fatalf("toggled on: %+v", g)
	}
	dialEcho(t, g.Stats.Addr, "again")

	second, err := m.AddForward(id, "D 0")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveForward(id, sp); err != nil {
		t.Fatal(err)
	}
	refused(t, g.Stats.Addr)
	if all := forwards(t, m, id); len(all) != 1 || all[0].Spec != second {
		t.Errorf("after remove: %+v", all)
	}
	if err := m.RemoveForward(id, sp); !errors.Is(err, session.ErrNoForward) {
		t.Errorf("remove twice: %v", err)
	}
}

func TestFailedForwardStaysListed(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busy := "L " + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port) + ":localhost:1"

	// a forward of the spec that cannot start does not fail the session
	spec := keyedServer(t).spec(t, "")
	spec.Kind = session.KindTunnelOnly
	spec.Forwards = []string{busy}
	rec := newRecorder(t)
	id := open(t, m, spec, rec)
	rec.state(t, 0, session.StateConnected)
	f := waitForward(t, m, id, 0, tunnel.Failed)
	if !f.Wanted || f.Stats.Err == nil {
		t.Errorf("forward = %+v", f)
	}
	rec.find(t, 0, "failed forward event", func(e session.Event) bool {
		return e.Kind == session.EventForward && e.Failed && e.Spec == f.Spec && e.Text != ""
	})
	if err := m.ToggleForward(id, f.Spec); err == nil {
		t.Error("toggle of a forward on a busy port: no error")
	}

	other := connectedShell(t, m)
	sp, err := m.AddForward(other, busy)
	if err == nil || sp != parseForward(busy) {
		t.Fatalf("AddForward = %v, %v", sp, err)
	}
	if g := forwards(t, m, other)[0]; g.Stats.State != tunnel.Failed || !g.Wanted {
		t.Errorf("forward = %+v", g)
	}
	ln.Close()
	// The port can stay bound for a few milliseconds after Close: a child that
	// a parallel test is starting holds the descriptor until it execs.
	eventually(t, "the freed port to be usable", func() bool { return m.ToggleForward(other, sp) == nil })
	if g := forwards(t, m, other)[0]; g.Stats.State != tunnel.Listening {
		t.Errorf("after the port was freed: %+v", g)
	}
}

// Forwards can be edited while closed; only wanted ones start on reconnect.
func TestForwardsWhileClosed(t *testing.T) {
	t.Parallel()
	m := newManager(t, session.Options{})
	spec := keyedServer(t).spec(t, "")
	spec.Forwards = []string{"D 0"}
	id := open(t, m, spec, nil)
	waitState(t, m, id, session.StateConnected)
	d := waitForward(t, m, id, 0, tunnel.Listening)
	if err := m.ToggleForward(id, d.Spec); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(id); err != nil {
		t.Fatal(err)
	}

	added, err := m.AddForward(id, "L 0:localhost:1")
	if err != nil {
		t.Fatal(err)
	}
	if f := forwards(t, m, id); len(f) != 2 || f[0].Wanted || !f[1].Wanted || f[1].Stats.State != tunnel.Off {
		t.Fatalf("forwards while closed = %+v", f)
	}
	// not listening, so a toggle means "wanted"
	for range 2 {
		if err := m.ToggleForward(id, added); err != nil {
			t.Fatal(err)
		}
		if f := forwards(t, m, id)[1]; !f.Wanted || f.Stats.State != tunnel.Off {
			t.Errorf("toggle while closed: %+v", f)
		}
	}
	if err := m.Reconnect(id, nil); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, session.StateConnected)
	waitForward(t, m, id, 1, tunnel.Listening)
	if f := forwards(t, m, id)[0]; f.Wanted || f.Stats.State == tunnel.Listening {
		t.Errorf("a switched-off forward started: %+v", f)
	}
}
