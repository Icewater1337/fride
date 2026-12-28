package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/fleet"
	"github.com/Icewater1337/fride/internal/move"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/task"
	"github.com/Icewater1337/fride/internal/trash"
)

// fleetState is this server's membership in the user's fleet of computers.
//
// The browser only ever talks to its own computer's server, on localhost, with
// the usual Host/Origin checks. Everything that concerns another computer is
// forwarded by this server, server to server, over the network. On the fleet
// listener fleet.Guard admits only devices of the same user — but any of them,
// including a phone or a laptop whose browser has some web page open. A page
// can send requests to a node's tailnet address, and with DNS rebinding read
// the answers. fleetGuard is what keeps browsers out: it admits only the
// requests a FrIDE server makes (see fleet.Host).
type fleetState struct {
	net     fleet.Network
	name    string
	client  *http.Client // JSON calls, short timeout
	stream  *http.Client // archives and proxied requests, no overall timeout
	patient *http.Client // aborts, which may have to wait out a finish on the target
	mirrors *fleet.Mirrors

	mu      sync.Mutex
	peers   []fleet.Peer
	peersAt time.Time
	// slots other computers hold: slot -> "computer/task". Ports are base+slot
	// everywhere, so a slot in use on one computer is avoided on the others —
	// otherwise opening a remote stack here would collide with a local one.
	slots   map[int]string
	slotsAt time.Time
}

// abortWait bounds an abort's wait for a finish still running on the target. It
// only has to outlast move.Finish and task.Arrived, which hold the import lock.
const abortWait = 10 * time.Minute

// StartFleet joins the fleet: it serves this computer's API to the user's
// other computers over n, and lets this computer reach theirs.
func (s *Server) StartFleet(n fleet.Network, name string) error {
	f := &fleetState{
		net: n, name: fleet.CleanName(name),
		client:  fleet.HTTPClient(n, 8*time.Second),
		stream:  fleet.HTTPClient(n, 0),
		patient: fleet.HTTPClient(n, abortWait),
		mirrors: fleet.NewMirrors(n),
		slots:   map[int]string{},
	}
	s.fleet = f
	ln, err := n.Listen(fleet.Port)
	if err != nil {
		return fmt.Errorf("fleet: listening: %w", err)
	}
	srv := &http.Server{Handler: fleet.Guard(n, fleetGuard(s.fleetRoutes())), ReadHeaderTimeout: 15 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("fleet: %v", err)
		}
	}()
	stack.FleetBusy = s.slotTaken
	log.Printf("fleet: this computer is %q (%s network)", f.name, n.State().Kind)
	return nil
}

// StopFleet leaves the fleet: mirrors close and the node leaves the network.
func (s *Server) StopFleet() {
	if s.fleet == nil {
		return
	}
	s.fleet.mirrors.Close("", "")
	_ = s.fleet.net.Close()
}

// fleetGuard admits only the requests one FrIDE server sends another: Host
// fleet.Host, and no Origin. A browser cannot send them. Its Host is the host
// and port it was pointed at — a tailnet address or name, or under DNS
// rebinding the attacker's own domain — and since this listener is never on
// port 80 that is never the bare "fride". It also adds an Origin to every
// cross-origin request and every WebSocket handshake. Handlers decode JSON
// whatever the Content-Type, so without this a blind no-cors POST would do.
func fleetGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != fleet.Host {
			http.Error(w, "forbidden: unexpected Host header", http.StatusForbidden)
			return
		}
		if r.Header.Get("Origin") != "" {
			http.Error(w, "forbidden: browser requests are not served to the fleet", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// fleetRoutes is what other computers of the fleet may call: the API (so the
// UI on any computer can work with this one's tasks) and the fleet's own
// endpoints. No static UI and no orchestrator: those stay local.
func (s *Server) fleetRoutes() http.Handler {
	mux := http.NewServeMux()
	s.fleetTo(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), overFleet{}, true)))
	})
}

// fleetTo adds what a computer of the fleet and a bucket's engine answer alike.
func (s *Server) fleetTo(mux *http.ServeMux) {
	s.apiRoutes(mux)
	mux.HandleFunc("/fleet/info", s.handleFleetInfo)
	mux.Handle("/fleet/tunnel", fleet.TunnelHandler(s.portAllowed))
	mux.HandleFunc("/fleet/import/check", s.handleImportCheck)
	mux.HandleFunc("/fleet/import/has", s.handleImportHas)
	mux.HandleFunc("/fleet/import/prepare", s.handleImportPrepare)
	mux.HandleFunc("/fleet/import/finish", s.handleImportFinish)
	mux.HandleFunc("/fleet/import/abort", s.handleImportAbort)
	mux.HandleFunc("/fleet/import/look", s.handleImportLook)
	mux.HandleFunc("/fleet/import/start", s.handleImportStart)
}

// localFleetRoutes are the browser-facing fleet endpoints on localhost.
func (s *Server) localFleetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/fleet", s.handleFleet)
	mux.HandleFunc("/api/fleet/tasks", s.handleFleetTasks)
	mux.HandleFunc("/api/fleet/mirror", s.handleMirror)
	mux.HandleFunc("/api/fleet/slots", s.handleFleetSlots)
	mux.HandleFunc("/api/node/", s.handleNodeProxy)
}

func (s *Server) selfName() string {
	if s.fleet == nil {
		return ""
	}
	return s.fleet.name
}

// peersList returns the other computers, cached for a few seconds: the board
// asks on every refresh.
func (f *fleetState) peersList() []fleet.Peer {
	f.mu.Lock()
	if time.Since(f.peersAt) < 5*time.Second {
		p := f.peers
		f.mu.Unlock()
		return p
	}
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ps, err := f.net.Peers(ctx)
	if err != nil {
		ps = nil
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	f.mu.Lock()
	f.peers, f.peersAt = ps, time.Now()
	f.mu.Unlock()
	return ps
}

func (f *fleetState) peer(name string) (fleet.Peer, error) {
	for _, p := range f.peersList() {
		if p.Name == name {
			if !p.Online {
				return p, fmt.Errorf("%s is offline", name)
			}
			return p, nil
		}
	}
	return fleet.Peer{}, fmt.Errorf("no computer %q in the fleet", name)
}

// remote is another computer as requests are passed on to it (remote.go).
func (f *fleetState) remote(p fleet.Peer) remote {
	return remote{name: p.Name, addr: p.Addr, client: f.client, stream: f.stream, patient: f.patient}
}

// call does a JSON request against another computer.
func (f *fleetState) call(p fleet.Peer, method, path string, in, out any) error {
	return f.remote(p).call(method, path, in, out)
}

// callWith is call with a client of the caller's choosing (f.stream has no timeout).
func (f *fleetState) callWith(c *http.Client, p fleet.Peer, method, path string, in, out any) error {
	return f.remote(p).callWith(c, method, path, in, out)
}

// abortKept asks the target to drop an incoming task, and reports whether it
// refused because the task is already registered there.
func (f *fleetState) abortKept(p fleet.Peer, slug string) bool { return f.remote(p).abortKept(slug) }

func decodeResponse(who string, resp *http.Response, out any) error {
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s: %s", who, e.Error)
		}
		return fmt.Errorf("%s: %s %s", who, resp.Status, strings.TrimSpace(string(b)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// ---------------------------------------------------------------- local API

func (s *Server) handleFleet(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		out := map[string]any{"enabled": false}
		if m := s.mirrored(r); len(m) > 0 { // a bucket's
			out["mirrors"] = m
		}
		writeJSON(w, 200, out)
		return
	}
	writeJSON(w, 200, map[string]any{
		"enabled": true,
		"self":    s.fleet.name,
		"state":   s.fleet.net.State(),
		"peers":   s.fleet.peersList(),
		"mirrors": s.mirrored(r),
	})
}

// handleFleetTasks is the board across computers and buckets: this FrIDE's
// tasks, those of its buckets and every online computer's, each marked with
// the address it lives at.
func (s *Server) handleFleetTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.st.List()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	self := s.selfName()
	out := []map[string]any{}
	for _, t := range tasks {
		v := s.view(t, false)
		m := toMap(v)
		m["node"], m["nodeSelf"] = self, true
		if s.hasBuckets() {
			m["bucket"] = bucket.Default
		}
		out = append(out, m)
	}
	if !fromPanel(r) {
		out = append(out, s.bucketBoard()...)
	}
	if s.fleet != nil {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, p := range s.fleet.peersList() {
			if !p.Online {
				continue
			}
			wg.Add(1)
			go func(p fleet.Peer) {
				defer wg.Done()
				var remote []map[string]any
				if err := s.fleet.call(p, "GET", "/api/tasks", nil, &remote); err != nil {
					return
				}
				mu.Lock()
				for _, t := range remote {
					t["node"], t["nodeSelf"] = p.Name, false
					out = append(out, t)
				}
				mu.Unlock()
			}(p)
		}
		wg.Wait()
	}
	writeJSON(w, 200, out)
}

func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

// handleNodeProxy forwards /api/node/<address>/<rest> to /api/<rest> of the
// computer or bucket at that address (remote.go), so the UI addresses any
// task the same way. This server's own address is served here directly.
func (s *Server) handleNodeProxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/node/")
	at, path, _ := strings.Cut(rest, "/")
	if err := cleanRest(path); err != nil {
		writeErr(w, 400, err)
		return
	}
	if s.isSelf(at) {
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/api/" + path
		s.localAPI.ServeHTTP(w, r2)
		return
	}
	to, err := s.remote(at)
	if err != nil {
		writeErr(w, remoteErrStatus(err), err)
		return
	}
	s.usedBucket(to.bucket, r)
	to.proxy(w, r, "/api/"+path)
}

// remoteErrStatus is how an address that cannot be reached is answered.
func remoteErrStatus(err error) int {
	switch {
	case errors.Is(err, errAsleep):
		return http.StatusConflict
	case errors.Is(err, errNoFleet):
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

// mirrors is where the ports of a remote's tasks are mirrored from: a bucket
// is not reached over the fleet's network, and needs no fleet.
func (s *Server) mirrors(to remote) *fleet.Mirrors {
	if to.bucket != "" {
		return s.buckets.mirrors
	}
	return s.fleet.mirrors
}

// allMirrors is the mirrors a request may see and close.
func (s *Server) allMirrors(r *http.Request) []*fleet.Mirrors {
	var out []*fleet.Mirrors
	if s.fleet != nil && s.fleet.mirrors != nil {
		out = append(out, s.fleet.mirrors)
	}
	if s.buckets != nil && !fromPanel(r) {
		out = append(out, s.buckets.mirrors)
	}
	return out
}

func (s *Server) mirrored(r *http.Request) []fleet.Mirror {
	out := []fleet.Mirror{}
	for _, ms := range s.allMirrors(r) {
		out = append(out, ms.List()...)
	}
	return out
}

// maxMirrored is how many ports of one task are mirrored at most.
const maxMirrored = 64

// handleMirror opens (POST) or closes (DELETE) the running stack of another
// computer or a bucket on this computer's localhost, port for port.
func (s *Server) handleMirror(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil && !s.hasBuckets() {
		writeErr(w, 400, errNoFleet)
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, s.mirrored(r))
	case http.MethodPost:
		var req struct {
			Node string `json:"node"`
			Task string `json:"task"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if s.isSelf(req.Node) {
			writeErr(w, 400, fmt.Errorf("the stack of %s runs here already", req.Task))
			return
		}
		if err := mayReach(r, req.Node); err != nil {
			writeErr(w, http.StatusForbidden, err)
			return
		}
		to, err := s.remote(req.Node)
		if err != nil {
			writeErr(w, remoteErrStatus(err), err)
			return
		}
		var st stack.Status
		if err := to.call("GET", "/api/tasks/"+url.PathEscape(req.Task)+"/stack", nil, &st); err != nil {
			writeErr(w, 502, err)
			return
		}
		var ports []int
		for _, sv := range st.Services {
			// The ports are the other side's word. The low ones are never a
			// stack's, and a stack has not hundreds.
			if sv.Own && sv.Running && sv.Port >= 1024 && sv.Port <= 65535 && len(ports) < maxMirrored {
				ports = append(ports, sv.Port)
			}
		}
		if len(ports) == 0 {
			writeErr(w, 400, fmt.Errorf("%s's stack is not running on %s", req.Task, req.Node))
			return
		}
		opened, problems := s.mirrors(to).OpenAt(to.target(req.Node), req.Task, ports)
		writeJSON(w, 200, map[string]any{"opened": opened, "problems": problems, "entryUrl": st.EntryURL})
	case http.MethodDelete:
		n := 0
		for _, ms := range s.allMirrors(r) {
			n += ms.Close(r.URL.Query().Get("node"), r.URL.Query().Get("task"))
		}
		writeJSON(w, 200, map[string]int{"closed": n})
	default:
		writeErr(w, 405, fmt.Errorf("method not allowed"))
	}
}

// peerSlots is which slots the other computers hold, refreshed at most every
// twenty seconds.
func (s *Server) peerSlots() map[int]string {
	f := s.fleet
	if f == nil {
		return nil
	}
	f.mu.Lock()
	if time.Since(f.slotsAt) < 20*time.Second {
		m := f.slots
		f.mu.Unlock()
		return m
	}
	f.mu.Unlock()
	m := map[int]string{}
	for _, p := range f.peersList() {
		if !p.Online {
			continue
		}
		var rows []struct {
			K    int    `json:"k"`
			Name string `json:"name"`
		}
		if err := f.call(p, "GET", "/api/instances", nil, &rows); err == nil {
			for _, r := range rows {
				m[r.K] = p.Name + "/" + r.Name
			}
		}
	}
	f.mu.Lock()
	f.slots, f.slotsAt = m, time.Now()
	f.mu.Unlock()
	return m
}

// slotsElsewhere is which slots are held by tasks that are not this server's
// own: by "computer/task" or "@bucket/task". Every port is base+slot in all of
// them, and all can end up on this computer's localhost.
func (s *Server) slotsElsewhere() map[int]string {
	m := map[int]string{}
	maps.Copy(m, s.peerSlots())
	s.addBucketSlots(m, "")
	if s.engine != nil { // as the front last said
		s.engine.mu.Lock()
		maps.Copy(m, s.engine.busy)
		s.engine.mu.Unlock()
	}
	return m
}

func (s *Server) slotTaken(k int) bool {
	_, held := s.slotsElsewhere()[k]
	return held
}

func (s *Server) handleFleetSlots(w http.ResponseWriter, r *http.Request) {
	m := s.slotsElsewhere()
	if fromPanel(r) {
		for k, who := range m {
			if strings.HasPrefix(who, "@") {
				m[k] = "another bucket"
			}
		}
	}
	writeJSON(w, 200, m)
}

// progress calls on with every write that got through.
type progress struct {
	io.Writer
	on func()
}

func (p progress) Write(b []byte) (int, error) {
	n, err := p.Writer.Write(b)
	if err == nil {
		p.on()
	}
	return n, err
}

// ---------------------------------------------------------------- moving a task

// moveTask carries a task to another computer of the fleet or into a bucket.
// See package move for the protocol; this is the source's half of it.
func (s *Server) moveTask(t *store.Task, to string, opt moveOptions) (map[string]any, error) {
	if s.isSelf(to) {
		return nil, fmt.Errorf("the task is already on %s", cmp.Or(to, "this computer"))
	}
	if s.fleet == nil && !strings.Contains(to, "@") {
		return nil, fmt.Errorf("this computer is not part of a fleet — start it with `fride serve --fleet`")
	}
	into := ""
	if _, id, ok := strings.Cut(to, "@"); ok {
		into = id
		if err := s.readyBucket(id, t, opt.AddRepos); err != nil {
			return nil, err
		}
	}
	p, err := s.remote(to)
	if err != nil {
		return nil, err
	}
	from := cmp.Or(s.selfName(), "this computer")
	repos := make([]string, 0, len(t.Repos))
	for _, r := range t.Repos {
		repos = append(repos, r.Name)
	}
	var chk struct {
		Problems []string `json:"problems"`
	}
	if err := p.call("POST", "/fleet/import/check", map[string]any{"slug": t.Slug, "repos": repos}, &chk); err != nil {
		return nil, err
	}
	if len(chk.Problems) > 0 {
		return nil, fmt.Errorf("%s cannot take it: %s", to, strings.Join(chk.Problems, "; "))
	}

	// Stop what writes into the workspace. The agents first, so the
	// conversation that travels is complete; then the stack.
	if n := s.terms.CloseTask(t.Slug); n > 0 {
		time.Sleep(time.Second)
	}
	if _, err := stack.Down(s.cfg, t.Slug); err != nil {
		log.Printf("move %s: stack down: %v", t.Slug, err)
	}

	m, err := move.Snapshot(s.cfg, t, from)
	if err != nil {
		return nil, err
	}
	talks := m.Transcripts
	if into != "" && !opt.Conversation {
		m.Transcripts, m.Resume = nil, ""
		m.NoEdits = true // every line an agent wrote, those in ignored files too
	}
	have := map[string]bool{}
	if bases := m.Bases(); len(bases) > 0 {
		if err := p.call("POST", "/fleet/import/has", bases, &have); err != nil {
			return nil, err
		}
	}
	// However long the archive takes, it has to get on: a target that stops
	// reading, or never answers, would hold the task here forever.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stuck := time.AfterFunc(abortWait, cancel)
	defer stuck.Stop()
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(move.WriteArchive(progress{pw, func() { stuck.Reset(abortWait) }}, s.cfg, m, have))
	}()
	req, err := p.request(ctx, "POST", "/fleet/import/prepare", pr)
	if err != nil {
		pr.CloseWithError(err)
		return nil, err
	}
	req.Header.Set("Content-Type", "application/gzip")
	resp, err := p.stream.Do(req)
	if err != nil {
		pr.CloseWithError(err)
		return nil, fmt.Errorf("sending the task to %s: %w", to, err)
	}
	err = p.decode(resp, nil)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}

	// Into a bucket it goes as a copy, and what is here ends in the trash.
	var copied *trash.Entry
	var want map[string]move.State
	if into != "" {
		if want, err = m.States(s.cfg); err != nil {
			_ = p.abortImport(t.Slug, nil)
			return nil, err
		}
		if !opt.NoTrash {
			if copied, err = trash.Save(s.cfg, t); err != nil {
				_ = p.abortImport(t.Slug, nil)
				return nil, noCopyError{err}
			}
		}
		// An editor that is still open may have saved while it was sent.
		now, err := move.Look(s.cfg, t)
		if err == nil && !maps.Equal(now, want) {
			err = errors.New("something changed its files while they were sent; close what still writes there, and try again")
		}
		if err != nil {
			_ = p.abortImport(t.Slug, nil)
			if copied != nil {
				_ = trash.Discard(s.cfg, copied)
			}
			return nil, fmt.Errorf("the task stays here: %w", err)
		}
	}
	// From here on a failure must put the task back the way it was.
	rollback := func(cause error) (map[string]any, error) {
		_ = p.abortImport(t.Slug, nil)
		if copied != nil {
			_ = trash.Discard(s.cfg, copied)
		}
		if rerr := move.Restore(s.cfg, m); rerr != nil {
			// Restore names, per repository, what did not come back as it was.
			return nil, fmt.Errorf("%v — and not every worktree here came back as it was: %v; the committed and uncommitted work is safe in the task's branches and refs/fride/wip/%s/*", cause, rerr, t.Slug)
		}
		return nil, fmt.Errorf("%v — the task is unchanged on %s", cause, from)
	}
	if err := move.Detach(s.cfg, m); err != nil {
		return rollback(err)
	}
	var fin struct {
		Notes []string              `json:"notes"`
		Look  map[string]move.State `json:"look"`
	}
	// Finish starts the agent and maybe the stack: no 8 s ceiling. An engine
	// gets some, as it is not trusted to answer at all.
	var notes []string
	finish := p.stream
	if p.bucket != "" {
		finish = p.patient
	}
	if err := p.callWith(finish, "POST", "/fleet/import/finish",
		map[string]any{"slug": t.Slug, "startAgent": opt.StartAgent && into == "", "startStack": opt.StartStack && into == ""}, &fin); err != nil {
		// The answer may have been lost after the target registered the task.
		// Then it is there, and restoring here would leave it on both computers.
		if !p.abortKept(t.Slug) {
			return rollback(err)
		}
		notes = append(notes, fmt.Sprintf("%s did not confirm the arrival (%v), but has the task", to, err))
	}
	notes = append(notes, fin.Notes...)
	if into != "" {
		if err := checkArrival(p, t.Slug, fin.Look, want); err != nil {
			if copied != nil {
				_ = trash.Discard(s.cfg, copied)
			}
			cause := fmt.Errorf("the task arrived in %s, but not as it is here (%w). It stays here as well; delete the copy in the bucket when you have looked at it", into, err)
			if rerr := move.Restore(s.cfg, m); rerr != nil {
				return nil, fmt.Errorf("%w — and not every worktree here came back as it was: %v; the work is safe in the task's branches and refs/fride/wip/%s/*", cause, rerr, t.Slug)
			}
			return nil, cause
		}
		if copied != nil {
			if err := copied.Moved(s.cfg, into); err != nil {
				log.Printf("move %s: %v", t.Slug, err)
			}
			m.Transcripts = talks // the copy has them all
		}
		notes = append(notes, s.startArrived(p, arrivedStart{Slug: t.Slug, StartAgent: opt.StartAgent, StartStack: opt.StartStack, Resume: m.Resume})...)
	}
	if kept, err := move.Forget(s.cfg, m); err != nil {
		log.Printf("move %s: removing the old workspace: %v", t.Slug, err)
	} else if len(kept) > 0 {
		note := fmt.Sprintf("%s keeps %s: %s did not travel (changed during the move, or not a regular file)",
			from, s.cfg.WorkspaceDir(t.Slug), strings.Join(kept, ", "))
		log.Printf("move %s: %s", t.Slug, note)
		notes = append(notes, note)
	}
	_ = stack.FreeK(s.cfg, t.Slug)
	if err := s.st.Delete(t.Slug); err != nil {
		log.Printf("move %s: forgetting the task: %v", t.Slug, err)
	}
	if into != "" {
		s.boardOf(into) // with the task on it
	}
	log.Printf("move %s: now on %s (%s)", t.Slug, to, m.Summary())
	return map[string]any{"node": to, "slug": t.Slug, "notes": notes, "moved": m.Summary()}, nil
}

// ---------------------------------------------------------------- the target's half

func (s *Server) handleFleetInfo(w http.ResponseWriter, r *http.Request) {
	repos := []string{}
	for _, rp := range s.cfg.Repos {
		repos = append(repos, rp.Name)
	}
	var profiles []string
	if s.cfg.Settings != nil {
		profiles = s.cfg.Settings.ProfileNames()
	}
	writeJSON(w, 200, map[string]any{"name": s.selfName(), "configured": s.cfg.Configured(),
		"repos": repos, "profiles": profiles})
}

func (s *Server) handleImportCheck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slug  string   `json:"slug"`
		Repos []string `json:"repos"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := store.ValidateSlug(req.Slug); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"problems": nonNil(move.Check(s.cfg, s.st, req.Slug, req.Repos))})
}

func nonNil(p []string) []string {
	if p == nil {
		return []string{}
	}
	return p
}

func (s *Server) handleImportHas(w http.ResponseWriter, r *http.Request) {
	var commits map[string]string
	if err := json.NewDecoder(r.Body).Decode(&commits); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, move.Has(s.cfg, commits))
}

func (s *Server) handleImportPrepare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, fmt.Errorf("POST the archive"))
		return
	}
	m, err := move.Prepare(s.cfg, s.st, r.Body, "")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]string{"slug": m.Task.Slug, "from": m.From})
}

func (s *Server) handleImportFinish(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slug       string `json:"slug"`
		StartAgent bool   `json:"startAgent"`
		StartStack bool   `json:"startStack"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	// The slug names folders that are created, and removed again on failure.
	if err := store.ValidateSlug(req.Slug); err != nil {
		writeErr(w, 400, err)
		return
	}
	slug := req.Slug
	// Locked only while it is decided whether this computer keeps the task. An
	// abort waits on this lock, and the stack below can take minutes to start.
	var look map[string]move.State
	m, notes, err := func() (*move.Manifest, []string, error) {
		defer s.lockImport(slug)()
		if s.finishHook != nil {
			s.finishHook("locked")
		}
		m, notes, err := move.Finish(s.cfg, s.st, slug, task.Landing(s.cfg))
		if err != nil {
			return nil, nil, err
		}
		if s.engine != nil {
			// As it is before anything works on it, for the front to compare.
			if look, err = move.Look(s.cfg, &m.Task); err != nil {
				log.Printf("move %s: %v", slug, err)
			}
		}
		notes = append(notes, task.Arrived(s.cfg, s.st, m)...)
		if s.engine != nil {
			s.ownIdentity(slug)
		}
		return m, notes, nil
	}()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if s.finishHook != nil {
		s.finishHook("arrived")
	}
	notes = append(notes, s.startImported(arrivedStart{slug, req.StartAgent, req.StartStack, m.Resume})...)
	log.Printf("move %s: arrived from %s (%s)", slug, m.From, m.Summary())
	ans := map[string]any{"notes": nonNil(notes)}
	if look != nil {
		ans["look"] = look
	}
	writeJSON(w, 200, ans)
}

// lockImport serialises finish and abort for one slug; call the result to unlock.
func (s *Server) lockImport(slug string) func() {
	m, _ := s.imports.LoadOrStore(slug, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Server) handleImportAbort(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slug string `json:"slug"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	// Abort removes <state>/incoming/<slug>: a slug of ".." would be the whole
	// state directory.
	if err := store.ValidateSlug(req.Slug); err != nil {
		writeErr(w, 400, err)
		return
	}
	// Wait for a finish still running for this slug, so the answer below is true.
	defer s.lockImport(req.Slug)()
	// A task already registered here is not aborted: Finish succeeded, and
	// removing it now would lose the only copy.
	if _, err := s.st.Get(req.Slug); err == nil {
		writeJSON(w, 200, map[string]string{"status": "kept: the task is already here"})
		return
	}
	move.Abort(s.cfg, req.Slug)
	writeJSON(w, 200, map[string]string{"status": "aborted"})
}

// portAllowed limits tunnels to ports of tasks with a slot on this computer.
func (s *Server) portAllowed(port int) bool {
	for _, e := range stack.Registry(s.cfg) {
		ports, _, err := stack.Ports(s.cfg, e.Name)
		if err != nil {
			continue
		}
		for _, p := range ports {
			if p == port {
				return true
			}
		}
	}
	return false
}
