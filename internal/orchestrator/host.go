// Package orchestrator runs one supervising agent above the per-task ones.
//
// It does two jobs that used to need a person. It turns a sentence into a
// workspace ("start a task with backend and frontend off main on
// feat/xyz"), and — once put into orchestrator mode over a set of tasks — it
// watches their agents, answers the questions they stop on, nudges the ones
// that have stalled, and escalates to the user when it genuinely cannot decide.
//
// The reasoning is done by a headless Claude Code session that can read files
// but has no shell and cannot write (see brain.go). Every effect it has on the
// machine goes through the Host below, so what the orchestrator can do is a
// list in one file rather than whatever a shell happened to allow.
package orchestrator

import (
	"time"

	"github.com/Icewater1337/fride/internal/agent"
	"github.com/Icewater1337/fride/internal/forge"
)

// RepoInfo is one repository the orchestrator may enrol in a new task.
type RepoInfo struct {
	Name   string `json:"name"`
	Core   bool   `json:"core,omitempty"`
	Base   string `json:"defaultBase,omitempty"`
	Exists bool   `json:"exists"`
}

// TaskInfo is a task as the orchestrator sees it.
type TaskInfo struct {
	Slug      string   `json:"slug"`
	Name      string   `json:"name"`
	Status    string   `json:"status"`
	Agent     string   `json:"agent"`
	Profile   string   `json:"profile,omitempty"`
	Branch    string   `json:"branch,omitempty"`
	Repos     []string `json:"repos"`
	StackUp   bool     `json:"stackUp"`
	Entry     string   `json:"entry,omitempty"`
	Attention bool     `json:"attention"`
	Hidden    bool     `json:"hidden,omitempty"`
}

// NewRepo is one repository of a task being created, and where it branches from.
type NewRepo struct {
	Name    string `json:"name"`
	BaseRef string `json:"baseRef,omitempty"`
}

// NewTask is a task creation request, in the same shape the New task dialog
// submits — so a task the orchestrator makes is indistinguishable from one made
// by hand.
type NewTask struct {
	Name    string    `json:"name"`
	Repos   []NewRepo `json:"repos"`
	Branch  string    `json:"branch,omitempty"`
	Profile string    `json:"profile,omitempty"`
	Agent   string    `json:"agent,omitempty"`
	// Dangerous is nil when the orchestrator did not say: the host's default
	// (orchestrator.dangerous in config.json) applies.
	Dangerous  *bool `json:"dangerous,omitempty"`
	StartAgent bool  `json:"startAgent,omitempty"`
	// GitIdentity is an identity id, "none", or empty for the IDE's own
	// choice: by the first repository's host, then git.default.
	GitIdentity string `json:"gitIdentity,omitempty"`
}

// GitIdentity is one git identity a new task can be created with. Never its
// token: the orchestrator only names it.
type GitIdentity struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	Host  string `json:"host"`
}

// Conversation is one recorded conversation of a task, as an option for
// picking the work back up.
type Conversation struct {
	ID           string    `json:"id"`
	Messages     int       `json:"messages"`
	LastActivity time.Time `json:"lastActivity"`
	// Busy says why this one cannot be reopened, and is empty when it is free.
	// Two processes on one transcript interleave their turns into it and neither
	// can see what the other wrote, so this is a refusal, not a warning.
	Busy string `json:"busy,omitempty"`
}

// RepoState is what one repository of a task has to show for itself. It is the
// answer to "has this agent actually done anything", which is otherwise only
// available by running git — so it is handed over rather than dug for. The
// brain cannot dig for it anyway: a worktree's git data lives in its main
// checkout, outside the workspaces root its read tools are confined to, and
// asking the task's agent to run `git status` for it was the only way left.
type RepoState struct {
	Name   string `json:"name"`
	Branch string `json:"branch,omitempty"`
	// Ahead counts the commits since the task's base.
	Ahead   int `json:"ahead"`
	Dirty   int `json:"dirty"`
	Added   int `json:"added"`
	Deleted int `json:"deleted"`
	// Head is the commit checked out, and Subject its first line.
	Head    string `json:"head,omitempty"`
	Subject string `json:"subject,omitempty"`
	// Upstream is the branch it tracks, "" when it tracks none — it was never
	// pushed. Unpushed and Behind count the commits on either side, as of the
	// worktree's last fetch.
	Upstream string `json:"upstream,omitempty"`
	Unpushed int    `json:"unpushed,omitempty"`
	Behind   int    `json:"behind,omitempty"`
	// Changes are its uncommitted files, as `git status --short` lines.
	Changes []string `json:"changes,omitempty"`
	// PR is its branch's pull request as the forge last described it: CI,
	// conflicts, reviews. Nil when it has none, or none is known.
	PR *forge.PR `json:"pr,omitempty"`
}

// Detail is the expensive half of looking at a task: several git commands per
// repository, and a walk of the transcript directory. It is fetched only for
// the tasks in a turn that is actually going to be taken, never on every tick.
type Detail struct {
	Repos []RepoState `json:"repos,omitempty"`
	// Resumable is the conversations recorded for this workspace. It is what
	// makes picking work back up possible: a fresh session starts with no
	// memory, and for a task that is half-done that is a real loss.
	Resumable []Conversation `json:"resumable,omitempty"`
	// Proof says whether the change was proven (`fride proof`), what `fride
	// pr` did with it, and whether the agent opened a pull request around it.
	// A pull request without proof is unfinished work, and from the agent's
	// words alone it looks finished. Empty when there is nothing to say.
	Proof string `json:"proof,omitempty"`
}

// BlockedTrust is Observation.Blocked while a Claude Code agent waits at its
// folder-trust question rather than on a tool.
const BlockedTrust = "Claude Code's folder-trust question"

// AgentQuestion is the multiple-choice question an agent waits on.
type AgentQuestion struct {
	// ID is the tool call's, which tells one question from the next, and Time
	// is when the agent asked it.
	ID        string           `json:"id"`
	Time      time.Time        `json:"time"`
	Questions []agent.Question `json:"questions"`
	// Threads are the inbox threads it has been passed on to. Set by the
	// monitor (ask.go), not the host.
	Threads []int `json:"threads,omitempty"`
}

// Observation is one look at a supervised task: what its agent has said since
// the last look, and whether it is waiting for anybody.
type Observation struct {
	Task TaskInfo `json:"task"`
	// Running is whether an agent session of this task is alive at all. False
	// means there is nothing to nudge — the tab was closed or the process died.
	Running bool `json:"running"`
	// Waiting is the same signal the board's amber dot uses: the agent has
	// stopped producing output, so its turn is over and it is at the prompt.
	Waiting bool `json:"waiting"`
	// Idle is how long it has been quiet, which separates "just finished" from
	// "has been sitting there for ten minutes".
	Idle time.Duration `json:"idle"`
	// Stalled is how long a running agent, not at its prompt, has written no
	// turn, once that is past stallAfter; zero otherwise. Set by the monitor
	// (heartbeat.go), not the host.
	Stalled time.Duration `json:"stalled,omitempty"`
	// LastWords is, with Stalled, the last thing the agent said: whether it
	// finished or hung is read from it, and the turns that said it have
	// usually been shown already.
	LastWords string `json:"lastWords,omitempty"`
	// Blocked names a tool the agent asked to use and has not had answered,
	// meaning it has stopped on a confirmation dialog rather than at its prompt.
	// Nothing may be typed at it in that state — see agent.Pending. It is
	// BlockedTrust while a fresh agent waits at its folder-trust question.
	Blocked string `json:"blocked,omitempty"`
	// Asked is, while Blocked is agent.QuestionTool, what the question asks:
	// its text and its options, which the agent's turns do not carry. Nil when
	// the call could not be read as a question.
	Asked *AgentQuestion `json:"asked,omitempty"`
	// Failed is the API error the agent's latest turn ended on, nil when it
	// ended any other way. Only looked for while it is waiting and not
	// blocked: then it is sitting at its prompt with its work cut off, which
	// from the outside looks exactly like an agent that has finished.
	Failed *agent.Failure `json:"failed,omitempty"`
	// Turns is what the agent has said since the cursor. Empty means it has been
	// quiet, which is itself worth reporting.
	Turns []agent.Turn `json:"turns,omitempty"`
	// Screen is the fallback for agents whose conversation cannot be read as a
	// transcript, and is lossy — see term.Session.Screen.
	Screen string `json:"screen,omitempty"`
	// Detail is filled in only when this observation is about to be shown to
	// the orchestrator, because gathering it costs a handful of git commands.
	Detail *Detail `json:"detail,omitempty"`
	// Cursor is what to pass back next time.
	Cursor string `json:"-"`
}

// Host is everything the orchestrator can reach outside itself. It exists so
// the orchestrator can be built and tested without a server, and so the whole
// blast radius of a supervising agent is one interface.
type Host interface {
	Repos() []RepoInfo
	// Profiles are the ways the stack can boot, from config.json.
	Profiles() []string
	// GitIdentities are the identities a new task can be created with.
	GitIdentities() []GitIdentity
	Tasks() []TaskInfo
	// Finished are the done tasks Tasks leaves out, by slug and name only:
	// enough to find past work the user asks about, too little to supervise.
	Finished() []TaskInfo
	CreateTask(NewTask) (TaskInfo, error)
	SetStatus(slug, status string) error
	// RecordEvidence adds an evidence note ("evidence P1: ...") to the task's
	// decision log, so a merged task's evidence needs nothing of its agent.
	// The note is checked like any other when the task moves to Done.
	RecordEvidence(slug, text string) error
	StackUp(slug string) error
	StackDown(slug string) error
	// StartAgent opens a FRESH agent session in the task's workspace, beside any
	// that is already running. It begins with no memory of what came before,
	// which for a half-done task is a real loss — see ResumeAgent.
	StartAgent(slug string) error
	// ResumeAgent reopens a recorded conversation, so the work carries on with
	// everything the agent already knew. An empty id means the most recent one
	// that is free to reopen.
	ResumeAgent(slug, conversationID string) error
	// Send types one instruction into the task's live agent and submits it.
	Send(slug, text string) error
	// Observe reports what has happened in a task since cursor. It is called on
	// every tick, so it stays cheap.
	Observe(slug, cursor string) (Observation, error)
	// Detail is the expensive half, fetched only for a turn being taken.
	Detail(slug string) Detail
	// GitState is where each of the task's worktrees stands: branch, last
	// commit, upstream, uncommitted files. Read-only, and the part of Detail
	// a turn without observations is given too.
	GitState(slug string) []RepoState
	// PullRequests are the task's pull requests whose news is to be typed
	// into its agent (prfeedback.go), one per repository that has one, as
	// last looked up: cheap, it is called on every tick. Empty when there are
	// none, or when FrIDE is not to tell agents about them.
	PullRequests(slug string) []forge.PR
	// Notify tells whoever sent an inbox message that its thread has news.
	// What that means — a command, nothing at all — is the host's to decide.
	Notify(Note) error
	// PanelModel is the model for turns that build panels; "" keeps those on
	// the routine one.
	PanelModel() string
}

// Note is one round of news for an inbox thread: the thread as it stands now,
// and the messages added to it since the last note. The sender's own messages
// are left out; they know what they said.
type Note struct {
	Thread   Thread    `json:"thread"`
	Messages []Message `json:"messages"`
	// Text is the same, rendered for a person: what a command that only
	// forwards it somewhere (a chat, a push service) would send.
	Text string `json:"text"`
	// Asks is set when this note carries the question the thread waits on. A
	// thread stays needs_reply until its sender answers, and the progress
	// notes that arrive meanwhile are news, not the question asked again.
	Asks bool `json:"asks,omitempty"`
}
