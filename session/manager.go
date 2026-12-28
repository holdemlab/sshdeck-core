package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

// ID identifies a session. It starts at 1, grows by one per successful Open
// or OpenBeside and is never reused within a Manager.
type ID uint64

// State of a session.
type State int

// The states of a session.
const (
	StateConnecting State = iota
	StateConnected
	StateClosed
)

func (s State) String() string {
	switch s {
	case StateConnecting:
		return "connecting"
	case StateConnected:
		return "connected"
	case StateClosed:
		return "closed"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Defaults and limits.
const (
	DefaultReplayBytes = 256 << 10 // Options.ReplayBytes
	DefaultMaxChunk    = 32 << 10  // Options.MaxChunk
	MaxSize            = 1000      // largest terminal width or height
	MaxQueuedEvents    = 1024      // from here on EventInfo and EventForward are dropped
)

// Errors of the Manager methods; test for them with errors.Is.
var (
	ErrShutdown      = errors.New("session: manager is shut down")
	ErrNotFound      = errors.New("session: no such session")
	ErrInvalidSpec   = errors.New("session: invalid spec")
	ErrBusy          = errors.New("session: connecting or connected")
	ErrNotConnected  = errors.New("session: not connected")
	ErrNoPrompt      = errors.New("session: no such pending prompt")
	ErrUnsupported   = errors.New("session: not supported for this kind of session")
	ErrForwardExists = errors.New("session: forward already exists")
	ErrNoForward     = errors.New("session: no such forward")
)

// Options configure a Manager.
type Options struct {
	ReplayBytes int                // per session; <= 0 means DefaultReplayBytes
	MaxChunk    int                // max len(Event.Data); <= 0 means DefaultMaxChunk; capped at ReplayBytes
	Secrets     *sshclient.Secrets // shared by all sessions; used only when Spec.Settings.RememberPasswords; nil remembers nothing
	// OnLive, if set, is called with the number of connecting or connected
	// sessions each time it changes. Calls are serialised and in order. It
	// runs with internal locks held: it must only post work elsewhere and
	// return. It must not call Manager methods or wait for a thread that may
	// be calling them.
	OnLive func(live int)
}

// Prompt is a question of the SSH client: password, passphrase, host key.
type Prompt struct {
	ID   uint64 // unique within the Manager, increasing
	Text string
	Echo bool
}

// Info is a snapshot of a session.
type Info struct {
	ID     ID
	Kind   Kind
	Name   string
	State  State
	Reason string // why it closed; "" while live and after a clean close
	Route  string
	Cols   int
	Rows   int
	Offset uint64  // total output bytes produced since Open (continues across reconnects)
	Prompt *Prompt // pending question, or nil
	Parent ID      // KindCommand: the session it was opened beside; 0 otherwise
	PID    int     // process of a local shell or command while it runs, 0 otherwise
}

// Forward is a snapshot of one tunnel of a session.
type Forward struct {
	Spec   tunnel.Spec
	Wanted bool
	Stats  tunnel.Stats
}

// EventKind tells which fields of an Event are set.
type EventKind int

// The kinds of events, and the fields each one sets.
const (
	EventState   EventKind = iota // Info is set
	EventOutput                   // Data, Offset
	EventInfo                     // Text
	EventPrompt                   // Prompt
	EventForward                  // Spec, Text, Failed
)

// Event is something that happened to a session.
type Event struct {
	Session ID
	Kind    EventKind
	Info    Info        // EventState: snapshot when the event was produced
	Data    []byte      // EventOutput: 1..MaxChunk bytes, owned by the receiver
	Offset  uint64      // EventOutput: stream offset of Data[0]
	Text    string      // EventInfo, EventForward
	Prompt  Prompt      // EventPrompt
	Spec    tunnel.Spec // EventForward
	Failed  bool        // EventForward: Text is an error
}

// Observer receives the events of a session, one at a time and in order.
type Observer interface{ Event(Event) }

// ObserverFunc is a function used as an Observer.
type ObserverFunc func(Event)

// Event calls f(e).
func (f ObserverFunc) Event(e Event) { f(e) }

// Manager holds the sessions. All methods are safe for concurrent use and
// none of them waits for an Observer, so they may be called from inside
// Observer.Event.
type Manager struct {
	replayBytes int
	maxChunk    int
	secrets     *sshclient.Secrets
	onLive      func(int)

	prompts atomic.Uint64 // last prompt id

	mu       sync.Mutex
	sessions map[ID]*sess
	last     ID
	shutdown bool

	liveMu sync.Mutex
	live   int
}

// NewManager returns a Manager without sessions.
func NewManager(opts Options) *Manager {
	m := &Manager{
		replayBytes: opts.ReplayBytes,
		maxChunk:    opts.MaxChunk,
		secrets:     opts.Secrets,
		onLive:      opts.OnLive,
		sessions:    map[ID]*sess{},
	}
	if m.replayBytes <= 0 {
		m.replayBytes = DefaultReplayBytes
	}
	if m.maxChunk <= 0 {
		m.maxChunk = DefaultMaxChunk
	}
	m.maxChunk = min(m.maxChunk, m.replayBytes)
	return m
}

func (m *Manager) countLive(delta int) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	m.live += delta
	if m.onLive != nil {
		m.onLive(m.live)
	}
}

func (m *Manager) isShutdown() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.shutdown
}

func (m *Manager) session(id ID) (*sess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return nil, ErrNotFound
	}
	return s, nil
}

// all returns the sessions in ascending id order.
func (m *Manager) all() []*sess {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make([]*sess, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b *sess) int { return cmp.Compare(a.id, b.id) })
	return all
}

// Open creates a session and connects it in the background. o, if not nil,
// is attached from the start.
func (m *Manager) Open(spec Spec, o Observer) (ID, error) {
	if m.isShutdown() {
		return 0, ErrShutdown
	}
	forwards, err := spec.check()
	if err != nil {
		return 0, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shutdown {
		return 0, ErrShutdown
	}
	m.last++
	s := &sess{m: m, id: m.last, kind: spec.Kind, spec: spec.normalized(), cols: spec.Cols, rows: spec.Rows}
	s.cond = sync.NewCond(&s.mu)
	s.fw = newGate()
	if s.cols < 1 {
		s.cols = defaultCols
	}
	if s.rows < 1 {
		s.rows = defaultRows
	}
	s.route = s.spec.route()
	for _, sp := range forwards {
		s.forwards = append(s.forwards, s.newForward(sp))
	}
	m.sessions[s.id] = s

	s.mu.Lock()
	defer s.mu.Unlock()
	s.obs = o
	s.start(context.Background(), (*attempt).run)
	go s.dispatch()
	return s.id, nil
}

// Reconnect connects a closed session again, with the stored spec or with
// update. update's Forwards, Cols and Rows are ignored. A session opened with
// OpenBeside cannot be reconnected: ErrUnsupported.
func (m *Manager) Reconnect(id ID, update *Spec) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removing {
		return ErrNotFound
	}
	if s.kind == KindCommand {
		return ErrUnsupported
	}
	if s.state != StateClosed {
		return ErrBusy
	}
	if update != nil {
		u := *update
		u.Forwards, u.Cols, u.Rows = nil, 0, 0
		if _, err := u.check(); err != nil {
			return err
		}
		if u.Kind != s.kind {
			return fmt.Errorf("%w: kind %d cannot become %d", ErrInvalidSpec, s.kind, u.Kind)
		}
		s.spec = u.normalized()
		s.route = s.spec.route()
	}
	s.start(context.Background(), (*attempt).run)
	return nil
}

// Close ends the connection. The session stays listed with its output.
func (m *Manager) Close(id ID) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.close()
	return nil
}

// Remove closes the session and forgets it.
func (m *Manager) Remove(id ID) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	m.remove(s)
	return nil
}

func (m *Manager) remove(s *sess) {
	s.mu.Lock()
	s.removing = true // no Reconnect from here on
	s.mu.Unlock()
	s.close()

	m.mu.Lock()
	delete(m.sessions, s.id)
	m.mu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed, s.obs, s.queue = true, nil, nil
	s.cond.Broadcast()
}

// Shutdown removes every session. Open and OpenBeside fail afterwards.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.shutdown = true
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range m.all() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.remove(s)
		}()
	}
	wg.Wait()
}

// List returns every session in ascending id order.
func (m *Manager) List() []Info {
	var list []Info
	for _, s := range m.all() {
		s.mu.Lock()
		list = append(list, s.info())
		s.mu.Unlock()
	}
	return list
}

// Info returns a snapshot of one session.
func (m *Manager) Info(id ID) (Info, error) {
	s, err := m.session(id)
	if err != nil {
		return Info{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info(), nil
}

// Attach makes o the session's observer. It first gets the state, the
// retained output and the pending prompt, then live events. Calls of one
// session are sequential, so o gets nothing until a callback the previous
// observer is still in has returned: observers should hand events over
// without blocking.
func (m *Manager) Attach(id ID, o Observer) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.attach(o)
	return nil
}

// Detach removes the observer. The session goes on.
func (m *Manager) Detach(id ID) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.attach(nil)
	return nil
}

// Write sends input to the shell. Calls are applied in call order. It blocks
// while the far end does not take input. A large Write from inside
// Observer.Event can therefore block until Close, when the far end waits for
// its output to be read: send large input from another goroutine.
func (m *Manager) Write(id ID, data []byte) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	a, sh := s.att, s.shell
	s.mu.Unlock()
	if sh == nil {
		return ErrNotConnected
	}
	if len(data) == 0 {
		return nil
	}
	// The lock is the attempt's: a write stuck on a dead connection does not
	// hold up the next one.
	if !a.lock(a.input) {
		return ErrNotConnected
	}
	defer func() { <-a.input }()
	if _, err := sh.Write(data); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// Resize changes the terminal size, now and for later reconnects.
func (m *Manager) Resize(id ID, cols, rows int) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	if cols < 1 || cols > MaxSize || rows < 1 || rows > MaxSize {
		return fmt.Errorf("%w: size %dx%d", ErrInvalidSpec, cols, rows)
	}
	store := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cols, s.rows = cols, rows
	}
	s.mu.Lock()
	a, sh := s.att, s.shell
	if sh == nil {
		s.cols, s.rows = cols, rows
	}
	s.mu.Unlock()
	if sh == nil {
		return nil
	}
	if !a.lock(a.sizing) {
		store() // the connection is going away
		return nil
	}
	defer func() { <-a.sizing }()
	store() // under the lock, so that the far end sees the sizes in this order
	if err := sh.Resize(cols, rows); err != nil {
		return fmt.Errorf("resize: %w", err)
	}
	return nil
}

// Answer answers the pending prompt.
func (m *Manager) Answer(id ID, prompt uint64, text string) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prompt
	if p == nil || p.ID != prompt {
		return ErrNoPrompt
	}
	s.prompt = nil
	p.reply <- text // buffered, and only the one who clears s.prompt sends
	return nil
}

// CancelPrompt ends the connection attempt that asked the pending prompt.
func (m *Manager) CancelPrompt(id ID, prompt uint64) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt == nil || s.prompt.ID != prompt {
		return ErrNoPrompt
	}
	s.prompt = nil
	// Cancel the whole attempt: the SSH client would otherwise go on to the
	// next authentication method and ask again.
	s.att.cancel()
	return nil
}

// InstallKey adds pk to authorized_keys on the server of a connected SSH
// session. It blocks for the network round trip.
func (m *Manager) InstallKey(id ID, pk sshclient.PublicKey) (added bool, err error) {
	conn, err := m.connection(id)
	if err != nil {
		return false, err
	}
	return conn.InstallKey(pk)
}

// connection is the SSH connection of a connected session.
func (m *Manager) connection(id ID) (*sshclient.Conn, error) {
	s, err := m.session(id)
	if err != nil {
		return nil, err
	}
	if s.kind == KindLocal || s.kind == KindCommand {
		return nil, ErrUnsupported
	}
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return nil, ErrNotConnected
	}
	return conn, nil
}
