// Package session runs any number of terminal sessions (SSH shells, tunnel-
// only connections, local shells and commands beside them) independently of a
// user interface. A front end attaches an Observer to a session, detaches it
// when its window goes away and attaches again later: the session goes on,
// keeps the tail of its output and its pending prompt, and reports them to the
// new observer.
package session

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/i18n"
	"github.com/holdemlab/sshdeck-core/localshell"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

// Kind of a session. Kinds may be added: do not take one that is not
// KindLocal to be an SSH connection.
type Kind int

// The kinds of sessions.
const (
	KindShell      Kind = iota // SSH connection with a pty shell (or Spec.Command)
	KindTunnelOnly             // SSH connection without a shell; carries forwards
	KindLocal                  // shell on this computer, no SSH
	KindCommand                // command beside another session: see OpenBeside, not for Spec
)

const (
	defaultCols    = 80
	defaultRows    = 24
	defaultTerm    = "xterm-256color"
	defaultTimeout = 15 * time.Second
)

// Spec describes a session to open.
type Spec struct {
	Kind     Kind
	Name     string          // label; not interpreted
	Hops     []sshclient.Hop // SSH kinds: chain to dial, target last
	Command  string          // KindShell: instead of the login shell. KindLocal: instead of $SHELL. KindTunnelOnly: ignored
	Forwards []string        // SSH kinds: tunnels in ssh notation (tunnel.Parse)
	Settings config.Settings // used: Term, ConnectTimeout, Keepalive, KnownHosts, UseAgent, Identities, RememberPasswords
	Cols     int             // initial size; a value < 1 means 80
	Rows     int             // initial size; a value < 1 means 24
}

// NewSpec builds the Spec of an SSH session from a resolved entry. With
// tunnelOnly the session has no shell and the entry's command is dropped.
func NewSpec(cfg *config.Config, target config.Resolved, s config.Settings, tunnelOnly bool) (Spec, error) {
	hops, err := sshclient.Plan(cfg, target)
	if err != nil {
		return Spec{}, err
	}
	spec := Spec{
		Kind:     KindShell,
		Name:     target.ID(),
		Hops:     hops,
		Command:  target.Command,
		Forwards: target.Forwards,
		Settings: s,
	}
	if tunnelOnly {
		spec.Kind, spec.Command = KindTunnelOnly, ""
	}
	return spec, nil
}

// check validates spec and returns its parsed forwards without duplicates.
func (spec Spec) check() ([]tunnel.Spec, error) {
	invalid := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidSpec}, a...)...)
	}
	switch spec.Kind {
	case KindShell, KindTunnelOnly, KindLocal:
	default:
		return nil, invalid("unknown kind %d", spec.Kind)
	}
	if spec.Cols > MaxSize || spec.Rows > MaxSize {
		return nil, invalid("size %dx%d is larger than %d", spec.Cols, spec.Rows, MaxSize)
	}
	if spec.Kind == KindLocal {
		if !localshell.Supported() {
			return nil, localshell.ErrUnsupported
		}
		if len(spec.Hops) > 0 || len(spec.Forwards) > 0 {
			return nil, invalid("a local shell has no hops or forwards")
		}
		return nil, nil
	}
	if len(spec.Hops) == 0 {
		return nil, invalid("no hops")
	}
	for i, h := range spec.Hops {
		if h.Host == "" {
			return nil, invalid("hop %d has no host", i+1)
		}
	}
	if spec.Settings.KnownHosts == "" {
		return nil, invalid("no known_hosts file")
	}
	var forwards []tunnel.Spec
	for _, text := range spec.Forwards {
		sp, err := tunnel.Parse(text)
		if err != nil {
			return nil, invalid("forward %q: %v", text, err)
		}
		if !slices.Contains(forwards, sp) {
			forwards = append(forwards, sp)
		}
	}
	return forwards, nil
}

// normalized is a private copy of spec with the defaults filled in. The size
// and the forwards are kept by the session itself.
func (spec Spec) normalized() Spec {
	spec.Hops = slices.Clone(spec.Hops)
	spec.Settings.Identities = slices.Clone(spec.Settings.Identities)
	spec.Forwards = nil
	if spec.Settings.Term == "" {
		spec.Settings.Term = defaultTerm
	}
	if spec.Settings.ConnectTimeout <= 0 {
		spec.Settings.ConnectTimeout = config.Duration(defaultTimeout)
	}
	return spec
}

// route describes the way to the far end, e.g. "jumper@proxy → deploy@web".
func (spec Spec) route() string {
	if spec.Kind == KindLocal {
		return i18n.T("local: %s", localshell.Describe(spec.Command))
	}
	route := make([]string, len(spec.Hops))
	for i, h := range spec.Hops {
		route[i] = h.User + "@" + h.Host
	}
	return strings.Join(route, " → ")
}
