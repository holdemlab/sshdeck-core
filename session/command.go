package session

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"sync"

	"golang.org/x/crypto/ssh"
)

// Run runs command on the server of a connected session, on a channel of its
// own: without a terminal, and without touching the shell of the session.
// The login shell of the user interprets command. stdin is sent, then closed.
// Run blocks until the command ends and reports its exit status; a status
// other than 0 is no error. With an error the status is -1: *ssh.ExitError is
// a command ended by a signal, *ssh.OpenChannelError a channel the server
// refuses, because of a limit for example.
//
// When ctx ends, Run asks the server to terminate the command, closes the
// channel and returns ctx.Err(); a server may let the command run on.
//
// stdout and stderr may be nil and get no more writes once Run has returned: it
// waits for a write in progress, so a writer must not block for good. They are
// written from different goroutines, so one writer used for both must be safe
// for that.
func (m *Manager) Run(ctx context.Context, id ID, command string, stdin []byte, stdout, stderr io.Writer) (status int, err error) {
	conn, err := m.connection(id)
	if err != nil {
		return -1, err
	}
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	// canceled by the caller, or by a failed write to stdout or stderr
	running, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	out := &output{w: stdout, fail: fail}
	defer out.stop()
	errOut := &output{w: stderr, fail: fail}
	defer errOut.stop()

	stdin = bytes.Clone(stdin) // may still be on its way after the return
	// Every step waits for the server, which may never answer: not here.
	done := make(chan error, 1)
	go func() { done <- runCommand(running, conn.Client, command, stdin, out, errOut) }()
	select {
	case err = <-done:
	case <-running.Done():
	}
	if running.Err() != nil {
		return -1, cmp.Or(ctx.Err(), context.Cause(running))
	}
	var exit *ssh.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit) && exit.Signal() == "":
		return exit.ExitStatus(), nil
	}
	return -1, err
}

// runCommand runs command on a new channel of client and stops it when ctx ends.
func runCommand(ctx context.Context, client *ssh.Client, command string, stdin []byte, stdout, stderr io.Writer) error {
	sess, err := client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = sess.Signal(ssh.SIGTERM) // not every server passes it on
		_ = sess.Close()
	})
	defer stop()
	if err := ctx.Err(); err != nil {
		return err // the channel opened too late
	}
	// Not sess.Stdin: a command that does not read all of it would fail.
	in, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	sess.Stdout, sess.Stderr = stdout, stderr
	if err := sess.Start(command); err != nil {
		return err
	}
	go func() {
		_, _ = in.Write(stdin) // fails once the command has ended
		_ = in.Close()
	}()
	return sess.Wait()
}

// output passes one stream of a command on to the caller's writer, until stop.
type output struct {
	mu   sync.Mutex
	w    io.Writer // nil discards
	fail context.CancelCauseFunc
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.w == nil {
		return len(p), nil
	}
	n, err := o.w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		o.fail(err)
	}
	return n, err
}

// stop waits for a Write in progress; none reaches the writer afterwards.
func (o *output) stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.w = nil
}
