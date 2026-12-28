package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

// Beside is a command in a terminal of its own beside another session, for
// OpenBeside. Set the fields by name: more may be added.
type Beside struct {
	Name    string // label of the new session, as in Spec; not interpreted
	Command string // interpreted by a shell; must not be blank
	Cols    int    // initial size; a value < 1 means 80
	Rows    int    // initial size; a value < 1 means 24
}

// OpenBeside opens a session that runs b.Command in a terminal of its own on
// the machine of the connected session parent, for example an editor next to a
// shell. For an SSH shell it uses a new channel of the parent's connection,
// without dialing or authenticating again, and the login shell of the user
// interprets the command. For a local shell it is a new process that runs the
// command with /bin/sh -c. Nothing is written to the parent's shell. To run a
// command without a terminal and collect its output, use Run.
//
// Like Open, OpenBeside does not wait for the far end: the new session is
// connecting. Its Kind is KindCommand and its Parent is parent. It has the
// parent's route and terminal type and works like any other session with
// Attach, Write, Resize, Close, Remove and its events. It has no forwards, and
// Reconnect, the forward methods, InstallKey, Run and OpenBeside return
// ErrUnsupported for it.
//
// The session closes when the command ends or with its parent. Info.Reason is
// empty after status 0 and after a Close of either session; other statuses and
// a lost connection give the reasons of a shell session, and an end of the
// parent's shell that is not a lost connection gives none. Closing it does not
// close the parent. The server is asked to close the channel; a command that
// ignores the hang-up of its terminal may run on. A closed session stays listed
// with its output until Remove, also when the parent is removed, and keeps up
// to Options.ReplayBytes of it like any session.
//
// A server may limit the channels of a connection (MaxSessions of OpenSSH, 10
// by default, shared with Run). A refused channel, terminal or command closes
// the new session with a reason; OpenBeside itself succeeds.
//
// It returns ErrNotFound for an unknown parent, ErrNotConnected for one that is
// not connected, ErrUnsupported for a parent of KindTunnelOnly or KindCommand,
// ErrInvalidSpec for a blank command or a size above MaxSize, and ErrShutdown
// after Shutdown. With an error the ID is 0.
func (m *Manager) OpenBeside(parent ID, b Beside, o Observer) (ID, error) {
	if m.isShutdown() {
		return 0, ErrShutdown
	}
	p, err := m.session(parent)
	if err != nil {
		return 0, err
	}
	if p.kind == KindTunnelOnly || p.kind == KindCommand {
		return 0, ErrUnsupported
	}
	if strings.TrimSpace(b.Command) == "" {
		return 0, fmt.Errorf("%w: no command", ErrInvalidSpec)
	}
	if b.Cols > MaxSize || b.Rows > MaxSize {
		return 0, fmt.Errorf("%w: size %dx%d is larger than %d", ErrInvalidSpec, b.Cols, b.Rows, MaxSize)
	}
	p.mu.Lock()
	state, att, conn, spec, route := p.state, p.att, p.conn, p.spec, p.route
	p.mu.Unlock()
	if state != StateConnected {
		return 0, ErrNotConnected
	}
	run := (*attempt).runLocal
	if p.kind != KindLocal {
		client := conn.Client
		run = func(a *attempt) error { return a.runBeside(client) }
	}
	spec.Name, spec.Command = b.Name, b.Command

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shutdown {
		return 0, ErrShutdown
	}
	m.last++
	s := &sess{m: m, id: m.last, kind: KindCommand, parent: parent, spec: spec, route: route,
		cols: b.Cols, rows: b.Rows, fw: newGate()}
	s.cond = sync.NewCond(&s.mu)
	if s.cols < 1 {
		s.cols = defaultCols
	}
	if s.rows < 1 {
		s.rows = defaultRows
	}
	m.sessions[s.id] = s

	s.mu.Lock()
	defer s.mu.Unlock()
	s.obs = o
	// A parent that has ended meanwhile takes the new session with it.
	s.start(att.beside, run)
	go s.dispatch()
	return s.id, nil
}

// terminal is the channel of a command beside an SSH shell.
type terminal struct {
	io.Writer // standard input
	sess      *ssh.Session
}

// Resize tells the server about a new terminal size.
func (t terminal) Resize(width, height int) error { return t.sess.WindowChange(height, width) }

// runBeside serves a command beside an SSH shell, on its connection.
func (a *attempt) runBeside(client *ssh.Client) error {
	// Every step waits for the server, which may never answer: not here.
	done := make(chan error, 1)
	go func() { done <- a.command(client) }()
	select {
	case err := <-done:
		if isLost(err) {
			return errLost
		}
		return err
	case <-a.ctx.Done():
		return a.ctx.Err()
	}
}

// isLost reports whether err, of any step of opening a channel, means that the
// connection is gone: the client library answers EOF once it has noticed, and
// before that with the error of the socket.
func isLost(err error) bool {
	var socket *net.OpError
	return errors.Is(err, io.EOF) || errors.As(err, &socket)
}

// command runs the attempt's command on a new channel of client, with a
// terminal. It is like sshclient.Conn.StartShell, but does not start a command
// whose attempt was canceled while the channel was opening.
func (a *attempt) command(client *ssh.Client) error {
	sess, err := client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	defer context.AfterFunc(a.ctx, func() { _ = sess.Close() })()
	cols, rows := a.size()
	modes := ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 38400, ssh.TTY_OP_OSPEED: 38400}
	if err := sess.RequestPty(a.spec.Settings.Term, rows, cols, modes); err != nil {
		return fmt.Errorf("pty request: %w", err)
	}
	in, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	sess.Stdout, sess.Stderr = a, a
	if err := a.ctx.Err(); err != nil {
		return err
	}
	if err := sess.Start(a.spec.Command); err != nil {
		// A refusal is not passed on: it repeats the command.
		if !isLost(err) {
			err = errors.New("ssh: the server refused the command")
		}
		return err
	}
	sh := terminal{in, sess}
	if !a.connected(sh, nil) {
		return a.ctx.Err()
	}
	a.catchUp(sh, cols, rows)
	return exitReason(sess.Wait()) // returns after all output was written
}
