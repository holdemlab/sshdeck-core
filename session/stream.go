package session

import (
	"context"
	"sync"

	"github.com/holdemlab/sshdeck-core/localshell"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

// sess is one session: its state, the retained output and the events on the
// way to the observer.
type sess struct {
	m      *Manager
	id     ID
	kind   Kind
	parent ID // of a KindCommand

	mu       sync.Mutex
	cond     *sync.Cond // on mu: output, events, observer or cancellation
	spec     Spec
	forwards []*tunnel.Forward
	fw       *gate    // the current lock for forward operations
	att      *attempt // the current or last one
	state    State
	reason   string
	route    string
	cols     int
	rows     int
	shell    shell           // set while connected, if there is one
	conn     *sshclient.Conn // set while connected over SSH
	prompt   *pending
	removing bool
	removed  bool

	// Output stream. ring holds the bytes [end-len(ring), end) at their
	// offset modulo its size. While obs is set, sent is the offset of the
	// next byte to deliver and end-sent never exceeds the size of the ring.
	ring  []byte
	end   uint64
	sent  uint64
	obs   Observer
	queue []queued // events other than output, for obs
}

// queued is an event that belongs before the output byte at pos.
type queued struct {
	pos uint64
	e   Event
}

// info is the snapshot of s. s.mu is held.
func (s *sess) info() Info {
	i := Info{ID: s.id, Kind: s.kind, Name: s.spec.Name, State: s.state, Reason: s.reason,
		Route: s.route, Cols: s.cols, Rows: s.rows, Offset: s.end, Parent: s.parent}
	if sh, local := s.shell.(*localshell.Shell); local {
		i.PID = sh.PID()
	}
	if s.prompt != nil {
		p := s.prompt.Prompt
		i.Prompt = &p
	}
	return i
}

// push queues an event for the observer, after the output produced so far.
// Without an observer it is dropped. s.mu is held.
func (s *sess) push(e Event) {
	if s.obs == nil {
		return
	}
	if len(s.queue) >= MaxQueuedEvents && (e.Kind == EventInfo || e.Kind == EventForward) {
		return
	}
	e.Session = s.id
	s.queue = append(s.queue, queued{s.end, e})
	s.cond.Broadcast()
}

func (s *sess) pushState() {
	if s.obs != nil {
		s.push(Event{Kind: EventState, Info: s.info()})
	}
}

// oldest is the offset of the first retained byte.
func (s *sess) oldest() uint64 {
	return s.end - min(s.end, uint64(s.m.replayBytes))
}

// attach replaces the observer (nil: none) and queues the state, the replay
// and the pending prompt for the new one.
func (s *sess) attach(o Observer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removed {
		return
	}
	s.obs, s.queue = o, nil
	if o != nil {
		s.sent = s.oldest()
		// the state goes first, before the replayed output
		s.queue = []queued{{s.sent, Event{Session: s.id, Kind: EventState, Info: s.info()}}}
		if s.prompt != nil {
			s.push(Event{Kind: EventPrompt, Prompt: s.prompt.Prompt})
		}
	}
	s.cond.Broadcast()
}

// next takes the next event for the observer. s.mu is held.
func (s *sess) next() (Event, bool) {
	if s.obs == nil {
		return Event{}, false
	}
	if len(s.queue) > 0 && s.queue[0].pos <= s.sent {
		e := s.queue[0].e
		s.queue[0] = queued{}
		s.queue = s.queue[1:]
		return e, true
	}
	if s.sent >= s.end {
		return Event{}, false
	}
	limit := s.end
	if len(s.queue) > 0 {
		limit = min(limit, s.queue[0].pos)
	}
	data := make([]byte, min(limit-s.sent, uint64(s.m.maxChunk)))
	at := int(s.sent % uint64(len(s.ring)))
	n := copy(data, s.ring[at:])
	copy(data[n:], s.ring)
	e := Event{Session: s.id, Kind: EventOutput, Data: data, Offset: s.sent}
	s.sent += uint64(len(data))
	s.cond.Broadcast() // room for the writer
	return e, true
}

// dispatch delivers the events until the session is removed. It is the only
// caller of Observer.Event, which keeps the calls sequential.
func (s *sess) dispatch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.removed {
		e, ok := s.next()
		if !ok {
			s.cond.Wait()
			continue
		}
		o := s.obs
		s.mu.Unlock()
		o.Event(e)
		s.mu.Lock()
	}
}

// Write takes the output of the attempt. While an observer is attached it
// blocks once a ring full of bytes is undelivered; without one the oldest
// bytes are overwritten.
func (a *attempt) Write(p []byte) (int, error) {
	select {
	case <-a.ready:
	case <-a.ctx.Done():
		return 0, context.Canceled
	}
	a.outMu.Lock()
	defer a.outMu.Unlock()

	s := a.s
	s.mu.Lock()
	defer s.mu.Unlock()
	written := 0
	for written < len(p) {
		if a.ctx.Err() != nil {
			return written, context.Canceled
		}
		if s.ring == nil {
			s.ring = make([]byte, s.m.replayBytes)
		}
		room := len(s.ring)
		if s.obs != nil {
			room -= int(s.end - s.sent)
			if room <= 0 {
				s.cond.Wait()
				continue
			}
		}
		chunk := p[written:min(len(p), written+room)]
		at := int(s.end % uint64(len(s.ring)))
		n := copy(s.ring[at:], chunk)
		copy(s.ring, chunk[n:])
		s.end += uint64(len(chunk))
		written += len(chunk)
		s.cond.Broadcast()
	}
	return written, nil
}
