package localshell

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Resize is synchronised with closing the
// pty, and Close does not read the process state that Wait writes.

func start(t *testing.T, command string, out io.Writer) *Shell {
	t.Helper()
	if !Supported() {
		t.Skip("no pty here")
	}
	sh, err := Start(command, "", 80, 24, out)
	if err != nil {
		t.Fatal(err)
	}
	return sh
}

func waitShell(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not return")
		return nil
	}
}

func background(sh *Shell) <-chan error {
	done := make(chan error, 1)
	go func() { done <- sh.Wait() }()
	return done
}

func TestResizeAfterWait(t *testing.T) {
	t.Parallel()
	sh := start(t, "exit 0", io.Discard)
	if err := sh.Wait(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := sh.Resize(100, 30); err != os.ErrClosed {
			t.Errorf("Resize after Wait = %v, want os.ErrClosed", err)
		}
		if err := sh.Close(); err != nil {
			t.Errorf("Close after Wait = %v", err)
		}
	}
}

func TestResizeAfterClose(t *testing.T) {
	t.Parallel()
	sh := start(t, "exec sleep 30", io.Discard)
	if err := sh.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sh.Resize(100, 30); err != os.ErrClosed {
		t.Errorf("Resize after Close = %v, want os.ErrClosed", err)
	}
	var exit *exec.ExitError
	if err := waitShell(t, background(sh)); !errors.As(err, &exit) {
		t.Errorf("Wait = %v", err)
	}
}

func TestResizeRacingWithExit(t *testing.T) {
	t.Parallel()
	for round := range 30 {
		sh := start(t, "exit 0", io.Discard)
		done := background(sh)
		closed := false
		deadline := time.Now().Add(10 * time.Second)
		for running := true; running; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("round %d: Wait = %v", round, err)
				}
				running = false // one more Resize, now certainly after the close
			default:
				if time.Now().After(deadline) {
					t.Fatal("Wait did not return")
				}
			}
			switch err := sh.Resize(80+round, 24); {
			case err == os.ErrClosed:
				closed = true
			case err != nil:
				t.Fatalf("round %d: Resize = %v", round, err)
			case closed:
				t.Fatalf("round %d: Resize succeeded after os.ErrClosed", round)
			}
			runtime.Gosched()
		}
		if !closed {
			t.Fatalf("round %d: Resize after Wait did not return os.ErrClosed", round)
		}
	}
}

// A program that ignores the hang-up is killed two seconds after Close.
func TestCloseKillsAfterIgnoredHangUp(t *testing.T) {
	t.Parallel()
	var out buffer
	// "ready" tells that the trap is in place
	sh := start(t, "trap '' HUP; echo ready; exec sleep 30", &out)
	done := background(sh)
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(out.String(), "ready"); {
		if time.Now().After(deadline) {
			t.Fatalf("no output: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	began := time.Now()
	if err := sh.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("Close blocked for %v", took)
	}
	err := waitShell(t, done)
	if took := time.Since(began); took < 1500*time.Millisecond || took > 4*time.Second {
		t.Errorf("Wait returned %v after Close, want about 2 s (%v)", took, err)
	}
}
