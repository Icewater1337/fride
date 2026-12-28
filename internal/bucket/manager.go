package bucket

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// The states of a bucket's engine.
const (
	Asleep   = "asleep"
	Starting = "starting"
	Awake    = "awake"
	Stopping = "stopping"
	Failed   = "failed"
)

// StartTimeout bounds a start: a first one may have to make the virtual
// machine.
const StartTimeout = 10 * time.Minute

// stopFor is how long an engine may take to stop its stacks and terminals.
var stopFor = 45 * time.Second

// Engine is a bucket's running engine, as the front reaches it.
type Engine struct {
	*Process
	Bucket string
	Key    string
	// Walled: it runs in a place of its own, not here.
	Walled bool
}

// View is a bucket as the front shows it.
type View struct {
	Bucket
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Isolated is false where the bucket only sorts (Here).
	Isolated bool `json:"isolated"`
	// Gone: its virtual machine is not there any more (Renew).
	Gone bool `json:"gone,omitempty"`
}

// Manager keeps the buckets of one FrIDE folder and runs their engines.
type Manager struct {
	stateDir string
	places   map[string]Place
	owner    *os.File // the lock; nil when another server has it

	// Prepare fills in what an engine is told at its start (its logins). Nil
	// for nothing. Set before the first start.
	Prepare func(ctx context.Context, b Bucket, h *Hello) error
	// Started is called once an engine runs, before anybody else may use it.
	// An error ends it again.
	Started func(ctx context.Context, e *Engine) error
	// Tell hands a running engine its settings and logins anew.
	Tell func(ctx context.Context, e *Engine, h Hello) error
	// AskStop asks an engine to end in good order. Nil only ends its input.
	AskStop func(ctx context.Context, e *Engine) error
	// Ended is called when an engine is gone, however it ended.
	Ended func(id string)

	mu      sync.Mutex
	running map[string]*slot
	closing bool
}

// slot is one bucket's engine and what is happening to it.
type slot struct {
	// op serialises start, stop and delete of the bucket.
	op     sync.Mutex
	state  string
	err    error
	engine *Engine

	// ready serialises what brings the wall up to the bucket's settings. Taken
	// after op where both are.
	ready sync.Mutex
	// changes counts the times the settings or logins changed.
	changes int
	// open is what the wall lets through now, as far as is known.
	open access
	// late is when settings that did not get through are tried again, zero
	// when there are none.
	late time.Time
}

// access is what a bucket can use of the world: hosts, and logins by id. The
// other secrets count as logins, by their key and by each server one is sent
// to from outside.
type access struct {
	hosts  []string
	logins []string
}

func accessOf(h Hello) access {
	a := access{hosts: ownHosts(h.Bucket, h.Secrets...)}
	for id, t := range h.Tokens {
		if t != "" {
			a.logins = append(a.logins, id)
		}
	}
	for _, s := range h.Secrets {
		a.logins = append(a.logins, s.Key())
		for _, at := range s.Guarded(h.Bucket) {
			a.logins = append(a.logins, s.Key()+" at "+at)
		}
	}
	return a
}

// beyond reports whether a holds something that now does not.
func (a access) beyond(now access) bool {
	more := func(have, want []string) bool {
		return slices.ContainsFunc(have, func(s string) bool { return !slices.Contains(want, s) })
	}
	return more(a.hosts, now.hosts) || more(a.logins, now.logins)
}

// Open is the manager for the FrIDE folder stateDir. It adds the folder
// buckets/ and nothing else. places are the ones a bucket can run in here.
func Open(stateDir string, places map[string]Place) (*Manager, error) {
	if err := os.MkdirAll(Dir(stateDir), 0o700); err != nil {
		return nil, err
	}
	m := &Manager{stateDir: stateDir, places: places, running: map[string]*slot{}}
	f, err := lock(stateDir)
	if err != nil && !errors.Is(err, ErrNotOwner) {
		return nil, err
	}
	m.owner = f
	return m, nil
}

// Owner reports whether this server runs the engines (see lock).
func (m *Manager) Owner() bool { return m.owner != nil }

// Files is the folder of a bucket.
func (m *Manager) Files(id string) Files { return FilesOf(m.stateDir, id) }

func (m *Manager) slot(id string) *slot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.running[id]
	if s == nil {
		s = &slot{state: Asleep}
		m.running[id] = s
	}
	return s
}

func (m *Manager) set(s *slot, state string, err error) {
	m.mu.Lock()
	s.state, s.err = state, err
	m.mu.Unlock()
}

// Get reads a bucket's settings.
func (m *Manager) Get(id string) (Bucket, error) {
	if !ValidID(id) {
		return Bucket{}, fmt.Errorf("%q cannot be a bucket", id)
	}
	b, err := load(m.stateDir, id)
	if errors.Is(err, os.ErrNotExist) {
		return Bucket{}, fmt.Errorf("no bucket %q", id)
	}
	return b, err
}

// List is every bucket, Default first. One whose settings cannot be read is
// listed with the reason instead of left out: it still holds work.
func (m *Manager) List() []View {
	all, _ := ids(m.stateDir)
	out := make([]View, 0, len(all))
	for _, id := range all {
		b, err := load(m.stateDir, id)
		v := View{Bucket: b, State: Awake, Isolated: b.Walled()}
		if id != Default {
			s := m.slot(id)
			m.mu.Lock()
			v.State = s.state
			if s.err != nil {
				v.Error, v.Gone = s.err.Error(), errors.Is(s.err, ErrGone)
			}
			m.mu.Unlock()
		}
		if err != nil {
			v.State, v.Error = Failed, err.Error()
		}
		out = append(out, v)
	}
	return out
}

// Others lists the ids of the buckets beside Default.
func (m *Manager) Others() []string {
	all, _ := ids(m.stateDir)
	return all[1:]
}

// Save changes a bucket's settings. Where it runs is fixed: its files are
// there.
func (m *Manager) Save(b Bucket) error {
	old, err := m.Get(b.ID)
	if err != nil {
		return err
	}
	if b.ID != Default && b.RunsIn != old.RunsIn {
		return errors.New("runs_in cannot be changed: the bucket's files are where it runs")
	}
	if b.Walled() && b.MemoryMB != old.MemoryMB {
		if st, err := loadState(m.stateDir, b.ID); err != nil || st.Sandbox != "" {
			return errors.New("memory_mb cannot be changed: it is set when the virtual machine is made")
		}
	}
	if err := newHosts(b, old); err != nil {
		return err
	}
	b.Created = old.Created
	return save(m.stateDir, b)
}

// Fits says why a bucket could not be created, without creating it.
func (m *Manager) Fits(b Bucket) error {
	if !m.Owner() {
		return ErrNotOwner
	}
	if b.ID == Default {
		return errors.New("the bucket default is there already")
	}
	if err := b.Validate(); err != nil {
		return err
	}
	if m.places[b.RunsIn] == nil {
		return fmt.Errorf("this FrIDE cannot run a bucket in %q", b.RunsIn)
	}
	if err := newHosts(b, Bucket{}); err != nil {
		return err
	}
	if _, err := os.Lstat(m.Files(b.ID).Root); err == nil {
		return fmt.Errorf("there is a bucket %q already", b.ID)
	}
	return nil
}

// Create adds a bucket. Nothing of it runs yet.
func (m *Manager) Create(b Bucket) error {
	if err := m.Fits(b); err != nil {
		return err
	}
	s := m.slot(b.ID)
	s.op.Lock()
	defer s.op.Unlock()
	// Refused whatever the folder holds: it may be what is left of a bucket
	// that went wrong, and with that its work.
	if err := os.Mkdir(m.Files(b.ID).Root, 0o700); errors.Is(err, os.ErrExist) {
		return fmt.Errorf("there is a bucket %q already", b.ID)
	} else if err != nil {
		return err
	}
	b.Created = time.Now().UTC().Truncate(time.Second)
	m.set(s, Asleep, nil)
	return save(m.stateDir, b)
}

// Discard takes back a bucket that was just created and holds nothing yet:
// its creation was cancelled or failed.
func (m *Manager) Discard(id string) error {
	return m.remove(id, true, func(f Files) error { return os.RemoveAll(f.Root) })
}

// remove ends a bucket's engine, clears its place if asked to, and lets drop
// deal with its folder.
func (m *Manager) remove(id string, clear bool, drop func(Files) error) error {
	if id == Default {
		return errors.New("the bucket default cannot be deleted")
	}
	if !m.Owner() {
		return ErrNotOwner
	}
	b, err := m.Get(id)
	if err != nil && b.ID == "" {
		return err
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	m.end(s)
	st, err := loadState(m.stateDir, id)
	if err != nil {
		return err // it may name a machine that would be left behind
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p := m.places[b.RunsIn]
	if h, ok := p.(interface {
		Halt(context.Context, Launch) error
	}); ok && !clear {
		// Not worth stopping for: without an engine it sleeps soon anyway,
		// and its logins are gone.
		if err := h.Halt(ctx, Launch{Bucket: b, Files: m.Files(id), State: &st}); err != nil {
			log.Printf("bucket %s: stopping its virtual machine: %v", id, err)
		}
	}
	if p != nil && clear {
		if err := p.Remove(ctx, Launch{Bucket: b, Files: m.Files(id), State: &st}); err != nil {
			return err
		}
	}
	if err := drop(m.Files(id)); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.running, id)
	m.mu.Unlock()
	return nil
}

// Engine is the bucket's engine, nil while it does not run.
func (m *Manager) Engine(id string) *Engine {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.running[id]; s != nil && s.state == Awake {
		return s.engine
	}
	return nil
}

// Engines are all that run, by id.
func (m *Manager) Engines() []*Engine {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Engine
	for _, s := range m.running {
		if s.state == Awake && s.engine != nil {
			out = append(out, s.engine)
		}
	}
	slices.SortFunc(out, func(a, b *Engine) int { return strings.Compare(a.Bucket, b.Bucket) })
	return out
}

// Start wakes a bucket and returns its engine; one that runs is returned as
// it is. ctx is the caller's patience: the start itself goes on without it.
func (m *Manager) Start(ctx context.Context, id string) (*Engine, error) {
	if id == Default {
		return nil, errors.New("the bucket default is this FrIDE itself; it always runs")
	}
	type res struct {
		e   *Engine
		err error
	}
	got := make(chan res, 1)
	go func() {
		e, err := m.start(id)
		got <- res{e, err}
	}()
	select {
	case r := <-got:
		return r.e, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *Manager) start(id string) (e *Engine, err error) {
	if !m.Owner() {
		return nil, ErrNotOwner
	}
	if _, err := m.Get(id); err != nil {
		return nil, err
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	if e := m.Engine(id); e != nil {
		return e, nil
	}
	// Only now, and counted: what changes from here on is seen at the end.
	m.mu.Lock()
	closing, seen := m.closing, s.changes
	m.mu.Unlock()
	b, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	if closing {
		return nil, errors.New("FrIDE is stopping")
	}
	place := m.places[b.RunsIn]
	if place == nil {
		return nil, fmt.Errorf("this FrIDE cannot run a bucket in %q", b.RunsIn)
	}
	m.set(s, Starting, nil)
	defer func() {
		if err != nil {
			m.set(s, Failed, err)
			log.Printf("bucket %s: %v", id, err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), StartTimeout)
	defer cancel()
	if err := place.Check(ctx); err != nil {
		return nil, err
	}
	st, err := loadState(m.stateDir, id)
	if err != nil {
		return nil, err
	}
	out, err := openLog(m.Files(id).Log())
	if err != nil {
		return nil, err
	}
	keep := func() error { return saveState(m.stateDir, id, st) }
	e, err = m.run(ctx, s, place, b, Launch{Files: m.Files(id), State: &st, Keep: keep, Log: out})
	if err != nil {
		out.Close()
		return nil, err
	}
	fail := func(err error) (*Engine, error) {
		e.Kill()
		<-e.Done
		out.Close()
		return nil, err
	}
	if m.Started != nil {
		if err := m.Started(ctx, e); err != nil {
			return fail(err)
		}
	}
	st.Awake, st.Started = true, time.Now().UTC().Truncate(time.Second)
	if err := keep(); err != nil {
		return fail(err)
	}
	for {
		m.mu.Lock()
		if s.changes == seen {
			s.state, s.err, s.engine, s.late = Awake, nil, e, time.Time{}
			m.mu.Unlock()
			break
		}
		seen = s.changes
		m.mu.Unlock()
		if err := m.bring(s, e); err != nil {
			return fail(err)
		}
	}
	log.Printf("bucket %s: awake", id)
	go m.watch(s, e, out)
	return e, nil
}

// Check says what is missing on this computer for a bucket to run in a place.
func (m *Manager) Check(ctx context.Context, place string) error {
	p := m.places[place]
	if p == nil {
		return fmt.Errorf("this FrIDE cannot run a bucket in %q", place)
	}
	return p.Check(ctx)
}

// run starts the engine of b with the settings and logins of now.
func (m *Manager) run(ctx context.Context, s *slot, place Place, b Bucket, o Launch) (*Engine, error) {
	s.ready.Lock()
	defer s.ready.Unlock()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	o.Bucket, o.Hello = b, Hello{Key: hex.EncodeToString(key), Bucket: b}
	if m.Prepare != nil {
		if err := m.Prepare(ctx, b, &o.Hello); err != nil {
			return nil, err
		}
	}
	p, err := place.Start(ctx, o)
	if err != nil {
		return nil, err
	}
	s.open = accessOf(o.Hello)
	return &Engine{Process: p, Bucket: b.ID, Key: o.Hello.Key, Walled: b.Walled()}, nil
}

// applyFor bounds bringing a running bucket up to its settings.
const applyFor = 2 * time.Minute

// Apply brings a running bucket up to its settings and logins, which have
// just changed: what guards it outside first, then its engine. One that starts
// takes them before it is awake, one that sleeps when it wakes.
//
// Whatever does not get through is tried again (Retry). But if it was to take
// something away from the bucket, the bucket is stopped: what it may use is
// never more than its settings say.
func (m *Manager) Apply(id string) error {
	s := m.slot(id)
	m.mu.Lock()
	s.changes++
	e := s.engine
	m.mu.Unlock()
	if e == nil {
		return nil
	}
	return m.apply(s, e)
}

// Retry tries settings again that did not get through to a running bucket.
func (m *Manager) Retry(e *Engine) {
	s := m.slot(e.Bucket)
	m.mu.Lock()
	due := s.engine == e && !s.late.IsZero() && time.Now().After(s.late)
	m.mu.Unlock()
	if due {
		_ = m.apply(s, e)
	}
}

func (m *Manager) apply(s *slot, e *Engine) error {
	err := m.bring(s, e)
	if err == nil || !errors.Is(err, errStillOpen) {
		m.mu.Lock()
		if s.engine == e && s.state == Awake {
			s.err, s.late = nil, time.Time{}
			if err != nil {
				s.err, s.late = fmt.Errorf("its changed settings are not in force yet: %w", err), time.Now().Add(30*time.Second)
			}
		}
		m.mu.Unlock()
		return err
	}
	s.op.Lock()
	defer s.op.Unlock()
	if m.Engine(e.Bucket) != e {
		return err // ended meanwhile, and a start brings the wall up first
	}
	log.Printf("bucket %s: stopping it: %v", e.Bucket, err)
	m.end(s)
	if e.halt != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if herr := e.halt(ctx); herr != nil {
			err = errors.Join(err, herr)
		}
	}
	m.set(s, Failed, err)
	return err
}

var errStillOpen = errors.New("what was taken away from this bucket could not be closed, so it was stopped")

// bring is one try, or two: with a tool like sbx the second often works.
func (m *Manager) bring(s *slot, e *Engine) error {
	s.ready.Lock()
	defer s.ready.Unlock()
	// Not bound to whoever asked: a window that is closed must not leave it
	// half done.
	ctx, cancel := context.WithTimeout(context.Background(), applyFor)
	defer cancel()
	b, err := m.Get(e.Bucket)
	if err != nil {
		return err
	}
	h := Hello{Bucket: b}
	try := func() error {
		if m.Prepare != nil {
			if err := m.Prepare(ctx, b, &h); err != nil {
				return err
			}
		}
		st, err := loadState(m.stateDir, b.ID)
		if err != nil {
			return err
		}
		told, err := m.places[b.RunsIn].Ready(ctx, Launch{Bucket: b, Files: m.Files(b.ID), State: &st, Hello: h})
		if err != nil || m.Tell == nil {
			return err
		}
		return m.Tell(ctx, e, told)
	}
	if err = try(); err != nil {
		err = try()
	}
	now := accessOf(h)
	if err == nil {
		s.open = now
		return nil
	}
	if s.open.beyond(now) {
		return fmt.Errorf("%w: %w", errStillOpen, err)
	}
	// Some of what is new may be open already.
	s.open.hosts = append(s.open.hosts, now.hosts...)
	s.open.logins = append(s.open.logins, now.logins...)
	return err
}

// watch notices an engine that ends by itself.
func (m *Manager) watch(s *slot, e *Engine, out io.Closer) {
	<-e.Done
	out.Close()
	m.mu.Lock()
	mine := s.engine == e && s.state == Awake && !m.closing // else end or Close is at it
	if mine {
		s.engine = nil
		s.state, s.err = Failed, fmt.Errorf("the engine ended unexpectedly; see %s", m.Files(e.Bucket).Log())
		log.Printf("bucket %s: %v", e.Bucket, s.err)
	}
	m.mu.Unlock()
	if mine && m.Ended != nil {
		m.Ended(e.Bucket)
	}
}

// Stop puts a bucket to sleep: its terminals and stacks end, its files stay.
func (m *Manager) Stop(id string) error {
	if id == Default {
		return errors.New("the bucket default is this FrIDE itself; stop `fride serve` instead")
	}
	if !m.Owner() {
		return ErrNotOwner
	}
	if _, err := m.Get(id); err != nil {
		return err
	}
	s := m.slot(id)
	s.op.Lock()
	defer s.op.Unlock()
	m.end(s)
	st, err := loadState(m.stateDir, id)
	if err != nil {
		return err
	}
	st.Awake = false
	return saveState(m.stateDir, id, st)
}

// end stops the engine of a slot whose op lock is held, by asking, then by
// ending its input, then by killing it.
func (m *Manager) end(s *slot) {
	m.mu.Lock()
	e := s.engine
	if e != nil {
		s.state = Stopping
	} else {
		s.state, s.err = Asleep, nil
	}
	m.mu.Unlock()
	if e == nil {
		return
	}
	if m.AskStop != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stopFor)
		if err := m.AskStop(ctx, e); err != nil {
			log.Printf("bucket %s: asked to stop: %v", e.Bucket, err)
		}
		cancel()
	}
	e.Release()
	select {
	case <-e.Done:
	case <-time.After(10 * time.Second):
		e.Kill()
		<-e.Done
	}
	m.mu.Lock()
	s.state, s.err, s.engine = Asleep, nil, nil
	m.mu.Unlock()
	if m.Ended != nil {
		m.Ended(e.Bucket)
	}
	log.Printf("bucket %s: asleep", e.Bucket)
}

// StartAgain wakes the buckets that were awake when the front last stopped,
// one after the other.
func (m *Manager) StartAgain() {
	if !m.Owner() {
		return
	}
	for _, id := range m.Others() {
		st, err := loadState(m.stateDir, id)
		if err != nil {
			log.Printf("bucket %s: %v", id, err)
			continue
		}
		if st.Awake {
			_, _ = m.start(id) // said in the list and the log
		}
	}
}

// Close ends every engine as the front stops. They are started again with
// the next one (StartAgain), and stacks are left running as they are on every
// restart.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range m.Engines() {
		wg.Go(func() {
			e.Release()
			select {
			case <-e.Done:
			case <-time.After(8 * time.Second):
				e.Kill()
			}
		})
	}
	wg.Wait()
	if m.owner != nil {
		m.owner.Close()
	}
}

// maxLog is where an engine's log is moved to engine.log.1. What is written
// comes from inside the bucket, so it is looked at while it grows.
const maxLog = 4 << 20

type engineLog struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func openLog(path string) (*engineLog, error) {
	l := &engineLog{path: path}
	return l, l.open()
}

func (l *engineLog) open() error {
	fi, err := os.Stat(l.path)
	if err == nil && fi.Size() > maxLog {
		_ = os.Rename(l.path, l.path+".1")
	}
	if l.f, err = os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err != nil {
		return err
	}
	if fi, err = l.f.Stat(); err == nil {
		l.size = fi.Size()
	}
	return err
}

func (l *engineLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return 0, os.ErrClosed
	}
	if l.size > maxLog {
		l.f.Close()
		l.f = nil
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

func (l *engineLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
