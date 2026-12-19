package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// The inbox is how work reaches FrIDE from outside it: a voice note relayed by
// an assistant, a chat bridge, a script. Anything that can run `fride in` or
// POST to the local API can hand the orchestrator a message, and gets back a
// thread to follow.
//
// It is a queue in front of the orchestrator rather than a second way of
// talking to it, for two reasons. A message can arrive while a turn is
// running, and Say refuses then — right for a person at the keyboard, who can
// send it again, wrong for a relay that has nobody to retry. And whoever sent
// it is not watching the board, so what came of it has to be kept somewhere
// they can read later: its thread.

// Thread statuses.
const (
	ThreadQueued   = "queued"      // waiting to be read
	ThreadRouting  = "routing"     // being read now
	ThreadActive   = "active"      // handed to one or more tasks, which are followed
	ThreadAsking   = "needs_reply" // the orchestrator asked something back
	ThreadAnswered = "answered"    // dealt with in the answer; there is no task to follow
	ThreadHanded   = "handed_over" // handed to one or more tasks, and not followed: nobody asked for that
	ThreadDone     = "done"        // every task it went to has been closed
	ThreadClosed   = "closed"      // the user stopped following it
	ThreadFailed   = "failed"      // it could not be read, even after retrying
)

const (
	// maxInboxText bounds one message. A relay forwards an instruction or an
	// excerpt; a whole meeting transcript is a different job, and would make
	// every turn that recaps the thread pay for it again.
	maxInboxText = 64 << 10
	// maxInboxAttempts is how often a message is offered to a brain that fails.
	// Retried, because the usual failure is passing (no network, not signed
	// in); bounded, because a message that fails every time would otherwise
	// hold up the queue behind it forever.
	maxInboxAttempts = 3
	// keepThreads bounds the stored threads. Only finished ones are dropped.
	keepThreads = 200
	// heldTimeout is how long an instruction waits for an agent that is not
	// running at all. Past it, something went wrong starting the agent, and
	// saying so beats typing a stale instruction into whatever is there by
	// then. An agent that is running and busy is not timed out: it reaches its
	// prompt when its turn ends, however long that takes, and dropping the
	// instruction meanwhile lost work nobody would have known to resend.
	heldTimeout = 10 * time.Minute
)

// Thread is one message from outside, and everything that came of it.
type Thread struct {
	ID int `json:"id"`
	// Source is a free label for where it came from ("plaud", "cli", "chat").
	Source string `json:"source"`
	// Ref is the sender's own id for the message, if it has one. The same
	// source sending the same ref again gets the same thread back.
	Ref  string `json:"ref,omitempty"`
	Text string `json:"text"`
	// Status is one of the Thread* constants.
	Status string `json:"status"`
	// Tasks are the tasks it was handed to, in order. Finished are those of
	// them that have since been closed; the rest are followed.
	Tasks    []string  `json:"tasks,omitempty"`
	Finished []string  `json:"finished,omitempty"`
	Error    string    `json:"error,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	// Follow is whether the sender asked to hear what becomes of the tasks it
	// went to. Without it the message is handed over and that is all: no
	// reports, no nudges, no pull request news typed into the agent. Following
	// acts on a task while nobody watches, so it is asked for, never assumed.
	Follow bool `json:"follow"` // always written: load() tells "absent" (old build) from false
	// GitIdentity is the identity the sender asked for: a task created for
	// the thread gets it, unless the orchestrator names another.
	GitIdentity string `json:"gitIdentity,omitempty"`
}

// following is whether the thread still has tasks whose news belongs to it:
// its sender asked to follow, it went to a task, and has not finished. A reply waiting to be read, or
// being read, does not stop it following.
func (t *Thread) following() bool {
	return t.Follow && !t.terminal() && len(t.open()) > 0
}

// open are the thread's tasks that have not been closed.
func (t *Thread) open() []string {
	var out []string
	for _, s := range t.Tasks {
		if !slices.Contains(t.Finished, s) {
			out = append(out, s)
		}
	}
	return out
}

func (t *Thread) terminal() bool {
	switch t.Status {
	case ThreadAnswered, ThreadHanded, ThreadDone, ThreadClosed, ThreadFailed:
		return true
	}
	return false
}

// inboxItem is one message waiting to be read: a thread's first message, or a
// reply in it.
type inboxItem struct {
	Thread   int    `json:"thread"`
	Text     string `json:"text"`
	Reply    bool   `json:"reply,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
}

// held is an instruction waiting for its agent to be ready. A session that has
// just been started is still drawing its screen, and keystrokes sent into
// that are lost or, worse, read as an answer to whatever it is showing.
type held struct {
	Text  string    `json:"text"`
	Since time.Time `json:"since"`
	// Ran is whether its agent has been seen running since, and Gone when it
	// was then last seen not running, zero while it runs. The give-up clock
	// counts from Gone once the agent ran, so one that worked for an hour and
	// then exited still gets its full heldTimeout to come back.
	Ran  bool      `json:"ran,omitempty"`
	Gone time.Time `json:"gone,omitempty"`
	// Threads are the threads the instruction came from, so what becomes of
	// it is reported there.
	Threads []int `json:"threads,omitempty"`
}

// ThreadView is a thread with its part of the trail.
type ThreadView struct {
	Thread
	// Position is its place in the queue, 1 for next; 0 when nothing of it is
	// waiting.
	Position int       `json:"position,omitempty"`
	Messages []Message `json:"messages"`
}

// ------------------------------------------------------------------ receiving

// Receive queues a message from outside and returns its thread. A ref the same
// source has sent before returns that thread instead, with existing=true: a
// relay that retries after a timeout must not start the same work twice.
// The thread follows the tasks it goes to.
func (o *Orchestrator) Receive(source, ref, text string) (v ThreadView, existing bool, err error) {
	return o.ReceiveAs(source, ref, text, "", true)
}

// ReceiveAs is Receive with the git identity the work belongs to (an id,
// "none", or "" for the IDE's own choice), for the tasks the thread starts.
// The caller has checked that it exists. follow is whether the thread follows
// the tasks it goes to (Thread.Follow).
func (o *Orchestrator) ReceiveAs(source, ref, text, gitIdentity string, follow bool) (v ThreadView, existing bool, err error) {
	text = strings.TrimSpace(text)
	if err := checkText(text); err != nil {
		return ThreadView{}, false, err
	}
	source, ref = cleanLabel(source, "api"), cleanLabel(ref, "")
	o.mu.Lock()
	if ref != "" {
		for _, t := range o.st.Threads {
			if t.Source == source && t.Ref == ref {
				v = o.viewLocked(t.ID)
				o.mu.Unlock()
				return v, true, nil
			}
		}
	}
	o.st.ThreadSeq++
	now := time.Now()
	t := Thread{ID: o.st.ThreadSeq, Source: source, Ref: ref, Text: text,
		Status: ThreadQueued, Created: now, Updated: now, GitIdentity: gitIdentity, Follow: follow}
	o.st.Threads = append(o.st.Threads, t)
	o.st.Queue = append(o.st.Queue, inboxItem{Thread: t.ID, Text: text})
	o.trimThreads()
	o.save()
	v = o.viewLocked(t.ID)
	o.mu.Unlock()
	o.kick()
	return v, false, nil
}

// Reply queues an answer in a thread: to a question the orchestrator asked
// there, or simply more for the task the thread went to. A finished thread is
// reopened by it.
func (o *Orchestrator) Reply(id int, text string) (ThreadView, error) {
	text = strings.TrimSpace(text)
	if err := checkText(text); err != nil {
		return ThreadView{}, err
	}
	o.mu.Lock()
	t := o.thread(id)
	if t == nil {
		o.mu.Unlock()
		return ThreadView{}, fmt.Errorf("no inbox thread #%d", id)
	}
	if t.Status != ThreadRouting {
		t.Status = ThreadQueued
	}
	t.Error, t.Updated = "", time.Now()
	o.st.Queue = append(o.st.Queue, inboxItem{Thread: id, Text: text, Reply: true})
	o.save()
	v := o.viewLocked(id)
	o.mu.Unlock()
	o.kick()
	return v, nil
}

// Follow has a thread follow the tasks it went to from now on: its sender asks
// for it with a reply. One that was only handed over is active again.
func (o *Orchestrator) Follow(id int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.thread(id)
	if t == nil {
		return fmt.Errorf("no inbox thread #%d", id)
	}
	if !t.Follow {
		t.Follow, t.Updated = true, time.Now()
		if t.Status == ThreadHanded {
			t.Status = ThreadActive
		}
		o.save()
	}
	return nil
}

// CloseThread stops following a thread. What of it is still queued is
// withdrawn; the tasks it went to are left exactly as they are.
func (o *Orchestrator) CloseThread(id int) (ThreadView, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.thread(id)
	if t == nil {
		return ThreadView{}, fmt.Errorf("no inbox thread #%d", id)
	}
	if t.Status != ThreadClosed {
		t.Status, t.Updated = ThreadClosed, time.Now()
		keep := o.st.Queue[:0:0]
		for _, it := range o.st.Queue {
			if it.Thread != id {
				keep = append(keep, it)
			}
		}
		o.st.Queue = keep
		o.addTo(RoleEvent, "", fmt.Sprintf("Stopped following inbox #%d.", id), id)
		// Whoever closed it knows; that is not news to send them.
		if o.st.Noted == nil {
			o.st.Noted = map[int]int{}
		}
		o.st.Noted[id] = o.st.Seq
		o.save()
	}
	return o.viewLocked(id), nil
}

// Threads lists every stored thread, newest first.
func (o *Orchestrator) Threads() []Thread {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]Thread, len(o.st.Threads))
	copy(out, o.st.Threads)
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

// ThreadDetail is one thread with its messages.
func (o *Orchestrator) ThreadDetail(id int) (ThreadView, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.thread(id) == nil {
		return ThreadView{}, fmt.Errorf("no inbox thread #%d", id)
	}
	return o.viewLocked(id), nil
}

func checkText(text string) error {
	if text == "" {
		return fmt.Errorf("the message is empty")
	}
	if len(text) > maxInboxText {
		return fmt.Errorf("the message is %d bytes; the inbox takes up to %d — "+
			"send the instruction or an excerpt, not the whole source", len(text), maxInboxText)
	}
	return nil
}

// cleanLabel keeps a source or ref to one short line: it is shown in lists and
// in the orchestrator's prompt, and a newline there would read as structure.
func cleanLabel(s, dflt string) string {
	s = strings.Join(strings.Fields(s), " ")
	if n := 80; len(s) > n {
		// Not inside a character: the ref is matched after a JSON round trip.
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	if s == "" {
		return dflt
	}
	return s
}

// ------------------------------------------------------------------ reading

// kick asks the run loop to look at the queue. Never blocks: one pending kick
// is as good as several.
func (o *Orchestrator) kick() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// drain starts a turn for the next message in the queue, if a turn can start.
//
// Inbox turns respect the backoff the loop's own turns do: nobody is waiting
// at the keyboard for them, and a brain that cannot run would otherwise burn
// every attempt of every queued message in a few seconds.
func (o *Orchestrator) drain() {
	o.mu.Lock()
	if o.closed() || o.thinking || time.Now().Before(o.mem.retryAt) {
		o.mu.Unlock()
		return
	}
	if len(o.st.Queue) == 0 {
		// The inbox first: its senders have nobody else to answer them.
		if len(o.st.UIQueue) > 0 {
			o.drainUI()
			return
		}
		o.mu.Unlock()
		return
	}
	it := o.st.Queue[0]
	o.st.Queue = o.st.Queue[1:]
	t := o.thread(it.Thread)
	if t == nil || t.Status == ThreadClosed {
		// Trimmed or closed since it was queued; nothing to read it for.
		o.save()
		o.mu.Unlock()
		o.kick()
		return
	}
	o.thinking = true
	gen := o.gen
	o.lastErr = ""
	it.Attempts++
	t.Status, t.Error, t.Updated = ThreadRouting, "", time.Now()
	// The recap is what came before this message, so it is taken before the
	// message joins the trail.
	var questions []string // its tasks whose agent waits on a question passed on
	for _, s := range t.open() {
		if _, ok := o.st.Asked[s]; ok {
			questions = append(questions, s)
		}
	}
	lead := inboxLead(*t, it, o.trailLocked(t.ID, 12), questions)
	if it.Attempts == 1 {
		// On a retry the message is already in the trail.
		o.addTo(RoleUser, "", it.Text, t.ID)
	}
	if it.Reply {
		// An answer, exactly like the user speaking in the chat: whatever the
		// orchestrator was waiting on is answered, and every task gets its
		// patience back.
		o.mem.awaiting = false
		for slug, ts := range o.mem.tasks {
			ts.unanswered = 0
			o.mem.tasks[slug] = ts
		}
	}
	// Saved as being read in the same write that takes it off the queue, so a
	// crash at any point leaves it in one place or the other.
	reading := it
	o.st.Reading = &reading
	o.turns.Add(1)
	o.save()
	o.mu.Unlock()

	input := o.prompt(lead, nil)
	tr := turn{origin: fromInbox, thread: it.Thread, item: &it}
	go func() {
		defer o.turns.Done()
		_ = o.think(context.Background(), gen, input, tr, nil)
	}()
}

// settleInbox records how an inbox turn ended. Called with the lock held.
func (o *Orchestrator) settleInbox(tr turn, needsUser bool) {
	t := o.thread(tr.thread)
	if t == nil || t.Status != ThreadRouting {
		return // closed while it was being read; that stands
	}
	switch {
	case o.queued(t.ID):
		// A reply arrived while this turn ran, and is read next.
		t.Status = ThreadQueued
	case needsUser:
		t.Status = ThreadAsking
	case len(t.open()) > 0 && t.Follow:
		t.Status = ThreadActive
	case len(t.open()) > 0:
		// What is still held for its agent is typed all the same (deliverHeld
		// goes by the instruction, not by who follows), and said here.
		t.Status = ThreadHanded
	default:
		t.Status = ThreadAnswered
	}
	t.Updated = time.Now()
}

// queued reports whether a message of this thread waits in the queue. Called
// with the lock held.
func (o *Orchestrator) queued(id int) bool {
	for _, it := range o.st.Queue {
		if it.Thread == id {
			return true
		}
	}
	return false
}

// settleStranded settles the threads the last process left in routing: it
// stopped after the turn cleared Reading, while the reply's actions ran, and
// nothing else would ever move them on, so their senders would hear no more
// (noteNews skips a routing thread). The reply is gone, so whether it asked
// something is not known; it counts as not having asked, because a thread
// marked as asking would wait for an answer to a question nobody received.
// A thread with a message in the queue is left: reading that settles it.
// Reports whether any was settled. Called with the lock held, after Reading
// has been requeued.
func (o *Orchestrator) settleStranded() bool {
	settled := false
	for _, t := range o.st.Threads {
		if t.Status == ThreadRouting && !o.queued(t.ID) {
			o.settleInbox(turn{thread: t.ID}, false)
			settled = true
		}
	}
	return settled
}

// requeue puts back a message whose turn failed or was cleared. Called with the
// lock held.
func (o *Orchestrator) requeue(it inboxItem, why string) {
	t := o.thread(it.Thread)
	if t == nil || t.Status == ThreadClosed {
		return
	}
	t.Error, t.Updated = why, time.Now()
	if it.Attempts >= maxInboxAttempts {
		t.Status = ThreadFailed
		o.addTo(RoleError, "", fmt.Sprintf("Inbox #%d could not be read after %d attempts; "+
			"reply in the thread to try again.", t.ID, it.Attempts), t.ID)
		return
	}
	t.Status = ThreadQueued
	o.st.Queue = append([]inboxItem{it}, o.st.Queue...)
}

// inboxLead is what an inbox turn opens with, in place of "THE USER SAYS".
// questions are the thread's tasks whose agent waits on a question that was
// passed on to it.
func inboxLead(t Thread, it inboxItem, trail []Message, questions []string) string {
	var b strings.Builder
	if !it.Reply {
		fmt.Fprintf(&b, "A MESSAGE ARRIVED IN THE INBOX — thread #%d, from %s.\n", t.ID, t.Source)
		b.WriteString("It was sent from outside the IDE. The user is not watching the board; " +
			"what you say is the answer they read in this thread.\n\n")
		b.WriteString(it.Text + "\n\n")
		b.WriteString(`Route it:
- It clearly continues one of the TASKS below (it names the task, its ticket or
  its branch): send_to_agent to that task. If no agent is running there,
  resume_agent first and then send_to_agent; the instruction is typed in once
  the agent is ready.
- It describes new work: create_task, with the request rewritten as one clear
  instruction for a coding agent in "instruction".
- It is a question the state or the files answer: answer it.
- You cannot tell which task it belongs to, or what is wanted: ask, with
  needsUser=true. Do not guess a task — an instruction typed into the wrong
  agent costs far more than a question.
Say in a line or two what you did with it.

`)
		if !t.Follow {
			b.WriteString("The sender did not ask you to follow the task: hand the message over and " +
				"leave it there. You will not be shown the task again for this thread, so do not " +
				"say you will watch it or report back.\n\n")
		}
		return b.String()
	}
	fmt.Fprintf(&b, "A REPLY IN INBOX THREAD #%d, from %s.\n", t.ID, t.Source)
	if open := t.open(); len(open) > 0 && t.Follow {
		b.WriteString("The thread is following: " + strings.Join(open, ", ") + "\n")
	} else if len(open) > 0 {
		b.WriteString("The thread went to, and does not follow: " + strings.Join(open, ", ") + "\n")
	}
	b.WriteString("Its first message:\n  " + clip(t.Text, 2000) + "\n")
	if len(trail) > 0 {
		b.WriteString("Since then:\n")
		for _, m := range trail {
			b.WriteString("  [" + m.Role + "] " + clip(m.Text, 600) + "\n")
		}
	}
	b.WriteString("\nTHE REPLY:\n" + it.Text + "\n\n")
	for _, s := range questions {
		b.WriteString(s + "'s agent is waiting on the multiple-choice question passed on in " +
			"this thread. Unless the reply is plainly about something else, it is the answer: " +
			"pass it on with send_to_agent to " + s + ", in the sender's own words — FrIDE closes " +
			"the question and types it in as the answer.\n\n")
	}
	b.WriteString("Act on it as you would on the user speaking in the chat. If it is " +
		"meant for the thread's task, pass it to that task's agent. Say in a line or two " +
		"what you did.\n\n")
	return b.String()
}

// ------------------------------------------------------------------ bookkeeping

// thread finds a thread by id. Called with the lock held; the pointer is only
// good until the lock is released.
func (o *Orchestrator) thread(id int) *Thread {
	for i := range o.st.Threads {
		if o.st.Threads[i].ID == id {
			return &o.st.Threads[i]
		}
	}
	return nil
}

func (o *Orchestrator) viewLocked(id int) ThreadView {
	v := ThreadView{Messages: []Message{}}
	if t := o.thread(id); t != nil {
		v.Thread = *t
		v.Tasks = append([]string(nil), t.Tasks...)
		v.Finished = append([]string(nil), t.Finished...)
	}
	for i, it := range o.st.Queue {
		if it.Thread == id {
			v.Position = i + 1
			break
		}
	}
	for _, m := range o.st.Messages {
		if slices.Contains(m.Threads, id) {
			v.Messages = append(v.Messages, m)
		}
	}
	return v
}

// trailLocked is the last n messages of a thread after its first, which a
// reply's turn is reminded of: the conversation may have been cleared since.
func (o *Orchestrator) trailLocked(id, n int) []Message {
	var out []Message
	first := true
	for _, m := range o.st.Messages {
		if !slices.Contains(m.Threads, id) {
			continue
		}
		if first && m.Role == RoleUser {
			first = false
			continue
		}
		first = false
		out = append(out, m)
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// link records that a thread's message went to a task.
func (o *Orchestrator) link(id int, slug string) {
	t := o.thread(id)
	if t == nil || slug == "" {
		return
	}
	if !slices.Contains(t.Tasks, slug) {
		t.Tasks = append(t.Tasks, slug)
	}
	// Handed to a task again after it was closed: it is followed again.
	out := t.Finished[:0:0]
	for _, s := range t.Finished {
		if s != slug {
			out = append(out, s)
		}
	}
	t.Finished = out
	t.Updated = time.Now()
}

// threadsFor are the threads following a task: the ones its news belongs to.
func (o *Orchestrator) threadsFor(slug string) []int {
	if slug == "" {
		return nil
	}
	var out []int
	for i := range o.st.Threads {
		t := &o.st.Threads[i]
		if t.following() && slices.Contains(t.open(), slug) {
			out = append(out, t.ID)
		}
	}
	return out
}

// mentioned are the threads whose tasks a report names. A scheduled look covers
// every followed task at once and says one thing about all of them; which
// thread that belongs to is only knowable from what it is about.
//
// several is true when it named more than one thread's tasks and so returned
// none: nobody was asked, and the caller must not wait for an answer (#66).
func (o *Orchestrator) mentioned(text string) (ids []int, several bool) {
	if text == "" {
		return nil, false
	}
	var out []int
	for i := range o.st.Threads {
		t := &o.st.Threads[i]
		if !t.following() {
			continue
		}
		for _, s := range t.open() {
			if names(text, s) {
				out = append(out, t.ID)
				break
			}
		}
	}
	// A say about several threads' tasks is not any one sender's news; each
	// would read the others' (#52). Per-task reports are for that.
	if len(out) > 1 {
		return nil, true
	}
	return out, false
}

// names reports whether text has slug as a whole word: "login" is not in
// "login-page is ready", or the task named "login" would be asked about
// "login-page" too (#66).
func names(text, slug string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], slug)
		if j < 0 {
			return false
		}
		a, b := i+j, i+j+len(slug)
		if (a == 0 || !slugByte(text[a-1])) && (b == len(text) || !slugByte(text[b])) {
			return true
		}
		i = a + 1
	}
}

func slugByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' // not '.': it ends a sentence
}

// asking marks threads as waiting on their sender. Only one that was simply
// following, or already waiting — its Updated then dates the newest question:
// a thread with a reply queued is about to be answered anyway.
func (o *Orchestrator) asking(ids []int) {
	for _, id := range ids {
		if t := o.thread(id); t != nil && (t.Status == ThreadActive || t.Status == ThreadAsking) {
			t.Status, t.Updated = ThreadAsking, time.Now()
		}
	}
}

// followed are the tasks inbox threads are following.
func (o *Orchestrator) followed() []string {
	var out []string
	for i := range o.st.Threads {
		t := &o.st.Threads[i]
		if !t.following() {
			continue
		}
		for _, s := range t.open() {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out
}

// finish records that a task has been closed, and finishes every thread that
// has nothing open left. Called with the lock held.
func (o *Orchestrator) finish(slug string, why error) {
	for i := range o.st.Threads {
		t := &o.st.Threads[i]
		if !t.following() || !slices.Contains(t.open(), slug) {
			continue
		}
		t.Finished = append(t.Finished, slug)
		t.Updated = time.Now()
		if len(t.open()) == 0 {
			t.Status = ThreadDone
			o.addTo(RoleEvent, slug, fmt.Sprintf("Inbox #%d is done: %s — %s.",
				t.ID, strings.Join(t.Tasks, ", "), why.Error()), t.ID)
		}
	}
}

// heldThen joins an instruction to the one already held for the same task.
const heldThen = " Then: "

// hold keeps an instruction until the task's agent can take it.
func (o *Orchestrator) hold(slug, text string, threads []int) {
	if o.st.Held == nil {
		o.st.Held = map[string]held{}
	}
	h, ok := o.st.Held[slug]
	if ok {
		// Two in one reply — the task's instruction and a send after it. One
		// line is what an agent's prompt takes, so they go together.
		h.Text += heldThen + text
	} else {
		h = held{Text: text, Since: time.Now()}
	}
	for _, id := range threads {
		if !slices.Contains(h.Threads, id) {
			h.Threads = append(h.Threads, id)
		}
	}
	o.st.Held[slug] = h
}

// deliverHeld types each held instruction into its agent once that agent is at
// its prompt, and gives up on one whose agent never gets there.
//
// It runs before the brain is consulted and needs no turn: whether an agent is
// ready is a fact the observation already holds, and the instruction was
// decided when it was held.
//
// It returns the tasks it typed into, so that recoverFailed does not add a
// "continue" on top of an instruction in the same tick.
func (o *Orchestrator) deliverHeld(obs []Observation) map[string]bool {
	now := time.Now()
	typed := map[string]bool{}
	for _, ob := range obs {
		slug := ob.Task.Slug
		ready := ob.Running && ob.Waiting && ob.Blocked == ""
		o.mu.Lock()
		h, ok := o.st.Held[slug]
		if ok && !ready {
			// Under the same lock as the read: waitHeld writes h back, and a
			// copy read before the lock was let go may have missed an
			// instruction joined to it since.
			o.waitHeld(slug, h, ob, now)
		}
		o.mu.Unlock()
		if !ok || !ready {
			continue
		}
		err := o.host.Send(slug, h.Text)
		o.mu.Lock()
		o.typedHeld(slug, h, now)
		if err == nil || errors.Is(err, ErrNotSeen) {
			o.mem.tasks[slug] = o.mem.tasks[slug].sentOne(now)
			typed[slug] = true
		}
		if err != nil {
			o.addTo(RoleError, slug, "→ "+slug+": "+h.Text+" — "+err.Error(), h.Threads...)
		} else {
			o.addTo(RoleEvent, slug, "→ "+slug+": "+h.Text+" — its agent is ready now", h.Threads...)
		}
		o.save()
		o.mu.Unlock()
	}
	return typed
}

// typedHeld lets go of the held instruction h once it has been typed, and of
// nothing else. Send runs without the lock and can take a while, and a turn
// running meanwhile may have joined another instruction to it (hold): that
// one was not typed, so it stays held, on its own, for the agent's next
// prompt. Deleting the entry outright dropped it without a word, after the
// chat had said it would be delivered (#157). Called with the lock held.
func (o *Orchestrator) typedHeld(slug string, h held, now time.Time) {
	cur, ok := o.st.Held[slug]
	switch {
	case !ok:
	case cur.Text == h.Text:
		delete(o.st.Held, slug)
	default:
		// Joined to h: the rest is what came after it. Anything else was held
		// after h had already gone, and is kept whole.
		if rest, joined := strings.CutPrefix(cur.Text, h.Text+heldThen); joined {
			cur.Text = rest
		}
		// Its own clock: it is new to wait, and the agent was just at its
		// prompt.
		cur.Since, cur.Ran, cur.Gone = now, false, time.Time{}
		o.st.Held[slug] = cur
	}
}

// waitHeld is one look at an instruction whose agent is not ready yet. Only an
// agent that is not running at all is given up on, and only once it has been
// gone for heldTimeout: one that is working, or stopped on a dialog, comes back
// to its prompt, and the instruction is typed then. Called with the lock held.
func (o *Orchestrator) waitHeld(slug string, h held, ob Observation, now time.Time) {
	if ob.Running {
		if !h.Ran || !h.Gone.IsZero() {
			h.Ran, h.Gone = true, time.Time{}
			o.st.Held[slug] = h
			o.save()
		}
		return
	}
	from := h.Since
	if h.Ran {
		if h.Gone.IsZero() {
			h.Gone = now
			o.st.Held[slug] = h
			o.save()
		}
		from = h.Gone
	}
	if now.Sub(from) <= heldTimeout {
		return
	}
	delete(o.st.Held, slug)
	o.addTo(RoleError, slug, fmt.Sprintf("%s has had no agent running for %s, so this instruction "+
		"was not sent: %s", slug, heldTimeout, h.Text), h.Threads...)
	o.save()
}

// trimThreads keeps the stored threads bounded, dropping the oldest finished
// ones. A thread that is waiting, being read or followed is never dropped.
// Called with the lock held.
func (o *Orchestrator) trimThreads() {
	extra := len(o.st.Threads) - keepThreads
	if extra <= 0 {
		return
	}
	out := o.st.Threads[:0:0]
	for _, t := range o.st.Threads {
		if extra > 0 && t.terminal() {
			extra--
			continue
		}
		out = append(out, t)
	}
	o.st.Threads = out
}

// ------------------------------------------------------------------ telling the sender

// noteNews hands the host a note for every inbox thread that has news since its
// last one. Called once a turn or a look is over, so a turn's answer and what it
// did travel together rather than as a trickle of fragments.
//
// A thread still being read is skipped: half of its turn is not news yet. If the
// queue to the host is full the thread is left as it is and tried again at the
// next call, rather than its news lost.
func (o *Orchestrator) noteNews() {
	o.mu.Lock()
	defer o.mu.Unlock()
	changed := false
	for i := range o.st.Threads {
		t := &o.st.Threads[i]
		if t.Status == ThreadRouting {
			continue
		}
		last := o.st.Noted[t.ID]
		top := last
		var news []Message
		for _, m := range o.st.Messages {
			if m.ID <= last || !slices.Contains(m.Threads, t.ID) {
				continue
			}
			top = max(top, m.ID)
			if m.Role != RoleUser {
				news = append(news, m)
			}
		}
		if top == last {
			continue
		}
		if len(news) > 0 {
			th := *t
			th.Tasks = append([]string(nil), t.Tasks...)
			th.Finished = append([]string(nil), t.Finished...)
			// The ask moves the thread to needs_reply after its messages, so
			// a note holds the question only if that came after its oldest.
			asks := t.Status == ThreadAsking && !t.Updated.Before(news[0].Time)
			select {
			case o.notes <- Note{Thread: th, Messages: news, Text: renderNote(th, news), Asks: asks}:
			default:
				continue
			}
		}
		if o.st.Noted == nil {
			o.st.Noted = map[int]int{}
		}
		o.st.Noted[t.ID] = top
		changed = true
	}
	if changed {
		o.save()
	}
}

// deliverNotes hands notes to the host one at a time, in order, until Close.
// A failure is logged and not retried: the note is news, and a sender told the
// same thing twice by a flaky relay is worse off than one told it once late.
func (o *Orchestrator) deliverNotes() {
	for {
		select {
		case <-o.stop:
			return
		case n := <-o.notes:
			if err := o.host.Notify(n); err != nil {
				log.Printf("inbox #%d: telling the sender failed: %v", n.Thread.ID, err)
			}
		}
	}
}

// renderNote is a note as a person reads it: which thread and where it stands,
// then what was said and done.
func renderNote(t Thread, msgs []Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "FrIDE inbox #%d · %s", t.ID, statusLabel(t.Status))
	if open := t.open(); len(open) > 0 {
		b.WriteString(" · " + strings.Join(open, ", "))
	}
	for _, m := range msgs {
		switch m.Role {
		case RoleOrchestrator:
			b.WriteString("\n" + m.Text)
			// The details stay out: the note is what a phone shows; they are
			// in the thread and in the note's JSON.
			if len(m.Options) > 0 {
				b.WriteString("\n→ " + strings.Join(m.Options, " · "))
			}
		case RoleError:
			b.WriteString("\n⚠ " + m.Text)
		default:
			b.WriteString("\n• " + m.Text)
		}
	}
	return b.String()
}

func statusLabel(s string) string {
	switch s {
	case ThreadRouting:
		return "reading"
	case ThreadActive:
		return "following"
	case ThreadAsking:
		return "needs your reply"
	case ThreadHanded:
		return "handed over, not followed"
	}
	return s
}
