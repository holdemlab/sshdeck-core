package session

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/holdemlab/sshdeck-core/tunnel"
)

func (s *sess) newForward(sp tunnel.Spec) *tunnel.Forward {
	f := tunnel.New(sp)
	f.Wanted.Store(true)
	f.OnEvent = func(e tunnel.Event) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.push(Event{Kind: EventForward, Spec: sp, Text: e.Text, Failed: e.Err})
	}
	return f
}

// gate serialises starting, stopping and editing the forwards. Its holder may
// be stuck on a dead network, so a gate can be retired: the waiters then move
// on to the new one.
type gate struct {
	held    chan struct{} // full while locked
	retired chan struct{}
}

func newGate() *gate { return &gate{held: make(chan struct{}, 1), retired: make(chan struct{})} }

// lockForwards takes the current gate and returns its unlock.
func (s *sess) lockForwards() (unlock func()) {
	for {
		s.mu.Lock()
		g := s.fw
		s.mu.Unlock()
		select {
		case g.held <- struct{}{}:
			select {
			case <-g.retired:
				<-g.held
			default:
				return func() { <-g.held }
			}
		case <-g.retired:
		}
	}
}

// start starts f on the attempt's connection.
func (a *attempt) start(f *tunnel.Forward, client tunnel.Client) error {
	err := f.Start(client)
	if a.ctx.Err() != nil {
		f.Stop() // canceled meanwhile: stopForwards may have given up on us
	}
	return err
}

// startForwards starts every wanted forward on the attempt's connection.
func (s *sess) startForwards(a *attempt, client tunnel.Client) {
	defer s.lockForwards()()
	s.mu.Lock()
	a.client = client
	list := slices.Clone(s.forwards)
	s.mu.Unlock()
	for _, f := range list {
		if a.ctx.Err() != nil {
			return
		}
		if f.Wanted.Load() {
			_ = a.start(f, client) // reported as EventForward and in Stats
		}
	}
}

// stopForwards stops the forwards of the attempt, keeping Wanted so that a
// reconnect brings them back. Stopping a remote forward, or the holder of the
// gate, can hang on a dead network, so it waits only so long: a forward that
// does not stop in time is replaced by a fresh one, and if the gate stays
// held, the gate and all forwards are. The first call for an attempt does the
// work, later ones wait for it.
func (s *sess) stopForwards(a *attempt) {
	a.stopped.Do(func() {
		s.mu.Lock()
		g := s.fw
		s.mu.Unlock()
		locked := false
		select {
		case g.held <- struct{}{}:
			locked = true
		case <-time.After(stopGrace):
		}

		s.mu.Lock()
		a.client = nil
		list := slices.Clone(s.forwards)
		s.mu.Unlock()

		// all at once: one stuck forward must not keep the others open
		done := make(map[*tunnel.Forward]chan struct{}, len(list))
		for _, f := range list {
			ch := make(chan struct{})
			done[f] = ch
			go func() {
				defer close(ch)
				f.Stop()
			}()
		}
		ctx, cancel := context.WithTimeout(context.Background(), stopGrace)
		defer cancel()
		stuck := map[*tunnel.Forward]bool{}
		for f, ch := range done {
			select {
			case <-ch:
			case <-ctx.Done():
				select {
				case <-ch:
				default:
					stuck[f] = true
				}
			}
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		list = slices.Clone(s.forwards)
		for i, f := range list {
			if !locked || stuck[f] {
				list[i] = s.newForward(f.Spec)
				list[i].Wanted.Store(f.Wanted.Load())
			}
		}
		s.forwards = list
		if locked {
			<-g.held
		} else {
			s.fw = newGate()
			close(g.retired)
		}
	})
}

// startOne starts f if the session has a live connection. The gate is held.
func (s *sess) startOne(f *tunnel.Forward) error {
	s.mu.Lock()
	a := s.att
	client := a.client
	s.mu.Unlock()
	if client == nil || a.ctx.Err() != nil {
		return nil //nolint:nilerr // not connected is no error: it starts on connect
	}
	return a.start(f, client)
}

// forwardList is a snapshot of the forwards, in creation order.
func (s *sess) forwardList() []*tunnel.Forward {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.forwards)
}

// find returns the forward with the spec and its index, or nil and -1.
// s.mu is held.
func (s *sess) find(sp tunnel.Spec) (*tunnel.Forward, int) {
	i := slices.IndexFunc(s.forwards, func(f *tunnel.Forward) bool { return f.Spec == sp })
	if i < 0 {
		return nil, -1
	}
	return s.forwards[i], i
}

// forwarding returns a session that can have forwards.
func (m *Manager) forwarding(id ID) (*sess, error) {
	s, err := m.session(id)
	if err != nil {
		return nil, err
	}
	if s.kind == KindLocal || s.kind == KindCommand {
		return nil, ErrUnsupported
	}
	return s, nil
}

// Forwards returns the session's tunnels in creation order.
func (m *Manager) Forwards(id ID) ([]Forward, error) {
	s, err := m.forwarding(id)
	if err != nil {
		return nil, err
	}
	var list []Forward
	for _, f := range s.forwardList() {
		list = append(list, Forward{Spec: f.Spec, Wanted: f.Wanted.Load(), Stats: f.Stats()})
	}
	return list, nil
}

// AddForward adds a tunnel in ssh notation and starts it if connected. A
// tunnel that fails to start stays listed.
func (m *Manager) AddForward(id ID, spec string) (tunnel.Spec, error) {
	s, err := m.forwarding(id)
	if err != nil {
		return tunnel.Spec{}, err
	}
	sp, err := tunnel.Parse(spec)
	if err != nil {
		return tunnel.Spec{}, fmt.Errorf("%w: forward %q: %w", ErrInvalidSpec, spec, err)
	}
	defer s.lockForwards()()
	s.mu.Lock()
	f, _ := s.find(sp)
	if f != nil {
		s.mu.Unlock()
		return sp, ErrForwardExists
	}
	f = s.newForward(sp)
	s.forwards = append(s.forwards, f)
	s.mu.Unlock()
	return sp, s.startOne(f)
}

// ToggleForward switches a listening tunnel off, any other on.
func (m *Manager) ToggleForward(id ID, sp tunnel.Spec) error {
	s, err := m.forwarding(id)
	if err != nil {
		return err
	}
	defer s.lockForwards()()
	s.mu.Lock()
	f, _ := s.find(sp)
	s.mu.Unlock()
	if f == nil {
		return ErrNoForward
	}
	if f.Stats().State == tunnel.Listening {
		f.Wanted.Store(false)
		f.Stop()
		return nil
	}
	f.Wanted.Store(true)
	f.Reset()
	return s.startOne(f)
}

// RemoveForward stops and drops a tunnel.
func (m *Manager) RemoveForward(id ID, sp tunnel.Spec) error {
	s, err := m.forwarding(id)
	if err != nil {
		return err
	}
	defer s.lockForwards()()
	s.mu.Lock()
	f, i := s.find(sp)
	if f != nil {
		s.forwards = slices.Delete(slices.Clone(s.forwards), i, i+1)
	}
	s.mu.Unlock()
	if f == nil {
		return ErrNoForward
	}
	// after the list: Stop can block, and the list may change meanwhile
	f.Wanted.Store(false)
	f.Stop()
	return nil
}
