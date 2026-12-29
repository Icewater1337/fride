// Package server exposes the IDE over HTTP + WebSocket on localhost.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fride/internal/agent"
	"github.com/Icewater1337/fride/internal/atomicfile"
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/doctor"
	"github.com/Icewater1337/fride/internal/files"
	"github.com/Icewater1337/fride/internal/fleet"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/ide"
	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/mem"
	"github.com/Icewater1337/fride/internal/orchestrator"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/task"
	"github.com/Icewater1337/fride/internal/term"
	"github.com/Icewater1337/fride/internal/usage"
	"github.com/Icewater1337/fride/internal/workspace"
	"github.com/coder/websocket"
)

type Server struct {
	cfg   *config.Config
	st    *store.Store
	terms *term.Manager
	web   fs.FS
	port  int
	// orch is the supervising agent above the per-task ones. It owns a
	// background loop, so it exists only in the served process — the CLI talks
	// to it over HTTP rather than starting one of its own.
	orch *orchestrator.Orchestrator
	// fleet is set when this computer is part of the user's fleet (fleet.go).
	fleet *fleetState
	// imports serialises import finish and abort per slug (fleet.go).
	imports sync.Map
	// finishHook, if set, runs at stages of handleImportFinish. Tests only.
	finishHook func(stage string)
	// companion is set in companion mode (companion.go).
	companion *companionState
	// buckets is set on a server that is a front (buckets.go), engine on one
	// that is a bucket's engine (engine.go). Never both.
	buckets *bucketsState
	engine  *engineState
	// localAPI is the API alone, for requests the node proxy serves here.
	localAPI http.Handler
	// settingsMu serialises settings edits: each one reads config.json,
	// changes it and writes it back.
	settingsMu sync.Mutex
	// gitMu serialises writes of the companion's git identities file.
	gitMu sync.Mutex
	// prs follows the pull requests of task branches (prs.go).
	prs *prState
}

// localHosts are the only Host/Origin hostnames this server will answer to.
var localHosts = map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true, "[::1]": true}

// guard closes the two holes that "it only listens on loopback" does not.
//
//  1. DNS rebinding. A page on evil.com whose domain re-resolves to 127.0.0.1
//     keeps its own origin, so the browser lets it read our responses. Such a
//     request still carries `Host: evil.com`, so checking Host stops it.
//  2. Cross-site requests. A page you visit can issue requests here even
//     without rebinding; a mismatching Origin is rejected outright rather than
//     relying on the browser to withhold the response.
//
// A missing Origin is allowed: that is a non-browser client (curl, the CLI),
// and anything running locally already has the user's own filesystem access.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowedHost(r.Host) {
			http.Error(w, "forbidden: unexpected Host header", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && !s.allowedOrigin(o) {
			http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
			return
		}
		s.auditPanel(r)
		if err := panelMay(r); err != nil {
			writeErr(w, http.StatusForbidden, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) allowedHost(h string) bool {
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		host, port = h, ""
	}
	if !localHosts[host] {
		return false
	}
	return port == "" || port == strconv.Itoa(s.port)
}

func (s *Server) allowedOrigin(o string) bool {
	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return false
	}
	return s.allowedHost(u.Host)
}

func New(cfg *config.Config, st *store.Store, terms *term.Manager, web fs.FS, port int) *Server {
	s := &Server{cfg: cfg, st: st, terms: terms, web: web, port: port, prs: newPRState()}
	s.orch = orchestrator.New(cfg.StateDir, cfg.WorkspaceRoot, cfg.ClaudeBin, orchHost{s})
	s.orch.BrakeFor = cfg.Settings.MergeSafetyOf
	return s
}

// Routes is the browser-facing handler: the UI, the API, and the fleet routes.
func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	if s.web != nil {
		mux.Handle("/", http.FileServer(http.FS(s.web)))
	}
	s.apiRoutes(mux)
	s.ownRoutes(mux)
	s.localFleetRoutes(mux)
	if s.engine == nil {
		// Tokens are set on this computer only, never over the fleet. A
		// bucket's are set at its front.
		mux.HandleFunc("/api/git/identities/", s.handleGitToken)
	}
	if s.buckets != nil {
		mux.HandleFunc("/api/buckets", s.handleBuckets)
		mux.HandleFunc("/api/buckets/", s.handleBuckets)
		mux.HandleFunc("/api/deleted-buckets", s.handleDeletedBuckets)
		mux.HandleFunc("/api/deleted-buckets/", s.handleDeletedBuckets)
		mux.HandleFunc("/api/places", s.handlePlaces)
		mux.HandleFunc("/api/signin", s.handleSignIn)
		mux.HandleFunc("/api/signin/", s.handleSignIn)
	}
	if s.companion != nil {
		// Like the inbox, never on the fleet listener: only here, on loopback.
		mux.HandleFunc("/api/companion/", s.handleCompanion)
	}
	api := http.NewServeMux()
	s.apiRoutes(api)
	s.localAPI = api
	return mux
}

// ownRoutes are what a FrIDE offers only to its own UI, never to the user's
// other computers: the orchestrator with its panels and inbox, commands, and
// the skills every agent here follows.
func (s *Server) ownRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/orchestrator", s.handleOrchestrator)
	mux.HandleFunc("/api/orchestrator/", s.handleOrchestrator)
	mux.HandleFunc("/api/panels", s.handlePanels)
	mux.HandleFunc("/api/panels/", s.handlePanels)
	mux.HandleFunc("/api/run", s.handleRun) // a panel's command, panels.go
	mux.HandleFunc("/api/inbox", s.handleInbox)
	mux.HandleFunc("/api/inbox/", s.handleInbox)
	mux.HandleFunc("/api/skills", s.handleSkills)
	mux.HandleFunc("/api/skills/", s.handleSkills)
}

// apiRoutes is the task API, served to the browser on localhost and to the
// user's other computers over the fleet network.
func (s *Server) apiRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/repos", s.handleRepos)
	mux.HandleFunc("/api/agents", s.handleAgents)
	mux.HandleFunc("/api/agents/models", s.handleAgentModels)
	mux.HandleFunc("/api/tasks", s.handleTasks) // GET list, POST create
	mux.HandleFunc("/api/tasks/", s.handleTask) // /api/tasks/<slug>[/action]
	mux.HandleFunc("/api/settings", s.handleSettings)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/instances", s.handleInstances) // every slot holder
	mux.HandleFunc("/api/suggest-branch", s.handleSuggestBranch)
	mux.HandleFunc("/api/env", s.handleEnv)
	mux.HandleFunc("/api/mem", s.handleMem)
	mux.HandleFunc("/api/review/queue", s.handleReviewQueue)
	mux.HandleFunc("/api/lessons", s.handleLessons)              // the learning loop: lessons.go
	mux.HandleFunc("/api/quality", s.handleQuality)              // the quality record: quality.go
	mux.HandleFunc("/api/quality/", s.handleQuality)             // refresh, incidents, evals
	mux.HandleFunc("/api/git/identities", s.handleGitIdentities) // no tokens, only has_token
	mux.HandleFunc("/api/trash", s.handleTrash)                  // GET recently deleted tasks
	mux.HandleFunc("/api/trash/", s.handleTrash)                 // POST /api/trash/<id>/restore
	mux.HandleFunc("/ws/term", s.handleTermWS)                   // terminal stream
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// handleMem serves the reading behind the memory check, so the task view can
// show the headroom before Start is pressed rather than only explain a refusal
// afterwards.
func (s *Server) handleMem(w http.ResponseWriter, r *http.Request) {
	b := stack.MemoryBudget(s.cfg)
	st := mem.Get(b)
	ok, why := mem.Room(st, b)
	writeJSON(w, 200, map[string]any{
		"mem": st, "budget": b, "roomForAnother": ok, "reason": why, "warn": mem.Warn(st, b),
	})
}

// ---------------------------------------------------------------- repos

func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	type repoInfo struct {
		Name    string   `json:"name"`
		Main    string   `json:"main"`
		Core    bool     `json:"core,omitempty"`
		Exists  bool     `json:"exists"`
		Default string   `json:"defaultBase"`
		Recent  []string `json:"recentBranches,omitempty"`
		// GitIdentity is the identity a task starting with this repository
		// gets unless another is chosen: by its origin's host, else
		// git.default. The New task dialog preselects it.
		GitIdentity string `json:"gitIdentity,omitempty"`
	}
	out := []repoInfo{}
	for _, rp := range s.cfg.Repos {
		info := repoInfo{Name: rp.Name, Main: rp.Main, Core: rp.Core}
		if fi, err := os.Stat(rp.Main); err == nil && fi.IsDir() {
			info.Exists = true
			info.Default = workspace.DefaultBase(rp.Main)
			info.Recent = workspace.RecentBranches(rp.Main, 25)
			info.GitIdentity, _ = gitid.Choose(s.cfg.Settings, "", rp.Main)
		}
		out = append(out, info)
	}
	writeJSON(w, 200, out)
}

// ---------------------------------------------------------------- agents

// handleAgents reports every agent CLI and whether this machine has it, which
// is what lets the New task modal offer a missing one disabled with the reason
// instead of starting something that exits immediately. `default` is the choice
// the last task was created with.
func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, struct {
		Agents  []agent.Info `json:"agents"`
		Default agent.Kind   `json:"default"`
	}{agent.List(), agent.Normalize(s.cfg.Settings.Agent())})
}

// handleAgentModels suggests model names for one agent. Not part of
// /api/agents because asking can take seconds: one CLI asks its server.
func (s *Server) handleAgentModels(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if !agent.Valid(kind) {
		writeErr(w, 400, fmt.Errorf("unknown agent %q", kind))
		return
	}
	writeJSON(w, 200, map[string][]string{"models": agent.Models(agent.Normalize(kind))})
}

// handleEnv reports the machine-level prerequisites. GET is cached and never
// blocks; POST forces a fresh probe for the refresh button.
func (s *Server) handleEnv(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.cfg.ReloadFromDisk()
		writeJSON(w, 200, doctor.Refresh(s.cfg))
		return
	}
	writeJSON(w, 200, doctor.Get(s.cfg))
}

// handleConfig describes the stack configuration for the UI: whether setup has
// happened, the profiles to choose from, and what `config check` says. POST
// re-reads config.json from disk — after an agent or a person edited it — so
// the change applies without restarting the server.
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.cfg.ReloadFromDisk()
		go doctor.Refresh(s.cfg)
	}
	type profileView struct {
		Name        string   `json:"name"`
		Description string   `json:"description,omitempty"`
		Entry       string   `json:"entry,omitempty"`
		Services    []string `json:"services"`
		// IDE lists the services with a JetBrains run configuration, which
		// Start can hand to the IDE instead of starting headlessly.
		IDE []string `json:"ide"`
	}
	out := struct {
		Configured bool               `json:"configured"`
		Path       string             `json:"path"`
		Error      string             `json:"error,omitempty"`
		Name       string             `json:"name,omitempty"`
		Core       []string           `json:"coreRepos"`
		Default    string             `json:"defaultProfile"`
		Profiles   []profileView      `json:"profiles"`
		Problems   []settings.Problem `json:"problems"`
		Workspaces string             `json:"workspaceRoot"`
		StateDir   string             `json:"stateDir"`
		Ledger     bool               `json:"ledger"`
		Ideas      bool               `json:"ideas"`
		Review     bool               `json:"review"` // false: the UI draws no review
	}{Ledger: journal.LedgerEnabled(s.cfg), Ideas: journal.IdeasEnabled(s.cfg), Review: !s.cfg.Settings.ReviewTabDisabled(), Configured: s.cfg.Configured(), Path: filepath.Join(s.cfg.StateDir, "config.json"),
		Profiles: []profileView{}, Problems: []settings.Problem{}, Core: []string{},
		Workspaces: s.cfg.WorkspaceRoot, StateDir: s.cfg.StateDir}
	if s.cfg.LoadErr != nil {
		out.Error = s.cfg.LoadErr.Error()
	}
	if st := s.cfg.Settings; st != nil {
		out.Name = st.Name
		if st.CoreRepos != nil {
			out.Core = st.CoreRepos
		}
		out.Default = st.DefaultProfileName()
		for _, n := range st.ProfileNames() {
			p := st.Profiles[n]
			if p == nil {
				continue
			}
			pv := profileView{Name: n, Description: p.Description, Entry: p.Entry,
				Services: p.ServiceNames(), IDE: []string{}}
			for _, sn := range pv.Services {
				if sv := p.Services[sn]; sv != nil && sv.IDE != nil {
					pv.IDE = append(pv.IDE, sn)
				}
			}
			out.Profiles = append(out.Profiles, pv)
		}
		if s.cfg.LoadErr == nil {
			out.Problems = append(out.Problems, st.Check()...)
		}
	}
	writeJSON(w, 200, out)
}

// handleSuggestBranch keeps the modal's prefill and the CLI's default on one
// implementation, so the branch a task lands on does not depend on which of the
// two created it.
func (s *Server) handleSuggestBranch(w http.ResponseWriter, r *http.Request) {
	b := workspace.SuggestBranch(r.URL.Query().Get("name"))
	valid := workspace.ValidateBranch(b) == nil
	writeJSON(w, 200, map[string]any{"branch": b, "valid": valid})
}

// ---------------------------------------------------------------- tasks

type taskView struct {
	*store.Task
	// EvidenceWarning is set on a move to Done by hand whose plan lacks
	// evidence: the board shows it, and nothing was blocked.
	EvidenceWarning string `json:"evidenceWarning,omitempty"`
	// Notes are set on a move out of Done that brought parked code back: what
	// differs from how it was.
	Notes []string `json:"notes,omitempty"`
	// Agent shadows the stored value so the UI always gets a concrete one: a
	// task created before the choice existed has none, and is a Claude task.
	Agent     agent.Kind `json:"agent"`
	Workspace string     `json:"workspace"`
	// Attention: an agent session of this task has stopped and is waiting for
	// input. Cheap (in-memory), so it is included in the list view too — that is
	// what lets the task rail flag a task you are not currently looking at.
	// Waiting is how many of its sessions wait: the rail's unread count.
	Attention bool `json:"attention"`
	Waiting   int  `json:"waiting,omitempty"`
	// Working is how many of its agent sessions are mid-turn.
	Working int `json:"working,omitempty"`
	// Setup is each repo's setup state ("running: npm ci", "done", "failed:
	// …"). Reported independently of Stack, because at creation time no port
	// slot exists yet.
	Setup     map[string]string `json:"setup,omitempty"`
	Stack     *stack.Status     `json:"stack"`
	Branches  map[string]string `json:"branches,omitempty"`
	Dirty     map[string]int    `json:"dirty,omitempty"`
	Terminals []*term.Session   `json:"terminals,omitempty"`
	// PRs are its branches' pull requests as last looked up (prs.go). In
	// the list view too: it costs a map lookup per repository.
	PRs []prBadge `json:"prs,omitempty"`
	// Followups is how many follow-ups the journal holds: work found but left
	// for a task of its own, which the card shows so that it is not lost when
	// the task is closed. Cheap enough for the list: journal.Count reads a
	// journal only when it changed.
	Followups int `json:"followups,omitempty"`
	// Journal is how many entries of each kind the journal holds, from the
	// same cached count. The rail's activity scope compares it between two
	// polls: a count that grew is an entry written since.
	Journal map[journal.Kind]int `json:"journal,omitempty"`
}

func (s *Server) view(t *store.Task, detail bool) *taskView {
	n := s.terms.Waiting(t.Slug)
	kinds := journal.Count(s.cfg, t.Slug)
	v := &taskView{Task: t, Agent: agent.Normalize(t.Agent),
		Workspace: s.cfg.WorkspaceDir(t.Slug),
		Attention: n > 0, Waiting: n, Working: s.terms.Working(t.Slug), Stack: stack.Get(s.cfg, t.Slug),
		PRs:       prBadges(s.taskPRs(t)),
		Followups: kinds[journal.KindFollowup], Journal: kinds}
	for _, r := range t.Repos {
		if st := stack.SetupState(s.cfg, t.Slug, r.Name); st != "" {
			if v.Setup == nil {
				v.Setup = map[string]string{}
			}
			v.Setup[r.Name] = st
		}
	}
	if detail {
		v.Branches = workspace.Branches(s.cfg, t.Slug)
		v.Dirty = workspace.Dirty(s.cfg, t.Slug)
		v.Terminals = s.terms.ForTask(t.Slug)
	}
	return v
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		tasks, err := s.st.List()
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		out := make([]*taskView, 0, len(tasks))
		for _, t := range tasks {
			out = append(out, s.view(t, false))
		}
		writeJSON(w, 200, out)
	case http.MethodPost:
		var req struct {
			Name       string     `json:"name"`
			Repos      []repoSpec `json:"repos"`
			Agent      string     `json:"agent"`
			StartAgent bool       `json:"startAgent"`
			Dangerous  bool       `json:"dangerous"`
			Branch     string     `json:"branch"`
			Profile    string     `json:"profile"`
			// GitIdentity is an id, "none", or empty to choose by the first
			// repository's host, then git.default.
			GitIdentity string `json:"gitIdentity"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if !agent.Valid(req.Agent) {
			writeErr(w, 400, fmt.Errorf("unknown agent %q", req.Agent))
			return
		}
		v, err := s.createTask(req.Name, req.Repos, agent.Normalize(req.Agent), req.StartAgent, req.Dangerous, req.Branch, req.Profile, req.GitIdentity)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 201, v)
	default:
		writeErr(w, 405, fmt.Errorf("method not allowed"))
	}
}

// repoSpec is one repository of a task being created, and where it branches
// from. Named rather than anonymous because the orchestrator submits the same
// shape — a task it creates has to be indistinguishable from a hand-made one.
type repoSpec struct {
	Name    string `json:"name"`
	BaseRef string `json:"baseRef"`
}

func (s *Server) createTask(name string, repos []repoSpec, kind agent.Kind,
	startAgent, dangerous bool, branch, profile, gitIdentity string) (*taskView, error) {
	if !s.cfg.Configured() {
		return nil, fmt.Errorf("FrIDE is not set up yet — see SETUP.md (config: %s)", filepath.Join(s.cfg.StateDir, "config.json"))
	}
	if startAgent {
		// Checked before any worktree is built: a missing CLI is a mistake in the
		// request, not something to discover as a terminal tab that exits.
		if err := agent.Check(kind); err != nil {
			return nil, err
		}
	}
	specs := make([]workspace.RepoSpec, 0, len(repos))
	for _, r := range repos {
		specs = append(specs, workspace.RepoSpec{Name: r.Name, BaseRef: r.BaseRef})
	}
	t, _, err := task.Create(s.cfg, s.st, task.Request{Name: name, Repos: specs, Agent: kind,
		Branch: branch, Profile: profile, Dangerous: dangerous, GitIdentity: gitIdentity})
	if err != nil {
		return nil, err
	}
	slug := t.Slug
	if startAgent {
		if _, err := s.startAgent(slug, ""); err != nil {
			log.Printf("task %s: could not start %s: %v", slug, kind, err)
		}
	}
	return s.view(t, true), nil
}

// startAgent launches an agent session for the task, using the task's stored
// agent and permission preference so every extra tab matches the first one.
func (s *Server) startAgent(slug string, resumeID string) (*term.Session, error) {
	kind, dangerous := agent.Claude, false
	if t, err := s.st.Get(slug); err == nil {
		kind, dangerous = agent.Normalize(t.Agent), t.Dangerous
	}
	title := string(kind)
	if resumeID != "" {
		title += " \u27f2"
	}
	return s.launchAgent(slug, kind, title, agent.Options{Dangerous: dangerous, ResumeID: resumeID})
}

// launchAgent starts one agent session in the task's workspace and binds it
// to the conversation it records.
func (s *Server) launchAgent(slug string, kind agent.Kind, title string, o agent.Options) (*term.Session, error) {
	if t, err := s.st.Get(slug); err == nil && t.CodeHere() != nil {
		return nil, t.CodeHere()
	}
	if err := agent.Check(kind); err != nil {
		return nil, err
	}
	// A workspace created before the guide learned about the stack gets that
	// section now, before the agent reads the file. Best effort.
	_ = workspace.EnsureGuide(s.cfg, slug, string(kind))
	_ = workspace.InstallSkills(s.cfg, slug)
	// A secret rotated in the main checkout reaches the workspace before the
	// agent's next test run needs it. File names only in the log: these files
	// hold secrets.
	refreshed, notes := workspace.RefreshCopies(s.cfg, slug)
	if len(refreshed) > 0 {
		log.Printf("task %s: refreshed %s from the main checkout", slug, strings.Join(refreshed, ", "))
	}
	for _, n := range notes {
		log.Printf("task %s: %s", slug, n)
	}
	if o.Dangerous {
		title += " !"
	}

	// Name the conversation before starting it, where the CLI allows it. The
	// alternative \u2014 start it, then watch the transcript directory for a file that
	// was not there before \u2014 is a guess with a deadline, and losing that race
	// leaves a LIVE conversation looking unclaimed, so the board offers it for
	// resuming and a second tab opens on the session you are already sitting in.
	if o.ResumeID == "" && agent.Preassigns(kind) {
		id, err := agent.NewSessionID()
		if err != nil {
			return nil, fmt.Errorf("could not mint a session id: %w", err)
		}
		o.SessionID = id
	}

	// A companion FrIDE's agents run with nobody watching their tabs.
	o.Unattended = s.companion != nil
	sess, err := s.terms.Start(slug, term.KindAgent, title, s.cfg.WorkspaceDir(slug),
		s.cfg.AgentArgv(kind, o), s.taskEnv(slug))
	if err != nil {
		return nil, err
	}
	sess.SetDangerous(o.Dangerous)
	switch {
	case o.ResumeID != "":
		sess.Claim(o.ResumeID)
	case o.SessionID != "":
		// Claimed immediately: the transcript will carry this id whether or not the
		// agent is ever given a prompt, so there is nothing left to observe.
		sess.Claim(o.SessionID)
	case agent.Resumable(kind) && kind == s.taskAgent(slug):
		// The remaining agents cannot be told which id to use, so their transcript
		// still has to be spotted after the fact. Only in the store of the task's
		// own agent, which is the one claimNewTranscript watches: a reviewer of
		// another kind would be bound to whatever the task's agent writes next.
		go s.claimNewTranscript(slug, sess)
	}
	return sess, nil
}

func (s *Server) taskAgent(slug string) agent.Kind {
	if t, err := s.st.Get(slug); err == nil {
		return agent.Normalize(t.Agent)
	}
	return agent.Claude
}

// claimNewTranscript watches for the transcript a freshly started agent creates
// and binds it to that session. Bounded: an agent that is never given a prompt
// writes no assistant entries, so there is simply nothing to claim.
//
// Fallback only, for agents that cannot be told their id up front. It is a race
// against a deadline and loses whenever the first turn takes longer than that,
// which is why Claude Code no longer comes through here.
func (s *Server) claimNewTranscript(slug string, sess *term.Session) {
	before := map[string]bool{}
	for _, ps := range s.resumableAll(slug) {
		before[ps.ID] = true
	}
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		if !sess.Alive() {
			return
		}
		if sess.Claimed() != "" {
			return
		}
		claimed := s.terms.ClaimedIDs(slug)
		for _, ps := range s.resumableAll(slug) {
			if before[ps.ID] || claimed[ps.ID] {
				continue
			}
			sess.Claim(ps.ID)
			return
		}
	}
}

// recordedIn finds a conversation among those recorded for a workspace.
//
// Looked up in everything recorded there rather than in what the resume list
// currently offers: a conversation that is live in another tab is a legitimate
// id for this workspace, and rejecting it here would report the wrong reason
// for what is really "already open".
func recordedIn(all []agent.Recorded, id string) (agent.Recorded, bool) {
	for _, ps := range all {
		if ps.ID == id {
			return ps, true
		}
	}
	return agent.Recorded{}, false
}

// reconcileClaims re-reads what each live agent tab of a task is really writing
// and moves its claim to match.
//
// Claiming once at exec time is not enough. /clear starts a new conversation
// under a new id rather than emptying the current one, and the in-TUI /resume
// picker switches to a different id again; either way the tab carries on under
// an id fride never chose. Left alone, the abandoned id stays claimed
// forever and the live one looks free to resume.
func (s *Server) reconcileClaims(slug string) {
	t, err := s.st.Get(slug)
	if err != nil {
		return
	}
	byPID := agent.OpenByPID(agent.Normalize(t.Agent), s.cfg.Home)
	if len(byPID) == 0 {
		return
	}
	for _, sess := range s.terms.ForTask(slug) {
		if sess.Kind != term.KindAgent || !sess.Alive() {
			continue
		}
		if o, ok := byPID[sess.Pid()]; ok && o.SessionID != sess.Claimed() {
			sess.Claim(o.SessionID)
		}
	}
}

// liveness is one pass over everything that says whether a task's recorded
// conversations still have a writer. Gathered once per request: each field
// costs a directory walk or a lock, and the answers must agree with each other.
type liveness struct {
	// claimed: held by an agent tab of this task that is still running.
	claimed map[string]bool
	// released: the process that owned it is known to have exited. Positive
	// knowledge, so it overrules the inference below.
	released map[string]bool
	// open: the agent CLI's own registry names it as held by a live process,
	// anywhere on the machine — including terminals outside fride.
	open map[string]bool
	// background: the ones among open held by a background session of the CLI,
	// with the job id that `claude attach` takes.
	background map[string]string
	// agents are the agent processes still running in this workspace.
	agents []agent.Open
}

func (s *Server) liveness(slug string) liveness {
	l := liveness{
		claimed:    s.terms.ClaimedIDs(slug),
		released:   s.terms.ReleasedIDs(slug),
		open:       map[string]bool{},
		background: map[string]string{},
	}
	t, err := s.st.Get(slug)
	if err != nil {
		return l
	}
	dir := s.cfg.WorkspaceDir(slug)
	for _, o := range agent.OpenByPID(agent.Normalize(t.Agent), s.cfg.Home) {
		l.open[o.SessionID] = true
		if o.Kind == "bg" && o.JobID != "" {
			l.background[o.SessionID] = o.JobID
		}
		if agent.Under(o.CWD, dir) {
			l.agents = append(l.agents, o)
		}
	}
	return l
}

// busyReason says why a conversation must not be resumed, in words that name
// the actual obstacle, or "" when it is free to reopen.
func (l liveness) busyReason(rec agent.Recorded) string {
	if l.claimed[rec.ID] {
		return "it is already open in a tab of this task"
	}
	if l.released[rec.ID] {
		return "" // watched its process exit: free, whatever else it looks like
	}
	if l.open[rec.ID] {
		return "another running session already has it open"
	}
	// The registry above is written when a process starts and when its status
	// changes, not on every turn, so it can still name a conversation the
	// process has since left — which is the very case this exists to catch. The
	// dating is what closes that gap: a transcript that begins after a live
	// agent in this workspace did may have been begun BY it, mid-session, by a
	// /clear. Not by one that has been idle since before the transcript's last
	// turn, though: an idle process writes no turns. That one is typically a
	// background session of the CLI, which outlives a fride restart, idling
	// beside the conversations of the tabs the restart ended.
	for _, a := range l.agents {
		st := a.Started()
		if rec.Started.IsZero() || st.IsZero() || !rec.Started.After(st) {
			continue
		}
		if a.Quiet() && !a.Written.IsZero() && rec.LastActivity.After(a.Written.Add(statusLag)) {
			continue
		}
		return "an agent still running in this workspace started it, so it is open there"
	}
	return ""
}

// statusLag is how much later than the switch to idle a turn's last entry may
// be stamped and still be that turn's: the two are written within a second of
// each other, and the registry's file time can be coarser than that.
const statusLag = 2 * time.Minute

// resumableAll lists the conversations recorded for the workspace by whichever
// agent the task uses. Each CLI keeps its own store in its own shape; the
// agent package knows where and how.
func (s *Server) resumableAll(slug string) []agent.Recorded {
	t, err := s.st.Get(slug)
	if err != nil {
		return nil
	}
	kind := agent.Normalize(t.Agent)
	if !agent.Resumable(kind) {
		return nil
	}
	return agent.Sessions(kind, s.cfg.Home, s.cfg.WorkspaceDir(slug))
}

// handleTask routes /api/tasks/<slug> and /api/tasks/<slug>/<action>.
func (s *Server) handleTask(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	parts := strings.SplitN(rest, "/", 2)
	slug := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	t, err := s.st.Get(slug)
	if err != nil {
		writeErr(w, 404, err)
		return
	}

	// What is started or written in the workspace needs the code to be there.
	if err := t.CodeHere(); err != nil && r.Method == http.MethodPost &&
		(action == "terminals" || action == "review" || action == "idea/publish") {
		writeErr(w, 409, err)
		return
	}

	switch {
	case action == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.view(t, true))

	case action == "" && r.Method == http.MethodDelete:
		q := r.URL.Query()
		o := task.RemoveOptions{Force: q.Get("force") == "1", Purge: q.Get("purge") == "1", NoTrash: q.Get("notrash") == "1"}
		s.terms.CloseTask(slug)
		res, trashID, err := task.Remove(s.cfg, s.st, slug, o)
		switch {
		case errors.Is(err, task.ErrNoCopy):
			// Nothing was deleted. noCopy lets the UI ask whether to delete
			// for good (notrash=1) rather than only show the reason.
			writeJSON(w, 409, map[string]any{"error": err.Error(), "noCopy": true})
		case errors.Is(err, task.ErrKept):
			// force keeps what it must not discard (commits on a detached
			// HEAD), so a kept repo stops the delete with or without it.
			writeJSON(w, 409, map[string]any{"error": err.Error(), "results": res, "trash": trashID})
		case err != nil:
			writeJSON(w, 500, map[string]any{"error": err.Error(), "results": res, "trash": trashID})
		default:
			writeJSON(w, 200, map[string]any{"deleted": slug, "results": res, "trash": trashID})
		}

	case action == "profile" && r.Method == http.MethodPut:
		// Applies at the next stack up, never to a running one: the profile
		// decided which commands were exec'd, which cannot change underneath them.
		var req struct {
			Profile string `json:"profile"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if req.Profile != "" {
			if _, _, ok := s.cfg.Settings.Profile(req.Profile); !ok {
				writeErr(w, 400, fmt.Errorf("unknown profile %q", req.Profile))
				return
			}
		}
		updated, err := s.st.Update(slug, func(t *store.Task) error { t.Profile = req.Profile; return nil })
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, s.view(updated, true))

	case action == "git-identity" && r.Method == http.MethodPut:
		// Applies to sessions started afterwards: a running one keeps the
		// environment it was started with.
		var req struct {
			GitIdentity string `json:"gitIdentity"` // "" or "none": no identity
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		id := req.GitIdentity
		if id == settings.NoGitIdentity {
			id = ""
		}
		if _, ok := s.cfg.Settings.GitIdentity(id); id != "" && !ok {
			writeErr(w, 400, fmt.Errorf("unknown git identity %q", id))
			return
		}
		updated, err := s.st.Update(slug, func(t *store.Task) error { t.GitIdentity = id; return nil })
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, s.view(updated, true))

	case action == "scope" && r.Method == http.MethodPut:
		// How one container-backed service is provided to this task: shared,
		// task (its own), off, or "" for the profile's default.
		var req struct {
			Service string `json:"service"`
			Scope   string `json:"scope"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		switch req.Scope {
		case "", "shared", "task", "off":
		default:
			writeErr(w, 400, fmt.Errorf("scope must be shared, task, off or empty"))
			return
		}
		updated, err := s.st.Update(slug, func(t *store.Task) error {
			if req.Scope == "" {
				delete(t.Scopes, req.Service)
				return nil
			}
			if t.Scopes == nil {
				t.Scopes = map[string]string{}
			}
			t.Scopes[req.Service] = req.Scope
			return nil
		})
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, s.view(updated, true))

	case action == "hidden" && r.Method == http.MethodPut:
		var req struct {
			Hidden bool `json:"hidden"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		updated, err := s.st.Update(slug, func(t *store.Task) error { t.Hidden = req.Hidden; return nil })
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, s.view(updated, false))

	case action == "status" && r.Method == http.MethodPut:
		var req struct {
			Status store.Status `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		// Checked before the move, as Done parks the code it looks at. By hand:
		// warn, never block.
		warning := ""
		if req.Status == store.StatusDone && t.Status != store.StatusDone {
			if d := s.evidenceCheck(slug); !d.OK() {
				warning = d.Instruction()
			}
		}
		updated, notes, err := s.setStatus(slug, req.Status)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		v := s.view(updated, true)
		v.EvidenceWarning, v.Notes = warning, notes
		writeJSON(w, 200, v)

	case action == "park" && r.Method == http.MethodPost:
		// For a task that was Done before parking existed, or was kept.
		if n := len(s.terms.ForTask(slug)); n > 0 {
			writeErr(w, 409, fmt.Errorf("%s has %d open terminal(s): close them first", slug, n))
			return
		}
		p, err := task.Park(s.cfg, s.st, slug)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, p)

	case action == "stack/up" && r.Method == http.MethodPost:
		var req struct {
			ViaIDE []string `json:"viaIde"`
			Force  bool     `json:"force"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req) // body is optional
		s.refreshSlots("")
		st, err := stack.Up(s.cfg, slug, stack.UpOptions{ViaIDE: req.ViaIDE, Force: req.Force})
		var noMem stack.ErrNoMemory
		if errors.As(err, &noMem) {
			// Flagged rather than just worded, so the UI can offer to start
			// anyway instead of asking the user to go and free memory blind.
			writeJSON(w, 409, map[string]any{"error": noMem.Error(), "memoryBlock": true, "mem": noMem.State})
			return
		}
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		// starting the stack implies work is underway
		if t.Status == store.StatusOpen {
			_, _ = s.st.Update(slug, func(t *store.Task) error { t.Status = store.StatusInProgress; return nil })
		}
		writeJSON(w, 200, st)

	case action == "stack/down" && r.Method == http.MethodPost:
		st, err := stack.Down(s.cfg, slug)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, st)

	case action == "move" && r.Method == http.MethodPost:
		var req struct {
			To string `json:"to"`
			moveOptions
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if err := mayReach(r, req.To); err != nil {
			writeErr(w, http.StatusForbidden, err)
			return
		}
		if req.Check {
			look, err := s.lookMove(t, req.To)
			if err != nil {
				writeErr(w, 400, err)
				return
			}
			writeJSON(w, 200, look)
			return
		}
		res, err := s.moveTask(t, req.To, req.moveOptions)
		if errors.As(err, new(noCopyError)) { // moving without one is asked apart
			writeJSON(w, 409, map[string]any{"error": err.Error(), "noCopy": true})
			return
		}
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, res)

	case action == "stack" && r.Method == http.MethodGet:
		writeJSON(w, 200, stack.Get(s.cfg, slug))

	case action == "stack/log" && r.Method == http.MethodGet:
		n, _ := strconv.Atoi(r.URL.Query().Get("lines"))
		if n <= 0 || n > 2000 {
			n = 200
		}
		svc := r.URL.Query().Get("service")
		if svc == "" || strings.ContainsAny(svc, "/\\.") {
			writeErr(w, 400, fmt.Errorf("name a service"))
			return
		}
		writeJSON(w, 200, map[string]string{"service": svc, "log": stack.Tail(stack.LogPath(s.cfg, slug, svc), n)})

	case action == "permissions" && r.Method == http.MethodPut:
		var req struct {
			Dangerous bool `json:"dangerous"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		// Applies to sessions started from now on; a running agent keeps the mode
		// it was launched with, because the flag is fixed at exec time.
		updated, err := s.st.Update(slug, func(t *store.Task) error { t.Dangerous = req.Dangerous; return nil })
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, s.view(updated, true))

	case action == "git" && r.Method == http.MethodGet:
		base := map[string]string{}
		for _, rp := range t.Repos {
			base[rp.Name] = rp.BaseRef
		}
		writeJSON(w, 200, workspace.Stats(s.cfg, slug, base))

	case action == "resumable" && r.Method == http.MethodGet:
		// Before deciding what is free, ask the agent CLI what its own processes
		// are doing — a tab that ran /clear is writing an id nobody has claimed.
		s.reconcileClaims(slug)
		live := s.liveness(slug)
		out := []agent.Recorded{}
		for _, ps := range s.resumableAll(slug) {
			if live.claimed[ps.ID] {
				continue // already open in a tab of this task — nothing to resume
			}
			// Everything else is listed, but one that still has a writer is
			// reported as such rather than dropped: silently omitting the
			// conversation you are looking at looks like it was lost.
			ps.InUse = live.busyReason(ps) != ""
			if ps.InUse {
				ps.Attach = live.background[ps.ID]
			}
			out = append(out, ps)
		}
		writeJSON(w, 200, out)

	case action == "idea" && r.Method == http.MethodGet:
		// Opening the task is also when a workspace created before the ideas
		// repository was configured gets the skill; installing is idempotent.
		// Not into a parked one, whose own copy is waiting to come back.
		if t.CodeHere() == nil {
			_ = journal.InstallIdeaSkill(s.cfg, slug)
		}
		pages, err := journal.IdeaPages(s.cfg, slug)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]any{"enabled": journal.IdeasEnabled(s.cfg),
			"dir": journal.IdeaDir(s.cfg, slug), "pages": pages})

	case action == "idea/publish" && r.Method == http.MethodPost:
		p, err := journal.PublishIdeas(s.cfg, slug)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, p)

	case action == "journal" && r.Method == http.MethodGet:
		entries, err := journal.Read(s.cfg, slug)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		if entries == nil {
			entries = []journal.Entry{}
		}
		writeJSON(w, 200, entries)

	case action == "rationale" && r.Method == http.MethodGet:
		// Composed on the fly rather than read from disk: the document is only
		// written at Done or on an explicit generate, and "open the document"
		// should show what it says now, not what it said last time.
		repos := make([]string, 0, len(t.Repos))
		bases := map[string]string{}
		for _, r := range t.Repos {
			repos = append(repos, r.Name)
			bases[r.Name] = r.BaseRef
		}
		// A parked task's commits cannot be read any more: what was written
		// when it was done is the document.
		if t.CodeHere() != nil {
			if b, err := os.ReadFile(task.RationaleFile(s.cfg, slug)); err == nil {
				writeJSON(w, 200, map[string]string{"markdown": string(b), "path": task.RationaleFile(s.cfg, slug)})
				return
			}
		}
		md, err := journal.Compose(s.cfg, slug, journal.Options{Name: t.Name, Repos: repos, Bases: bases})
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		_, path := journal.DocPath(s.cfg, slug, repos)
		writeJSON(w, 200, map[string]string{"markdown": md, "path": path})

	case action == "rationale" && r.Method == http.MethodPost:
		var req struct {
			Narrate bool `json:"narrate"`
			Publish bool `json:"publish"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		path, err := s.writeRationale(t, req.Narrate)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		out := map[string]any{"path": path}
		if req.Publish {
			pub, err := journal.Publish(s.cfg, t.Slug, rationaleOptions(t))
			if err != nil {
				writeErr(w, 400, fmt.Errorf("written to %s, but publishing failed: %w", path, err))
				return
			}
			out["published"] = pub
		}
		writeJSON(w, 200, out)

	case action == "review" && r.Method == http.MethodPost:
		var req struct {
			Agent  string `json:"agent"` // empty: the task's own agent
			Model  string `json:"model"` // empty: the CLI's default
			Effort string `json:"effort"`
			Force  bool   `json:"force"` // the owner starts a round past the cap
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if !agent.Valid(req.Agent) {
			writeErr(w, 400, fmt.Errorf("unknown agent %q", req.Agent))
			return
		}
		kind := agent.Normalize(t.Agent)
		if req.Agent != "" {
			kind = agent.Normalize(req.Agent)
		}
		// It becomes one argument, but one starting with a dash would still be
		// read as a flag.
		model := strings.TrimSpace(req.Model)
		if strings.HasPrefix(model, "-") || strings.ContainsAny(model, " \t\r\n") {
			writeErr(w, 400, fmt.Errorf("%q is not a model name", req.Model))
			return
		}
		if !agent.ValidEffort(kind, req.Effort) {
			writeErr(w, 400, fmt.Errorf("%s has no effort level %q", kind, req.Effort))
			return
		}
		if err := review.Install(s.cfg, slug); err != nil {
			writeErr(w, 500, fmt.Errorf("could not write the review skill: %w", err))
			return
		}
		// The branch checked out now, which an agent may have switched since the
		// task was created.
		branches := workspace.Branches(s.cfg, slug)
		repos := make([]review.Repo, 0, len(t.Repos))
		for _, tr := range t.Repos {
			b := branches[tr.Name]
			if b == "" || b == "HEAD" {
				b = tr.Branch
			}
			repos = append(repos, review.Repo{Name: tr.Name, Branch: b, BaseRef: tr.BaseRef})
		}
		// A reviewer agent is a review round like the AI pass, under the same cap.
		round, err := review.BeginRound(s.cfg, slug, review.ByAgent, s.changes(t), req.Force)
		if err != nil {
			writeRoundErr(w, err)
			return
		}
		sess, err := s.launchAgent(slug, kind, "review "+string(kind), agent.Options{
			Dangerous: t.Dangerous, Model: model, Effort: req.Effort, Prompt: review.PromptRound(repos, round)})
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 201, sess)

	case action == "changes" || strings.HasPrefix(action, "changes/"):
		s.handleChanges(w, r, t, strings.TrimPrefix(strings.TrimPrefix(action, "changes"), "/"))

	case action == "usage" && r.Method == http.MethodGet:
		u, err := usage.ForWorkspace(agent.ClaudeDir(s.cfg.Home), s.cfg.WorkspaceDir(slug))
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, u)

	case action == "terminals" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.terms.ForTask(slug))

	case action == "terminals" && r.Method == http.MethodPost:
		var req struct {
			Kind     string `json:"kind"` // "shell" (default) or "agent"
			Dir      string `json:"dir"`  // relative to the workspace
			Resume   bool   `json:"resume"`
			ResumeID string `json:"resumeId"`
			// Attach opens a conversation that a background session of the CLI
			// is running (see agent.Recorded.Attach), by its session id.
			Attach string `json:"attach"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		dir := s.cfg.WorkspaceDir(slug)
		if req.Dir != "" {
			resolved, err := files.SafeJoin(dir, req.Dir)
			if err != nil {
				writeErr(w, 400, err)
				return
			}
			dir = resolved
		}
		var sess *term.Session
		var err error
		// "claude" is still accepted: it is what this endpoint was called with
		// before the agent could be chosen.
		if req.Attach != "" {
			// The background session stays the conversation's only writer: this
			// tab only shows it, and leaving the tab leaves it running. A shell
			// tab, not an agent one, so it claims nothing and its exit releases
			// nothing. The job id comes from the CLI's registry, never the request.
			_, ok := recordedIn(s.resumableAll(slug), req.Attach)
			job := s.liveness(slug).background[req.Attach]
			if !ok || job == "" {
				writeErr(w, 409, fmt.Errorf("conversation %s is not running as a background session of this task", req.Attach))
				return
			}
			sess, err = s.terms.Start(slug, term.KindShell, "claude ⇄", s.cfg.WorkspaceDir(slug),
				[]string{s.cfg.ClaudeBin, "attach", job}, s.taskEnv(slug))
		} else if req.Kind == term.KindAgent || req.Kind == "claude" {
			resumeID := req.ResumeID
			if resumeID != "" || req.Resume {
				// One pass over the transcripts answers both questions below, and
				// reading them is the expensive part of this request.
				s.reconcileClaims(slug)
				all := s.resumableAll(slug)
				live := s.liveness(slug)
				if resumeID == "" {
					// Back-compat: "just resume the latest" picks the newest
					// transcript that is not still being written.
					for _, rec := range all {
						if live.busyReason(rec) == "" {
							resumeID = rec.ID
							break
						}
					}
				}
				if resumeID != "" {
					rec, ok := recordedIn(all, resumeID)
					// A conversation belongs to the workspace it was recorded in, and
					// the agent CLI resolves --resume against its own working
					// directory. Handing it another task's id starts a process that
					// exits immediately with "No conversation found with session ID",
					// leaving a dead tab and no hint of what went wrong — so refuse it
					// here, where the reason is known.
					if !ok {
						writeErr(w, 400, fmt.Errorf(
							"conversation %s was not recorded in %s — it belongs to another task",
							resumeID, slug))
						return
					}
					// Two processes on one transcript interleave their turns into it
					// and neither can see what the other wrote. The list is refreshed
					// on a timer, so a button can be a few seconds out of date; this
					// is the check that actually holds.
					if why := live.busyReason(rec); why != "" {
						writeErr(w, 409, fmt.Errorf(
							"conversation %s cannot be resumed: %s", resumeID, why))
						return
					}
				}
			}
			sess, err = s.startAgent(slug, resumeID)
		} else {
			sess, err = s.terms.Start(slug, term.KindShell, "shell", dir, []string{shell()}, s.taskEnv(slug))
		}
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 201, sess)

	case strings.HasPrefix(action, "terminals/") && r.Method == http.MethodPut:
		var req struct {
			Title string `json:"title"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		sess, ok := s.terms.Get(strings.TrimPrefix(action, "terminals/"))
		if !ok {
			writeErr(w, 404, fmt.Errorf("no such terminal session"))
			return
		}
		sess.SetTitle(req.Title)
		writeJSON(w, 200, sess)

	case strings.HasPrefix(action, "terminals/") && r.Method == http.MethodDelete:
		s.terms.Close(strings.TrimPrefix(action, "terminals/"))
		writeJSON(w, 200, map[string]string{"closed": strings.TrimPrefix(action, "terminals/")})

	case action == "reveal" && r.Method == http.MethodPost:
		dir := s.cfg.WorkspaceDir(slug)
		if rel := r.URL.Query().Get("path"); rel != "" {
			if p, err := files.SafeJoin(dir, rel); err == nil {
				dir = p
			}
		}
		if err := revealInFileManager(dir); err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]string{"revealed": dir})

	case action == "files" && r.Method == http.MethodGet:
		entries, err := files.List(s.cfg.WorkspaceDir(slug), r.URL.Query().Get("path"))
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, entries)

	case action == "file" && r.Method == http.MethodGet:
		fc, err := files.Read(s.cfg.WorkspaceDir(slug), r.URL.Query().Get("path"))
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, fc)

	default:
		writeErr(w, 404, fmt.Errorf("no route for %s %s", r.Method, r.URL.Path))
	}
}

func shell() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		return sh
	}
	return "/bin/zsh"
}

// Project settings: base folders and per-repo copy lists and IDEs, written back
// into config.json. These are the defaults every future workspace is built from.
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	type projectView struct {
		Name       string   `json:"name"`
		Path       string   `json:"path"`
		Base       string   `json:"base"`
		Core       bool     `json:"core,omitempty"`
		Copy       []string `json:"copy"`
		Overridden bool     `json:"overridden"`
		Default    []string `json:"default"`
		IDE        string   `json:"ide"`
		IDEDetect  string   `json:"ideDetected"`
	}
	switch r.Method {
	case http.MethodGet:
		out := struct {
			BaseFolders []string      `json:"baseFolders"`
			Projects    []projectView `json:"projects"`
			IDEs        []string      `json:"ides"`
		}{BaseFolders: s.cfg.Settings.BaseFolders, IDEs: ide.Available(s.cfg.Home)}
		for _, rp := range s.cfg.Repos {
			cp, overridden := s.cfg.Settings.EffectiveCopy(rp.Name, rp.Main)
			// JSON null for an empty list makes every consumer special-case it
			if cp == nil {
				cp = []string{}
			}
			def := settings.ReadWorktreeInclude(rp.Main)
			if def == nil {
				def = []string{}
			}
			out.Projects = append(out.Projects, projectView{
				Name: rp.Name, Path: rp.Main, Base: filepath.Dir(rp.Main), Core: rp.Core,
				Copy: cp, Overridden: overridden,
				Default:   def,
				IDE:       s.cfg.Settings.IDE(rp.Name),
				IDEDetect: ide.Detect(rp.Main),
			})
		}
		writeJSON(w, 200, out)

	case http.MethodPut:
		var req struct {
			AddBase    string   `json:"addBase"`
			RemoveBase string   `json:"removeBase"`
			Project    string   `json:"project"`
			Copy       []string `json:"copy"`
			ResetCopy  bool     `json:"resetCopy"`
			IDE        *string  `json:"ide"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if req.AddBase != "" {
			if fi, err := os.Stat(req.AddBase); err != nil || !fi.IsDir() {
				writeErr(w, 400, fmt.Errorf("%s is not a directory", req.AddBase))
				return
			}
		}
		// Save writes the whole file, so it must start from what is on disk
		// now, not from what this server read at some point. While config.json
		// fails to parse, the settings in memory are empty: saving them
		// replaced the file with next to nothing. And an agent or a person may
		// have edited the file since — a profile added by hand was dropped by
		// the next edit made here.
		s.settingsMu.Lock()
		defer s.settingsMu.Unlock()
		if s.cfg.LoadErr != nil && !s.cfg.NotConfigured() {
			writeErr(w, 409, fmt.Errorf("config.json has an error, so it is not written: %v — fix the file and re-check first", s.cfg.LoadErr))
			return
		}
		cur, err := settings.Load(s.cfg.StateDir)
		if err != nil && !errors.Is(err, settings.ErrNotConfigured) {
			writeErr(w, 409, fmt.Errorf("config.json has changed and has an error, so it is not written: %v", err))
			return
		}
		if req.AddBase != "" {
			cur.AddBaseFolder(req.AddBase)
		}
		if req.RemoveBase != "" {
			cur.RemoveBaseFolder(req.RemoveBase)
		}
		if req.Project != "" {
			if req.IDE != nil {
				cur.SetIDE(req.Project, *req.IDE)
			}
			cur.SetRepo(req.Project, func(p *settings.Repo) {
				if req.Copy == nil && !req.ResetCopy {
					return // an IDE-only update must not clear the copy list
				}
				if req.ResetCopy {
					p.Copy = nil // fall back to the repo's own .worktreeinclude
				} else {
					p.Copy = req.Copy
				}
			})
		}
		if err := cur.Save(); err != nil {
			writeErr(w, 500, err)
			return
		}
		s.cfg.Settings, s.cfg.LoadErr = cur, nil
		s.cfg.Reload() // base folders may have changed the project list
		s.handleSettings(w, &http.Request{Method: http.MethodGet, Host: r.Host})

	default:
		writeErr(w, 405, fmt.Errorf("method not allowed"))
	}
}

// setStatus moves a task, with everything that closing one entails.
//
// Shared with the orchestrator rather than left inline in the HTTP handler: a
// task it moves to Done must get the same rationale document and the same
// stack teardown as one moved by clicking the button. A
// second, quieter path to Done would mean work that closes itself leaves no
// record — which is the one case where the record matters most.
//
// Done parks the task's code in the background, and leaving Done brings it
// back, which the returned notes are about.
func (s *Server) setStatus(slug string, status store.Status) (*store.Task, []string, error) {
	if !store.ValidStatus(status) {
		return nil, nil, fmt.Errorf("invalid status %q", status)
	}
	if status != store.StatusDone {
		t, notes, err := task.Reopen(s.cfg, s.st, slug, status)
		if len(notes) > 0 {
			// Counted, here and in park: the texts can name files of the
			// workspace, and the answer and the card show them.
			log.Printf("task %s: reopened, %d note(s)", slug, len(notes))
		}
		return t, notes, err
	}
	// Done again, of a task whose code is parked: nothing below can read it any
	// more, and the rationale would be written anew without its commits.
	if t, err := s.st.Get(slug); err == nil && t.Status == status && t.CodeHere() != nil {
		return t, nil, nil
	}
	// With the Review tab hidden, nothing it would resolve (an approval, a
	// blocking thread) can be given, so nothing it would check holds Done.
	if !s.cfg.Settings.ReviewTabDisabled() {
		if err := review.CheckDone(s.cfg, slug); err != nil {
			return nil, nil, err
		}
	}
	// Not under a companion, which exports a closed task and then deletes it.
	park := s.companion == nil && s.cfg.Settings != nil && !s.cfg.Settings.KeepDoneCode
	updated, err := s.st.Update(slug, func(t *store.Task) error {
		t.Status = status
		if park {
			// On record from the start: a restart before it is parked resumes it.
			t.Parked = &store.Parked{At: time.Now().UTC(), Pending: true}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	// Closing the task is the last moment the record is complete, so the
	// document is written now. No narrative: that spends tokens, and is a
	// deliberate click rather than a side effect of moving a card.
	if path, err := s.writeRationale(updated, false); err != nil {
		log.Printf("task %s: could not write the rationale document: %v", slug, err)
	} else {
		log.Printf("task %s: rationale written to %s", slug, path)
	}
	// The retro reads the record, so it runs after the rationale and before
	// anything is torn down; in the background, as it asks a model.
	var last sync.WaitGroup // what still needs the workspace
	last.Go(func() { s.retro(updated) })
	// Publishing talks to the ledger's server, so it runs in the background:
	// closing a task must not wait on a network round trip.
	if journal.PublishOnDone(s.cfg) {
		last.Go(func() { s.publishLedger(updated) })
	}
	// Done also closes every terminal and agent session of the task — after the
	// rationale, which may still read their transcripts, and for the same reason
	// delete does: a finished task must leave nothing running in the background.
	if n := s.terms.CloseTask(slug); n > 0 {
		log.Printf("task %s: closed %d session(s) on done", slug, n)
	}
	// Moving to Done tears the stack down: an idle instance otherwise holds a
	// port slot and a lot of RAM.
	if st := stack.Get(s.cfg, slug); st.Up {
		if _, err := stack.Down(s.cfg, slug); err != nil {
			log.Printf("task %s: auto stack down failed: %v", slug, err)
		}
	}
	if park {
		go func() {
			last.Wait()
			s.park(slug)
		}()
	}
	return updated, nil, nil
}

// park puts a Done task's code away and logs the outcome; the board shows it
// too, from the task's record.
func (s *Server) park(slug string) {
	p, err := task.Park(s.cfg, s.st, slug)
	if errors.Is(err, task.ErrNotDone) {
		return // reopened before its turn came
	}
	if err != nil {
		log.Printf("task %s: its code was not parked: %v", slug, err)
		return
	}
	for _, r := range p.Repos {
		log.Printf("task %s: parked %s at %s, uncommitted work on %q", slug, r.Name, r.Head, r.Pushed)
	}
	if n := len(p.Kept); n > 0 {
		log.Printf("task %s: %d part(s) could not be parked and stay, the card says why", slug, n)
	}
}

// resumeParks finishes what a restart interrupted.
func (s *Server) resumeParks() {
	tasks, err := s.st.List()
	if err != nil {
		return
	}
	for _, t := range tasks {
		if t.Status == store.StatusDone && t.Parked != nil && t.Parked.Pending {
			s.park(t.Slug)
		}
	}
}

// publishLedger publishes the task's rationale document to the ledger and
// logs the outcome: it runs in the background, so nobody else would see it.
func (s *Server) publishLedger(t *store.Task) {
	pub, err := journal.Publish(s.cfg, t.Slug, rationaleOptions(t))
	switch {
	case err != nil:
		log.Printf("task %s: could not publish to the ledger: %v", t.Slug, err)
	case pub.Skipped != "":
		log.Printf("task %s: ledger publish skipped — %s", t.Slug, pub.Skipped)
	default:
		log.Printf("task %s: published %s to the ledger on %s %s", t.Slug, pub.Path, pub.Branch, pub.Link)
	}
}

func rationaleOptions(t *store.Task) journal.Options {
	repos := make([]string, 0, len(t.Repos))
	bases := map[string]string{}
	for _, r := range t.Repos {
		repos = append(repos, r.Name)
		bases[r.Name] = r.BaseRef
	}
	return journal.Options{Name: t.Name, Repos: repos, Bases: bases}
}

// writeRationale composes the workspace's design-rationale document.
func (s *Server) writeRationale(t *store.Task, narrate bool) (string, error) {
	repos := make([]string, 0, len(t.Repos))
	bases := map[string]string{}
	for _, r := range t.Repos {
		repos = append(repos, r.Name)
		bases[r.Name] = r.BaseRef
	}
	opt := journal.Options{Name: t.Name, Repos: repos, Bases: bases}
	if narrate {
		doc, err := journal.Compose(s.cfg, t.Slug, opt)
		if err != nil {
			return "", err
		}
		if n, err := journal.Narrate(s.cfg.ClaudeBin, doc); err != nil {
			log.Printf("task %s: narrative skipped: %v", t.Slug, err)
		} else {
			opt.Narrate = n
		}
	}
	return journal.Write(s.cfg, t.Slug, opt)
}

// revealInFileManager opens a directory in the desktop's own file browser.
// fride serves a browser UI but runs locally, so the server is the only part
// that can do this — the page itself cannot open Finder.
func revealInFileManager(dir string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", dir)
	case "windows":
		cmd = exec.Command("explorer", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		// Windows explorer exits non-zero even when it worked, so a failure is
		// only worth reporting when it also said something.
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("could not open the folder: %s", msg)
		}
		if runtime.GOOS != "windows" {
			return fmt.Errorf("could not open the folder: %w", err)
		}
	}
	return nil
}

func (s *Server) handleInstances(w http.ResponseWriter, r *http.Request) {
	type inst struct {
		K       int            `json:"k"`
		Name    string         `json:"name"`
		Exists  bool           `json:"exists"`
		Ports   map[string]int `json:"ports"`
		Holding []int          `json:"listening"`
	}
	out := []inst{} // non-nil: see ForTask
	for _, e := range stack.Registry(s.cfg) {
		i := inst{K: e.K, Name: e.Name, Ports: map[string]int{}}
		if _, err := s.st.Get(e.Name); err == nil {
			i.Exists = true
		}
		if ports, _, err := stack.Ports(s.cfg, e.Name); err == nil {
			i.Ports = ports
			for _, port := range ports {
				if stack.PortHeldCached(port) {
					i.Holding = append(i.Holding, port)
				}
			}
		}
		out = append(out, i)
	}
	writeJSON(w, 200, out)
}

// ---------------------------------------------------------------- terminal ws

// wsAllowed is the Origin/Host check of the terminal socket, a method so it can
// consult the real port.
//
// This matters more than the HTTP case: a WebSocket handshake is NOT subject to
// the same-origin policy, so without this check any page you visit could open a
// socket to a terminal session and both read its output and inject keystrokes.
func (s *Server) wsAllowed(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		// A non-browser client: the CLI here, another node of the fleet,
		// or an engine's front. Being a fleet caller is not enough on its
		// own: that is any device of the user's, browsers included
		// (fleetGuard).
		if _, ok := fleet.Caller(r); ok || fromFront(r) {
			return r.Host == fleet.Host
		}
		return s.allowedHost(r.Host)
	}
	return s.allowedOrigin(o) && s.allowedHost(r.Host)
}

// acceptWS completes the handshake of a terminal socket wsAllowed admitted.
func acceptWS(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	// The library's own origin check only compares Origin with Host, which a
	// DNS-rebinding page passes: it names its own domain in both. wsAllowed has
	// already made the real check, so the library's is switched off.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	// The library refuses a message over 32 KiB by default. A paste arrives as
	// one "data" message, and a terminal's first message is its scrollback,
	// up to 256 KiB, which the fleet relay reads like any other.
	conn.SetReadLimit(-1)
	return conn, nil
}

type wsIn struct {
	Type string `json:"type"` // "data" | "resize"
	Data string `json:"data"`
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

func (s *Server) handleTermWS(w http.ResponseWriter, r *http.Request) {
	if !s.wsAllowed(r) {
		http.Error(w, "forbidden: unexpected Origin or Host", http.StatusForbidden)
		return
	}
	if at := r.URL.Query().Get("node"); !s.isSelf(at) && (s.fleet != nil || strings.Contains(at, "@")) {
		to, err := s.remote(at)
		if err != nil {
			http.Error(w, err.Error(), remoteErrStatus(err))
			return
		}
		typed := func() {}
		if to.bucket != "" {
			typed = func() { s.buckets.use(to.bucket) }
		}
		to.relayTerm(w, r, typed)
		return
	}
	id := r.URL.Query().Get("id")
	sess, ok := s.terms.Get(id)
	if !ok {
		http.Error(w, "no such terminal session", 404)
		return
	}
	conn, err := acceptWS(w, r)
	if err != nil {
		return
	}
	// Only a failed Read ends this handler, and a Read that met the browser's
	// close frame has already answered it: no close handshake is left to do.
	defer conn.CloseNow()
	// The request's context stays valid after the hijack until this handler
	// returns (http.Hijacker): the socket's lifetime. A Write still pending
	// then is cancelled, which closes the connection.
	ctx := r.Context()

	out, cancel := sess.Subscribe()
	defer cancel()

	// The program is made to repaint for this browser once the browser has sent
	// its first size, not at some delay after connecting. A tab that is not on
	// screen sits in a hidden pane and its terminal keeps xterm's default 80x24
	// until it is first shown; a repaint before then is laid out for the wrong
	// width. Showing the tab later sends a size the PTY already has, which is no
	// SIGWINCH and so no repaint, and the mangled screen stayed.
	measured := false

	done := make(chan struct{})
	go func() { // pty -> browser
		defer close(done)
		for chunk := range out {
			if err := conn.Write(ctx, websocket.MessageBinary, chunk); err != nil {
				return
			}
		}
		// The process exited: tell the browser, or its tab stays "connected"
		// (it marks a tab dead only from onclose) and the blocked Read below
		// never returns. A no-op if the browser left first.
		_ = conn.Close(websocket.StatusNormalClosure, "process exited")
	}()

loop:
	for { // browser -> pty
		_, msg, err := conn.Read(ctx)
		if err != nil {
			break
		}
		var in wsIn
		if err := json.Unmarshal(msg, &in); err != nil {
			continue
		}
		switch in.Type {
		case "data":
			if err := sess.Write([]byte(in.Data)); err != nil {
				break loop
			}
		case "resize":
			_ = sess.Resize(in.Rows, in.Cols)
			if !measured && in.Rows > 0 && in.Cols > 0 {
				measured = true
				go sess.Redraw()
			}
		}
	}
	<-doneOrTimeout(done)
}

func doneOrTimeout(done chan struct{}) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		close(out)
	}()
	return out
}

// Listen starts the HTTP server on the given port, loopback only.
func (s *Server) Listen(port int) error {
	ln, err := s.bind(port)
	if err != nil {
		return err
	}
	addr := ln.Addr().String()
	srv := &http.Server{
		Handler:           s.guard(s.Routes()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.background()
	if s.buckets != nil {
		go s.runBuckets()
	}
	log.Printf("fride listening on http://%s", addr)
	return srv.Serve(ln)
}

// background starts what runs beside the requests.
func (s *Server) background() {
	// Folders may have been deleted while this was not running.
	workspace.PruneStale(s.cfg)
	go s.expireTrash()
	go s.resumeParks()
	go doctor.Refresh(s.cfg)
	go s.watchPRs()
	go s.qualityLoop() // config.json's quality schedule; idle without one
}

// bind listens on port and records it in config.PortFile, so the CLI of
// this FrIDE home finds this server even when it runs on --port: on the
// default port it could reach another FrIDE, with other tasks, whose
// answers read like a lookup bug ("no task …"). Written only once bound, so
// a failed bind never points the file at whatever holds the port.
func (s *Server) bind(port int) (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return nil, err
	}
	s.port = ln.Addr().(*net.TCPAddr).Port
	if err := atomicfile.Write(config.PortFile(s.cfg.StateDir), []byte(strconv.Itoa(s.port)+"\n"), 0o644); err != nil {
		log.Printf("record the port: %v — the CLI finds this server only on $FRIDE_PORT or 7777", err)
	}
	return ln, nil
}
