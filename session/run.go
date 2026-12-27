package session

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/holdemlab/sshdeck-core/i18n"
	"github.com/holdemlab/sshdeck-core/localshell"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

const (
	// hangUpGrace is how long a canceled attempt may take to close its
	// connection itself before it is closed under its feet.
	hangUpGrace = time.Second
	// closeGrace is how long Close waits for a canceled attempt before it
	// declares the session closed anyway.
	closeGrace = 2 * time.Second
	// stopGrace bounds each of the two waits of stopForwards.
	stopGrace = 500 * time.Millisecond
)

// shell is the far end of a session: an SSH shell or a local one.
type shell interface {
	Write(p []byte) (int, error)
	Resize(width, height int) error
}

// attempt is one connection of a session, from dialing until it is closed.
// It is the sshclient.Prompter and the output writer of that connection.
type attempt struct {
	s      *sess
	spec   Spec
	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{} // closed once the state is connected: output may flow
	done   chan struct{} // closed once the session is closed again
	once   sync.Once     // finish

	// Locks of this connection, held while writing to the far end.
	input  chan struct{} // Write, in call order
	sizing chan struct{} // Resize, in call order

	stopped sync.Once     // stopForwards
	client  tunnel.Client // for forwards, set while connected; guarded by s.mu

	askMu sync.Mutex // one prompt at a time
	outMu sync.Mutex // keeps one Write contiguous (stdout and stderr)
}

// start begins a new attempt. s.mu is held.
func (s *sess) start() {
	ctx, cancel := context.WithCancel(context.Background())
	a := &attempt{s: s, spec: s.spec, ctx: ctx, cancel: cancel,
		ready: make(chan struct{}), done: make(chan struct{}),
		input: make(chan struct{}, 1), sizing: make(chan struct{}, 1)}
	s.att = a
	s.state, s.reason = StateConnecting, ""
	s.pushState()
	s.m.countLive(1)
	// release a writer blocked by a slow observer
	context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	go func() {
		var err error
		if s.kind == KindLocal {
			err = a.runLocal()
		} else {
			err = a.runSSH()
		}
		s.finish(a, a.reason(err))
	}()
}

// lock takes one of the attempt's locks. It reports false, without the lock,
// once the attempt is canceled.
func (a *attempt) lock(l chan struct{}) bool {
	select {
	case l <- struct{}{}:
	case <-a.ctx.Done():
		return false
	}
	if a.ctx.Err() != nil {
		<-l
		return false
	}
	return true
}

// reason says why the attempt ended, "" for a clean end or a canceled one.
func (a *attempt) reason(err error) string {
	if err == nil || a.ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, sshclient.ErrCanceled) {
		return ""
	}
	return err.Error()
}

// finish makes the session closed. It is called by the attempt itself, or by
// close when the attempt does not return in time.
func (s *sess) finish(a *attempt, reason string) {
	a.once.Do(func() {
		a.cancel()
		s.stopForwards(a)
		s.mu.Lock()
		s.state, s.reason = StateClosed, reason
		s.shell, s.conn, s.prompt = nil, nil, nil
		s.pushState()
		s.m.countLive(-1)
		s.mu.Unlock()
		close(a.done)
	})
}

// close cancels the current attempt and waits until the session is closed.
func (s *sess) close() {
	s.mu.Lock()
	a := s.att
	s.mu.Unlock()
	a.cancel()
	select {
	case <-a.done:
	case <-time.After(closeGrace):
		s.finish(a, "")
		<-a.done
	}
}

// connected publishes the shell (nil for tunnels only) and lets the output
// flow. It reports false if the attempt was canceled meanwhile.
func (a *attempt) connected(sh shell, conn *sshclient.Conn) bool {
	s := a.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ctx.Err() != nil {
		return false
	}
	s.state, s.shell, s.conn = StateConnected, sh, conn
	s.pushState()
	close(a.ready)
	return true
}

// size is the terminal size to start a shell with.
func (a *attempt) size() (cols, rows int) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	return a.s.cols, a.s.rows
}

// catchUp applies a Resize that happened while the shell was starting.
func (a *attempt) catchUp(sh shell, cols, rows int) {
	if !a.lock(a.sizing) {
		return
	}
	defer func() { <-a.sizing }()
	if c, r := a.size(); c != cols || r != rows {
		_ = sh.Resize(c, r) // a failure shows up as the shell ending
	}
}

func (a *attempt) runSSH() error {
	s, settings := a.s, a.spec.Settings
	var secrets *sshclient.Secrets
	if settings.RememberPasswords {
		secrets = s.m.secrets
	}
	conn, err := sshclient.DialWith(a.ctx, a.spec.Hops, settings, a, secrets)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Whatever blocks on the connection is released if a canceled attempt
	// does not get to close it.
	context.AfterFunc(a.ctx, func() {
		select {
		case <-a.done:
		case <-time.After(hangUpGrace):
			_ = conn.Close()
		}
	})
	defer s.stopForwards(a) // before the connection goes
	s.startForwards(a, conn.Client)

	done := make(chan error, 1)
	if s.kind == KindTunnelOnly {
		if !a.connected(nil, conn) {
			return a.ctx.Err()
		}
		go func() { done <- conn.Client.Wait() }()
		select {
		case <-done:
			return errors.New(i18n.T("connection lost"))
		case <-a.ctx.Done():
			return a.ctx.Err()
		}
	}

	cols, rows := a.size()
	sh, err := conn.StartShell(settings.Term, cols, rows, a.spec.Command, a)
	if err != nil {
		return err
	}
	// the forwards first: closing the shell can block on a dead network
	defer func() {
		s.stopForwards(a)
		_ = sh.Close()
	}()
	if !a.connected(sh, conn) {
		return a.ctx.Err()
	}
	a.catchUp(sh, cols, rows)

	go func() { done <- sh.Wait() }() // returns after all output was written
	select {
	case err = <-done:
	case <-a.ctx.Done():
		return a.ctx.Err()
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		if exit.ExitStatus() != 0 {
			return errors.New(i18n.T("remote exited with status %d", exit.ExitStatus()))
		}
		return nil
	}
	var missing *ssh.ExitMissingError
	if errors.As(err, &missing) || errors.Is(err, io.EOF) {
		return errors.New(i18n.T("connection lost"))
	}
	return err
}

func (a *attempt) runLocal() error {
	cols, rows := a.size()
	sh, err := localshell.Start(a.spec.Command, a.spec.Settings.Term, cols, rows, a)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- sh.Wait() }()
	if !a.connected(sh, nil) {
		_ = sh.Close()
		<-done
		return a.ctx.Err()
	}
	a.catchUp(sh, cols, rows)
	select {
	case err = <-done:
	case <-a.ctx.Done():
		// Only here: Close after the exit would signal a reaped process.
		_ = sh.Close()
		<-done
		return a.ctx.Err()
	}
	// localshell stops waiting for a slow reader after 500 ms: let a blocked
	// Write finish, so that the closed state follows all it accepted.
	a.outMu.Lock()
	defer a.outMu.Unlock()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code := exit.ExitCode(); code > 0 {
			return errors.New(i18n.T("the shell exited with status %d", code))
		}
		return nil // killed by a signal, e.g. after a hang-up
	}
	return err
}
