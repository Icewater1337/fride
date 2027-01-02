package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Icewater1337/fride/internal/atomicfile"
	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/fleet"
	"github.com/Icewater1337/fride/internal/signin"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
)

// The front's side of buckets (docs/BUCKETS.md): the list, the engines'
// requests, the merged board. The other side, a server that is an engine, is
// engine.go. Without a bucket beside "default" nothing here does anything.

// bucketsState is set on a server that is a front.
type bucketsState struct {
	m       *bucket.Manager
	mirrors *fleet.Mirrors
	client  *http.Client
	stream  *http.Client
	patient *http.Client

	mu    sync.Mutex
	known map[string]*engineView

	keep  *signin.Keeper
	flows map[string]*flow // sign-ins that no bucket has taken yet (logins.go)
	// ending are the logins that are being ended at their servers.
	ending sync.WaitGroup
}

// engineView is what the front knows of a bucket's engine besides its
// address. Everything in it came from the engine.
type engineView struct {
	info    engineInfo
	synced  time.Time // when the engine last answered
	syncing bool      // it is being asked
	// board is the tasks as last seen, nil while they are not known.
	board  []map[string]any
	seen   time.Time     // when the engine last sent it
	asking chan struct{} // closed when the request under way is done
	kept   []byte        // what board.json holds
	saved  time.Time     // when board.json was last written
	used   time.Time     // when somebody last did something in the bucket
	// checked is when its logins were last tried at their servers.
	checked time.Time
	// news is the last piece of its news that went to the companion, and
	// newsOf the run of the engine that counted it.
	news   int64
	newsOf string
}

// EnableBuckets makes this server the front of m's buckets.
func (s *Server) EnableBuckets(m *bucket.Manager, keep *signin.Keeper) {
	dial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	client := func(timeout time.Duration) *http.Client {
		return &http.Client{
			Timeout:   timeout,
			Transport: &http.Transport{DialContext: dial, MaxIdleConnsPerHost: 4, IdleConnTimeout: 60 * time.Second},
			// An engine that redirects would send this server somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	s.buckets = &bucketsState{
		m: m, mirrors: fleet.NewMirrors(nil),
		client: client(8 * time.Second), stream: client(0), patient: client(abortWait),
		known: map[string]*engineView{},
		keep:  keep, flows: map[string]*flow{},
	}
	m.Prepare = s.prepare
	m.Started = func(ctx context.Context, e *bucket.Engine) error {
		// Before anybody uses it: the slots it must keep off.
		return s.syncEngine(ctx, e)
	}
	m.Tell = func(ctx context.Context, e *bucket.Engine, h bucket.Hello) error {
		r := s.buckets.remote(e)
		return r.callCtx(ctx, r.client, "POST", "/engine/bucket", h, nil)
	}
	m.AskStop = func(ctx context.Context, e *bucket.Engine) error {
		r := s.buckets.remote(e)
		return r.callCtx(ctx, r.patient, "POST", "/engine/stop", nil, nil)
	}
	// However an engine ends: its mirrors lead to an address and a key that
	// are not the next one's.
	m.Ended = func(id string) { s.buckets.mirrors.Close(bucketAt(id), "") }
	stack.FleetBusy = s.slotTaken
}

// StopBuckets ends the engines as this server stops.
func (s *Server) StopBuckets() {
	if s.buckets == nil {
		return
	}
	s.dropOldFlows(true)
	s.buckets.mirrors.Close("", "")
	s.buckets.saveBoards(true)
	s.buckets.m.Close()
	// Logins that end now, for as long as somebody waits for this to stop.
	ended := make(chan struct{})
	go func() { s.buckets.ending.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
	}
}

func (b *bucketsState) remote(e *bucket.Engine) remote {
	return remote{name: "bucket " + e.Bucket, addr: e.Dial, key: e.Key, bucket: e.Bucket,
		client: b.client, stream: b.stream, patient: b.patient}
}

// errAsleep: the bucket's engine does not run. Reading never wakes it: a
// board that polls would keep every bucket awake.
var errAsleep = errors.New("asleep")

func (s *Server) bucketRemote(id string) (remote, error) {
	if s.buckets == nil {
		return remote{}, fmt.Errorf("this FrIDE has no buckets")
	}
	if _, err := s.buckets.m.Get(id); err != nil {
		return remote{}, err
	}
	e := s.buckets.m.Engine(id)
	if e == nil {
		return remote{}, fmt.Errorf("the bucket %s is %w — start it first", id, errAsleep)
	}
	return s.buckets.remote(e), nil
}

func (b *bucketsState) view(id string) *engineView {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.viewLocked(id)
}

func (b *bucketsState) viewLocked(id string) *engineView {
	v := b.known[id]
	if v == nil {
		v = &engineView{used: time.Now()}
		b.known[id] = v
	}
	return v
}

// use notes that somebody works in a bucket, which keeps it awake. A page left
// open is not somebody: what it polls does not count.
func (b *bucketsState) use(id string) {
	b.mu.Lock()
	b.viewLocked(id).used = time.Now()
	b.mu.Unlock()
}

// usedBucket sees every request that is about to be passed on to an engine.
func (s *Server) usedBucket(id string, r *http.Request) {
	if id == "" || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return
	}
	s.buckets.use(id)
	if strings.HasSuffix(r.URL.Path, "/stack/up") {
		s.refreshSlots(id)
	}
}

// refreshSlots brings everybody's knowledge of the slots up to now, before a
// stack takes one: what the last round said is a few seconds old. The one that
// is about to take a slot is told last, and so knows of all others.
func (s *Server) refreshSlots(last string) {
	if s.buckets == nil {
		return
	}
	// Somebody waits for this: an engine that does not answer at once is
	// taken by its last word.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sync1 := func(e *bucket.Engine) {
		if err := s.syncEngine(ctx, e); err != nil {
			log.Printf("%v", err)
		}
	}
	var wg sync.WaitGroup
	for _, e := range s.buckets.m.Engines() {
		if e.Bucket != last {
			wg.Go(func() { sync1(e) })
		}
	}
	wg.Wait()
	if e := s.buckets.m.Engine(last); e != nil {
		sync1(e)
	}
}

// ---------------------------------------------------------------- what engines report

// engineSync is what the front tells a running engine every few seconds.
type engineSync struct {
	// Busy are the slots held outside the bucket, by who holds them.
	Busy map[int]string `json:"busy"`
	// News is the last piece of the companion's news the front has had.
	News int64 `json:"news,omitempty"`
}

// engineInfo is what the engine answers.
type engineInfo struct {
	Version string        `json:"version"`
	Working int           `json:"working"` // agent sessions mid-turn
	Waiting int           `json:"waiting"` // … waiting for input
	Stacks  int           `json:"stacks"`  // running
	Busy    bool          `json:"busy"`    // something else is under way: cloning, a supervising orchestrator
	Slots   []stack.Entry `json:"slots"`
	Repos   []engineRepo  `json:"repos"`
	// Problems are secrets the engine could not hand on, and why.
	Problems []string `json:"problems,omitempty"`
	// News is for the companion, until the front says that it has it.
	News []engineNews `json:"news,omitempty"`
}

// engineRepo is a repository of a bucket and how far its clone is.
type engineRepo struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	State string `json:"state"` // "cloning", "ready", "failed"
	Error string `json:"error,omitempty"`
}

// syncEngine exchanges the state both sides need of each other.
func (s *Server) syncEngine(ctx context.Context, e *bucket.Engine) error {
	held := s.peerSlots()
	m := maps.Clone(held)
	if m == nil {
		m = map[int]string{}
	}
	for _, r := range stack.Registry(s.cfg) {
		m[r.K] = r.Name
	}
	s.addBucketSlots(m, e.Bucket)
	// A bucket learns that a slot is taken, not by whom: the names of tasks
	// are other buckets' business.
	busy := map[int]string{}
	for k := range m {
		busy[k] = "outside this bucket"
	}
	var info engineInfo
	r := s.buckets.remote(e)
	if err := r.callCtx(ctx, r.client, "POST", "/engine/sync", engineSync{Busy: busy, News: s.buckets.hadNews(e)}, &info); err != nil {
		return err
	}
	if len(info.Repos) > maxRepos {
		info.Repos = info.Repos[:maxRepos]
	}
	if len(info.Problems) > maxProblems {
		info.Problems = info.Problems[:maxProblems]
	}
	for i, p := range info.Problems {
		// An engine's words reach terminals: no escape sequences in them (#390).
		p = strings.Map(func(r rune) rune {
			if r != '\t' && unicode.IsControl(r) {
				return -1
			}
			return r
		}, p)
		info.Problems[i] = p
		if r := []rune(p); len(r) > 500 {
			info.Problems[i] = string(r[:500]) + "…"
		}
	}
	b := s.buckets
	b.mu.Lock()
	v := b.viewLocked(e.Bucket)
	if info.Working > 0 || info.Stacks > 0 || info.Busy {
		v.used = time.Now()
	}
	s.relayNews(e, v, info.News)
	info.News = nil // no business of the UI
	v.info, v.synced = info, time.Now()
	b.mu.Unlock()
	return nil
}

// hadNews is the last piece of an engine's news the companion has had.
func (b *bucketsState) hadNews(e *bucket.Engine) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v := b.viewLocked(e.Bucket); v.newsOf == e.Key {
		return v.news
	}
	return 0
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// maxRepos is how many repositories of a bucket are listed.
const maxRepos = 200

// maxProblems is how many of its problems are.
const maxProblems = 50

// addBucketSlots adds to m the slots that the awake buckets except one hold.
//
// What a bucket holds is its own word, so it counts for no more than it has
// to. A slot that does not exist or that somebody else holds is ignored. And a
// walled bucket has a network of its own, where no port of ours is in the way:
// its slots are kept free only so that they can be mirrored here, and only as
// long as another one is left. So no bucket can keep the others from starting
// a stack by claiming all slots.
func (s *Server) addBucketSlots(m map[int]string, except string) {
	if s.buckets == nil {
		return
	}
	walled := map[int]string{}
	slots := s.cfg.Settings.Slots()
	engines := s.buckets.m.Engines()
	slices.SortStableFunc(engines, func(a, b *bucket.Engine) int { // those that count first
		return cmp.Compare(btoi(a.Walled), btoi(b.Walled))
	})
	for _, e := range engines {
		if e.Bucket == except {
			continue
		}
		into := m
		if e.Walled {
			into = walled
		}
		s.buckets.mu.Lock()
		for _, sl := range s.buckets.viewLocked(e.Bucket).info.Slots {
			if sl.K >= 1 && sl.K <= slots && m[sl.K] == "" && walled[sl.K] == "" {
				into[sl.K] = "@" + e.Bucket + "/" + sl.Name
			}
		}
		s.buckets.mu.Unlock()
	}
	free := slots
	own := stack.Registry(s.cfg)
	for k := 1; k <= slots; k++ {
		if m[k] != "" || walled[k] != "" || slices.ContainsFunc(own, func(e stack.Entry) bool { return e.K == k }) {
			free--
		}
	}
	if free > 0 {
		maps.Copy(m, walled)
	}
}

// syncEvery is how often the front and its engines exchange their state. An
// engine that has not heard from the front for deafTicks of its own rounds
// ends by itself (engine.go).
const syncEvery = 5 * time.Second

// runBuckets keeps in touch with the engines and puts idle ones to sleep.
func (s *Server) runBuckets() {
	go s.buckets.m.StartAgain()
	go func() {
		for {
			s.buckets.m.Expire(time.Now())
			time.Sleep(24 * time.Hour)
		}
	}()
	for range time.Tick(syncEvery) {
		s.dropOldFlows(false)
		for _, e := range s.buckets.m.Engines() {
			go s.lookAfter(e)
		}
		s.buckets.saveBoards(false)
	}
}

// lookAfter is one round for one engine. Each has its own, so that one that
// hangs is nobody else's trouble.
func (s *Server) lookAfter(e *bucket.Engine) {
	b := s.buckets
	b.mu.Lock()
	v := b.viewLocked(e.Bucket)
	busy := v.syncing
	v.syncing = true
	b.mu.Unlock()
	if busy {
		return
	}
	defer func() {
		b.mu.Lock()
		v.syncing = false
		b.mu.Unlock()
	}()
	if err := s.syncEngine(context.Background(), e); err != nil {
		log.Printf("%v", err)
		return
	}
	b.askBoard(e, syncEvery)
	b.m.Retry(e)
	s.freshLogins(e)
	s.idleStop(e)
}

func (s *Server) idleStop(e *bucket.Engine) {
	b, err := s.buckets.m.Get(e.Bucket)
	if err != nil || b.IdleStop() == 0 {
		return
	}
	s.buckets.mu.Lock()
	idle := time.Since(s.buckets.viewLocked(e.Bucket).used) > b.IdleStop()
	s.buckets.mu.Unlock()
	if !idle {
		return
	}
	// Asked only now, as the engine has to look at processes for it: is
	// something quiet still running in one of its terminals?
	var ans struct {
		Idle bool `json:"idle"`
	}
	if err := s.buckets.remote(e).call("POST", "/engine/idle", nil, &ans); err != nil || !ans.Idle {
		s.buckets.use(e.Bucket)
		return
	}
	log.Printf("bucket %s: idle for %s, putting it to sleep", b.ID, b.IdleStop())
	go func() {
		if err := s.buckets.m.Stop(b.ID); err != nil {
			log.Printf("bucket %s: %v", b.ID, err)
		}
	}()
}

// ---------------------------------------------------------------- the board

// bucketBoard is the tasks of every bucket beside "default". Those of a
// bucket that sleeps are shown as they were last seen, marked asleep.
func (s *Server) bucketBoard() []map[string]any {
	if s.buckets == nil {
		return nil
	}
	ids := s.buckets.m.Others()
	parts := make([][]map[string]any, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { parts[i] = s.boardOf(id) })
	}
	wg.Wait()
	var out []map[string]any
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// A board is asked for again when somebody looks, but the looking does not
// wait for long: the last known one is a few seconds old at most.
const (
	boardPatience = 700 * time.Millisecond
	boardStale    = 30 * time.Second
)

// askBoard fetches the tasks of an engine and waits up to wait for them. Only
// one request is under way at a time.
func (b *bucketsState) askBoard(e *bucket.Engine, wait time.Duration) {
	b.mu.Lock()
	v := b.viewLocked(e.Bucket)
	done := v.asking
	if done == nil {
		done = make(chan struct{})
		v.asking = done
		go func() {
			var tasks []json.RawMessage
			err := b.remote(e).call("GET", "/api/tasks", nil, &tasks)
			board := checkedBoard(tasks)
			b.mu.Lock()
			if err == nil {
				v.board, v.seen = board, time.Now()
			}
			v.asking = nil
			b.mu.Unlock()
			close(done)
		}()
	}
	b.mu.Unlock()
	select {
	case <-done:
	case <-time.After(wait):
	}
}

func (s *Server) boardOf(id string) []map[string]any {
	b := s.buckets
	e := b.m.Engine(id)
	if e != nil {
		b.askBoard(e, boardPatience)
	}
	b.mu.Lock()
	v := b.viewLocked(id)
	board := b.boardLocked(id, v)
	awake := e != nil && time.Since(v.seen) < boardStale
	b.mu.Unlock()
	out := make([]map[string]any, 0, len(board))
	for _, t := range board {
		c := maps.Clone(t)
		c["node"], c["nodeSelf"], c["bucket"] = bucketAt(id), false, id
		if !awake {
			c["asleep"] = true
			quiet(c)
		}
		out = append(out, c)
	}
	return out
}

// quiet takes from a task what only a running engine can have.
func quiet(t map[string]any) {
	t["attention"] = false
	for _, k := range []string{"waiting", "working", "stack", "terminals"} {
		delete(t, k)
	}
}

// boardLocked is the bucket's tasks as far as they are known.
func (b *bucketsState) boardLocked(id string, v *engineView) []map[string]any {
	if v.board != nil {
		return v.board
	}
	board, raw, err := readBoard(b.m.Files(id).Board())
	if err != nil {
		// Shown as empty, but never written down as that.
		log.Printf("bucket %s: its board: %v", id, err)
		return nil
	}
	if b.m.Owner() { // else another server writes it, and it changes
		v.board, v.kept = board, raw
	}
	return board
}

// maxBoard is how many tasks of one bucket the board shows, and maxTask how
// much there may be to one.
const (
	maxBoard = 1000
	maxTask  = 64 << 10
)

// checkedBoard keeps the entries of an engine's task list that are tasks. They
// go through the type a task here has: the UI draws all buckets in one go, and
// one field of an unexpected shape would take the others' cards down with it.
// The slug becomes part of addresses, so it is checked like a local one's.
func checkedBoard(tasks []json.RawMessage) []map[string]any {
	out := []map[string]any{}
	for _, raw := range tasks {
		v := taskView{Task: &store.Task{}}
		if len(out) == maxBoard || len(raw) > maxTask || json.Unmarshal(raw, &v) != nil ||
			v.Task == nil || store.ValidateSlug(v.Slug) != nil {
			continue
		}
		if v.Name == "" {
			v.Name = v.Slug
		}
		if !store.ValidStatus(v.Status) {
			v.Status = store.StatusOpen
		}
		v.Terminals = nil
		out = append(out, toMap(&v))
	}
	return out
}

func readBoard(path string) (board []map[string]any, raw []byte, err error) {
	raw, err = os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []map[string]any{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var tasks []json.RawMessage
	if err := json.Unmarshal(raw, &tasks); err != nil {
		return nil, nil, err
	}
	return checkedBoard(tasks), raw, nil
}

// saveBoards writes down the boards seen that changed, for when their buckets
// sleep: every half minute, and all of them at the end. Only the server that
// runs the engines has any to write.
func (b *bucketsState) saveBoards(all bool) {
	if !b.m.Owner() {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, v := range b.known {
		if v.board == nil || (!all && time.Since(v.saved) < 30*time.Second) {
			continue
		}
		if _, err := os.Stat(b.m.Files(id).Settings()); err != nil {
			delete(b.known, id) // the bucket is gone
			continue
		}
		still := make([]map[string]any, 0, len(v.board))
		for _, t := range v.board {
			c := maps.Clone(t)
			quiet(c)
			still = append(still, c)
		}
		now, err := json.Marshal(still)
		if err != nil || bytes.Equal(now, v.kept) {
			continue
		}
		v.saved = time.Now()
		if err := atomicfile.Write(b.m.Files(id).Board(), now, 0o600); err != nil {
			log.Printf("bucket %s: %v", id, err)
			continue
		}
		v.kept = now
	}
}

// hasBuckets reports whether there is a bucket beside "default".
func (s *Server) hasBuckets() bool { return s.buckets != nil && len(s.buckets.m.Others()) > 0 }

// ---------------------------------------------------------------- the API

// bucketView is a bucket as the API shows it.
type bucketView struct {
	bucket.View
	Info *engineInfo `json:"info,omitempty"`
	// Tasks is how many tasks it holds, as far as is known while it sleeps.
	Tasks int    `json:"tasks"`
	Label string `json:"label"`
	// Logins is how its git logins stand, by identity id.
	Logins map[string]loginView `json:"logins,omitempty"`
	// Secrets is how many others it has.
	Secrets int `json:"secrets,omitempty"`
}

func (s *Server) bucketView(v bucket.View) bucketView {
	out := bucketView{View: v, Label: v.Label()}
	if v.ID == bucket.Default {
		if l, err := s.st.List(); err == nil {
			out.Tasks = len(l)
		}
		return out
	}
	out.Logins = s.loginViews(v.Bucket)
	if l, err := s.secretInfos(v.ID); err != nil {
		out.Error = cmp.Or(out.Error, err.Error())
	} else {
		out.Secrets = len(l)
	}
	s.buckets.mu.Lock()
	defer s.buckets.mu.Unlock()
	k := s.buckets.viewLocked(v.ID)
	out.Tasks = len(s.buckets.boardLocked(v.ID, k))
	if v.State == bucket.Awake {
		if !k.synced.IsZero() && time.Since(k.synced) > boardStale && out.Error == "" {
			out.Error = "it does not answer"
		}
		info := k.info
		out.Info = &info
	}
	return out
}

func (s *Server) findBucket(id string) (bucketView, bool) {
	for _, v := range s.buckets.m.List() {
		if v.ID == id {
			return s.bucketView(v), true
		}
	}
	return bucketView{}, false
}

// handleBuckets serves /api/buckets and /api/buckets/<id>[/start|/stop].
func (s *Server) handleBuckets(w http.ResponseWriter, r *http.Request) {
	m := s.buckets.m
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/buckets"), "/")
	id, action, _ := strings.Cut(rest, "/")
	if what, ok := strings.CutPrefix(action, "logins/"); ok {
		s.handleLogins(w, r, id, what)
		return
	}
	if action == "secrets" {
		s.handleSecrets(w, r, id)
		return
	}
	if id == "" {
		switch r.Method {
		case http.MethodGet:
			out := []bucketView{}
			for _, v := range m.List() {
				out = append(out, s.bucketView(v))
			}
			writeJSON(w, 200, map[string]any{"buckets": out, "runsHere": m.Owner(), "companion": s.companion != nil})
		case http.MethodPost:
			s.createBucket(w, r)
		default:
			writeErr(w, 405, fmt.Errorf("method not allowed"))
		}
		return
	}
	v, ok := s.findBucket(id)
	if !ok {
		writeErr(w, 404, fmt.Errorf("no bucket %q", id))
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, v)

	case action == "" && r.Method == http.MethodPatch:
		s.changeBucket(w, r, v.Bucket)

	case action == "" && r.Method == http.MethodDelete:
		s.deleteBucket(w, r, v)

	case action == "start" && r.Method == http.MethodPost:
		if r.URL.Query().Get("new") == "1" { // its machine is gone
			if err := m.Renew(id); err != nil {
				writeErr(w, 400, err)
				return
			}
			s.buckets.forget(id)
		}
		if _, err := m.Start(r.Context(), id); err != nil {
			writeErr(w, 502, err)
			return
		}
		s.buckets.use(id)
		v, _ = s.findBucket(id)
		writeJSON(w, 200, v)

	case action == "use" && r.Method == http.MethodPost:
		// The UI says so while somebody reads: reading alone is only GETs.
		s.buckets.use(id)
		writeJSON(w, 200, map[string]bool{"ok": true})

	case action == "stop" && r.Method == http.MethodPost:
		s.boardOf(id) // as it is now, for while it sleeps
		if err := m.Stop(id); err != nil {
			writeErr(w, 400, err)
			return
		}
		s.buckets.saveBoards(true)
		v, _ = s.findBucket(id)
		writeJSON(w, 200, v)

	default:
		writeErr(w, 404, fmt.Errorf("no route for %s %s", r.Method, r.URL.Path))
	}
}

// createBucket: POST /api/buckets with a bucket's settings.
func (s *Server) createBucket(w http.ResponseWriter, r *http.Request) {
	var req struct {
		bucket.Bucket
		// Signins are the sign-ins to take the logins from, by identity id.
		Signins map[string]string `json:"signins"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	b := req.Bucket
	if b.ID == "" {
		if b.ID = s.freeID(b.Title); b.ID == "" {
			writeErr(w, 400, fmt.Errorf("the bucket needs a name"))
			return
		}
	}
	logins := map[string]signin.Login{}
	var back []func()
	defer func() {
		for _, b := range back {
			b()
		}
	}()
	for i := range b.Git.Identities {
		id := &b.Git.Identities[i]
		from := req.Signins[id.ID]
		if from == "" {
			continue
		}
		l, undo, err := s.takeLogin(from, id)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		back = append(back, undo)
		logins[id.ID] = l
	}
	if err := b.Validate(); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.buckets.m.Check(r.Context(), b.RunsIn); err != nil {
		ans := map[string]any{"error": err.Error()}
		var needs bucket.Needs
		if errors.As(err, &needs) {
			ans["needs"] = needs
		}
		writeJSON(w, 409, ans)
		return
	}
	if r.URL.Query().Get("check") != "" { // only whether it could be made
		if err := s.buckets.m.Fits(b); err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if err := s.buckets.m.Create(b); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.buckets.forget(b.ID) // what is known of an earlier one with this id
	s.buckets.keep.Forget(b.ID)
	for id, l := range logins {
		if err := s.buckets.keep.Set(b.ID, id, l); err != nil {
			// All of it or nothing.
			if derr := s.buckets.m.Discard(b.ID); derr != nil {
				err = errors.Join(err, derr)
			}
			s.buckets.keep.Forget(b.ID)
			writeErr(w, 500, err)
			return
		}
	}
	back = nil
	v, _ := s.findBucket(b.ID)
	writeJSON(w, 201, v)
}

// deleteBucket: DELETE /api/buckets/<id>?confirm=<its name>. It goes into the
// trash without its logins.
func (s *Server) deleteBucket(w http.ResponseWriter, r *http.Request, v bucketView) {
	if c := r.URL.Query().Get("confirm"); c == "" || c != v.ID && c != v.Title {
		writeErr(w, 400, fmt.Errorf("type the bucket's name, %s, to delete it", v.Label))
		return
	}
	s.boardOf(v.ID) // what it holds now, for the trash to say
	if n, ok := s.findBucket(v.ID); ok {
		v = n
	}
	var ids []string
	for _, id := range v.Git.Identities {
		ids = append(ids, id.ID)
	}
	logins := s.buckets.keep.Take(v.ID, ids)
	d, err := s.buckets.m.Delete(v.ID, v.Tasks)
	s.buckets.keep.Forget(v.ID)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	s.buckets.forget(v.ID)
	for _, id := range v.Git.Identities {
		s.endLogin(serverOf(id), logins[id.ID])
	}
	writeJSON(w, 200, d)
}

// handleDeletedBuckets: GET /api/deleted-buckets, POST …/<entry>/restore,
// DELETE …/<entry> for good.
func (s *Server) handleDeletedBuckets(w http.ResponseWriter, r *http.Request) {
	m := s.buckets.m
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/deleted-buckets"), "/")
	entry, action, _ := strings.Cut(rest, "/")
	switch {
	case entry == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"buckets": m.DeletedBuckets()})
	case entry != "" && action == "restore" && r.Method == http.MethodPost:
		id, err := m.Restore(entry)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		s.buckets.forget(id)
		v, _ := s.findBucket(id)
		writeJSON(w, 200, v)
	case entry != "" && action == "" && r.Method == http.MethodDelete:
		if err := m.Purge(entry); err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeErr(w, 404, fmt.Errorf("no route for %s %s", r.Method, r.URL.Path))
	}
}

// forget drops what the front knows of a bucket's tasks.
func (b *bucketsState) forget(id string) {
	b.mu.Lock()
	delete(b.known, id)
	b.mu.Unlock()
}

// changeBucket: PATCH /api/buckets/<id>. A field that is not named stays.
func (s *Server) changeBucket(w http.ResponseWriter, r *http.Request, b bucket.Bucket) {
	id := b.ID
	b, err := patched(b, io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if saved, err := s.saveBucket(b); err != nil {
		writeErr(w, saveCode(saved), err)
		return
	}
	v, _ := s.findBucket(id)
	writeJSON(w, 200, v)
}

// saveBucket changes a bucket's settings, those of a running one too. An error
// with saved set is the running one's, which has not taken them (yet).
func (s *Server) saveBucket(b bucket.Bucket) (saved bool, err error) {
	if err := s.buckets.m.Save(b); err != nil {
		return false, err
	}
	if err := s.buckets.m.Apply(b.ID); err != nil {
		return true, fmt.Errorf("saved, but the running bucket did not take it: %w", err)
	}
	return true, nil
}

func saveCode(saved bool) int {
	if saved {
		return http.StatusBadGateway
	}
	return http.StatusBadRequest
}

// patched is b with the fields of a JSON object replaced, each as a whole:
// decoding over b itself would mix a new list with the old one's entries.
func patched(b bucket.Bucket, patch io.Reader) (bucket.Bucket, error) {
	old, err := json.Marshal(b)
	if err != nil {
		return b, err
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(old, &fields); err != nil {
		return b, err
	}
	if err := json.NewDecoder(patch).Decode(&fields); err != nil {
		return b, err
	}
	merged, err := json.Marshal(fields)
	if err != nil {
		return b, err
	}
	out := bucket.Bucket{}
	if err := json.Unmarshal(merged, &out); err != nil {
		return b, err
	}
	out.ID, out.RunsIn, out.Created = b.ID, b.RunsIn, b.Created
	// Each login has a commit identity of its own, which counts before the
	// bucket's. Those that were the bucket's go on being it, or a corrected
	// address would never reach a commit.
	if out.Commit != b.Commit {
		out.Git.Identities = slices.Clone(out.Git.Identities)
		for i := range out.Git.Identities {
			if id := &out.Git.Identities[i]; id.Name == b.Commit.Name && id.Email == b.Commit.Email {
				id.Name, id.Email = out.Commit.Name, out.Commit.Email
			}
		}
	}
	return out, nil
}
