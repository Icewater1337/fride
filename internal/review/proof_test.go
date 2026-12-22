package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fride/internal/agent"
	"github.com/Icewater1337/fride/internal/journal"
	"github.com/Icewater1337/fride/internal/settings"
)

// changed is repo(t) with one committed change on its branch.
func changed(t *testing.T) string {
	t.Helper()
	dir := repo(t)
	write(t, dir, "server.go", "package api\n\nfunc Serve() {\n\tlisten()\n\tready()\n}\n")
	gitT(t, dir, "commit", "-qam", "serve: say when ready")
	return dir
}

func target(dir, build, test string) Target {
	return Target{RepoSpec: RepoSpec{Name: "api", Dir: dir, Base: "main"}, Build: build, Test: test}
}

func TestProofRecordsPassAndFailWithOutput(t *testing.T) {
	dir := changed(t)
	ctx := context.Background()

	p := TakeProof(ctx, []Target{target(dir, "echo built it", "echo all tests ok")}, nil)
	if !p.OK || len(p.Repos) != 1 {
		t.Fatalf("a passing build and test should prove the change: %+v", p)
	}
	r := p.Repos[0]
	if len(r.Checks) != 2 || r.Checks[0].Kind != "build" || r.Checks[1].Kind != "test" {
		t.Fatalf("want build then test, got %+v", r.Checks)
	}
	if !strings.Contains(r.Checks[0].Output, "built it") || !strings.Contains(r.Checks[1].Output, "all tests ok") {
		t.Errorf("the output was not kept: %+v", r.Checks)
	}
	if r.Head != gitT(t, dir, "rev-parse", "HEAD") || r.Tree != gitT(t, dir, "rev-parse", "HEAD^{tree}") || r.Dirty {
		t.Errorf("the version proven is not the commit checked out: %+v", r)
	}

	p = TakeProof(ctx, []Target{target(dir, "", "echo 2 failed >&2; exit 3")}, nil)
	if p.OK || p.Repos[0].Checks[0].ExitCode != 3 || !strings.Contains(p.Repos[0].Checks[0].Output, "2 failed") {
		t.Errorf("a failing test should fail the proof, with its exit code and output: %+v", p)
	}

	p = TakeProof(ctx, []Target{target(dir, "exit 1", "echo never")}, nil)
	if p.OK || len(p.Repos[0].Checks) != 1 {
		t.Errorf("a failed build should stop that repository's checks: %+v", p.Repos[0].Checks)
	}

	p = TakeProof(ctx, []Target{target(dir, "", "")}, nil)
	if p.OK || !strings.Contains(p.Repos[0].Err, "repos.api.build") {
		t.Errorf("a changed repository with no command proves nothing, and should say what to set: %+v", p)
	}

	p = TakeProof(ctx, []Target{target(dir, "", "echo x > written.txt")}, nil)
	if p.OK || !strings.Contains(p.Repos[0].Err, "changed the working tree") {
		t.Errorf("a command that changes the tree it proves should fail the proof: %+v", p)
	}
	os.Remove(filepath.Join(dir, "written.txt"))

	// A repository the change does not touch runs nothing, and does not fail.
	other := repo(t)
	p = TakeProof(ctx, []Target{target(dir, "", "true"),
		{RepoSpec: RepoSpec{Name: "web", Dir: other, Base: "main"}}}, nil)
	if !p.OK || !p.Repos[1].Unchanged || len(p.Repos[1].Checks) != 0 {
		t.Errorf("an unchanged repository should be skipped: %+v", p)
	}
	p = TakeProof(ctx, []Target{{RepoSpec: RepoSpec{Name: "web", Dir: other, Base: "main"}, Test: "true"}}, nil)
	if p.OK || !strings.Contains(p.Err, "nothing to prove") {
		t.Errorf("a task without a change has nothing to prove: %+v", p)
	}
}

func TestProofGoesStaleWhenTheChangeMoves(t *testing.T) {
	dir := repo(t)
	cfg := testCfg(t)
	write(t, dir, "server.go", "package api\n\nfunc Serve() {}\n")
	write(t, dir, "new.go", "package api\n")
	tg := target(dir, "", "true")
	p := TakeProof(context.Background(), []Target{tg}, nil)
	if !p.OK || !p.Repos[0].Dirty {
		t.Fatalf("an uncommitted change can be proven, and says it was uncommitted: %+v", p)
	}
	if err := SaveProof(cfg, "t1", p); err != nil {
		t.Fatal(err)
	}
	build := func() Changes {
		return Build([]RepoSpec{tg.RepoSpec}, LoadKept(cfg, "t1"), agent.Trace{}, nil)
	}
	if c := build(); c.Proof == nil || c.Proof.Stale || !c.Proof.OK {
		t.Fatalf("a fresh proof should be served as it is: %+v", c.Proof)
	}

	// Committing what was proven, new file included, is the same version.
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "work")
	if c := build(); c.Proof.Stale || !LoadProof(cfg, "t1").Holds([]Target{tg}) {
		t.Error("committing exactly what was proven made the proof stale")
	}

	// Any edit afterwards is another version.
	write(t, dir, "server.go", "package api\n\nfunc Serve() { panic(1) }\n")
	c := build()
	if !c.Proof.Stale || !c.Proof.Repos[0].Stale {
		t.Error("an edit after the proof should make it stale")
	}
	if LoadProof(cfg, "t1").Holds([]Target{tg}) {
		t.Error("a stale proof still holds")
	}
}

// A same-size edit in the second after a commit has the stat data git keeps
// for the committed version. Git checks such a "racy" file by content only
// when it is no older than the index, so WorkTree's copy of the index has to
// keep the index's date, or the edit goes unseen and a stale proof holds.
func TestWorkTreeSeesASameSizeEditAtOnce(t *testing.T) {
	dir := repo(t)
	path := filepath.Join(dir, "v.txt")
	write(t, dir, "v.txt", "v1\n")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "v.txt")
	gitT(t, dir, "commit", "-qm", "v1")
	// The edit keeps the size and, to the nanosecond, the date git recorded.
	write(t, dir, "v.txt", "v2\n")
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	// Into the next second, so a copy of the index dated now is newer than
	// the file and git stops checking it by content.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 50*time.Millisecond)))
	tree, err := WorkTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if tree == gitT(t, dir, "rev-parse", "HEAD^{tree}") {
		t.Fatal("an edit right after the commit was not seen")
	}
	if gitT(t, dir, "status", "--porcelain") != "M v.txt" {
		t.Fatal("the real index was touched")
	}
}

func TestAProofSpeaksForTheChangeInTheFocusList(t *testing.T) {
	ev := []Focus{{Severity: "medium", Kind: "evidence", Title: "The agent ran no tests"}, {Kind: "sensitive"}}
	ok := &Proof{Taken: time.Now(), OK: true}
	if got := proofFocus(append([]Focus{}, ev...), ok); len(got) != 1 || got[0].Kind != "sensitive" {
		t.Errorf("a proof that holds should replace the transcript's evidence gaps: %+v", got)
	}
	failed := &Proof{Taken: time.Now(), Repos: []ProofRepo{{Repo: "api", Checks: []Check{{Kind: "test", ExitCode: 1}}}}}
	got := proofFocus(append([]Focus{}, ev...), failed)
	if len(got) != 3 || got[2].Title != "The proof failed" || got[2].Severity != "high" {
		t.Errorf("a failed proof should be a high focus item: %+v", got)
	}
	stale := &Proof{Taken: time.Now(), OK: true, Stale: true}
	if got := proofFocus(append([]Focus{}, ev...), stale); len(got) != 2 {
		t.Errorf("a stale proof speaks for nothing: %+v", got)
	}
}

func TestProofMarkdownAndItsBlock(t *testing.T) {
	p := Proof{Taken: time.Date(2026, 11, 18, 14, 2, 0, 0, time.UTC), OK: true, Repos: []ProofRepo{
		{Repo: "api", Head: "0123456789abcdef", Checks: []Check{
			{Kind: "test", Command: "go test ./...", OK: true, Seconds: 4.2, Output: "ok  \tapi\t0.3s\n```nested```\n"},
		}},
		{Repo: "web", Unchanged: true},
	}}
	md := p.Markdown()
	for _, want := range []string{proofStart, proofEnd, "Build and tests passed", "| api | `0123456789` | test | `go test ./...` | passed in 4.2s |", "````\nok"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "| web |") {
		t.Errorf("an unchanged repository has no row:\n%s", md)
	}
	body := WithProof("What this does.", md)
	if !strings.HasPrefix(body, "What this does.\n\n"+proofStart) {
		t.Errorf("the proof should follow the description:\n%s", body)
	}
	p.OK = false
	again := WithProof(body+"\nA note added later.\n", p.Markdown())
	if strings.Count(again, proofStart) != 1 || !strings.Contains(again, "The proof failed") ||
		!strings.Contains(again, "A note added later.") || !strings.HasPrefix(again, "What this does.") {
		t.Errorf("a second proof should replace the first block and keep the rest:\n%s", again)
	}
}

func TestBriefTellsAPullRequestWithProofFromOneWithout(t *testing.T) {
	now := time.Now()
	if got := (Proof{}).Brief(nil, false); got != "" {
		t.Errorf("nothing changed and nothing recorded should say nothing, got %q", got)
	}
	if got := (Proof{}).Brief(nil, true); !strings.Contains(got, "PROOF: none") {
		t.Errorf("a change without proof should say so: %q", got)
	}
	cmds := []agent.Command{
		{Time: now.Add(-time.Hour), Command: "gh pr create --fill"},
		{Time: now, Command: "cd api && gh pr ready --undo 7"},
		{Time: now, Command: "git push && gh pr create --title x"},
		{Time: now, Command: "glab mr update 3 --ready"},
		{Time: now, Command: "glab mr create --fill"},
		{Time: now, Command: "echo gh pr"},
	}
	hand := ByHand(cmds, now.Add(-time.Minute))
	if len(hand) != 2 || !strings.Contains(hand[0].Command, "gh pr create --title x") {
		t.Fatalf("ByHand = %+v, want the two creates after since, and no ready", hand)
	}
	if got := (Proof{}).Brief(hand, true); !strings.Contains(got, "BY HAND") || !strings.Contains(got, "glab mr create --fill") {
		t.Errorf("a pull request opened by hand should be named: %q", got)
	}

	failed := Proof{Taken: now, Repos: []ProofRepo{{Repo: "api", Checks: []Check{{Kind: "test", ExitCode: 2}}}}}
	if got := failed.Brief(nil, true); !strings.Contains(got, "FAILED") || !strings.Contains(got, "api test") {
		t.Errorf("a failed proof should say what failed: %q", got)
	}
	ok := Proof{Taken: now, OK: true, PR: &PRRecord{At: now, Links: []PRLink{{Repo: "api", URL: "https://forge.example/pull/7"}}}}
	if got := ok.Brief(nil, true); !strings.Contains(got, "passed") || !strings.Contains(got, "https://forge.example/pull/7") {
		t.Errorf("a proven pull request should say so, with its link: %q", got)
	}
	ok.Stale = true
	if got := ok.Brief(nil, true); !strings.Contains(got, "moved since") {
		t.Errorf("a stale proof should say so: %q", got)
	}
}

// fakeForge is a gh that keeps one pull request in files beside itself and
// logs every call: what a real forge would hold, without a network.
const fakeForge = `#!/bin/sh
d="$(dirname "$0")"
echo "$*" >> "$d/log"
prev=""
for a in "$@"; do
  if [ "$prev" = "--body-file" ]; then cp "$a" "$d/body.md"; fi
  prev="$a"
done
case "$1 $2" in
"pr view")
  if [ -f "$d/url" ]; then
    printf '{"url":"%s","body":"the description","isDraft":%s,"state":"OPEN"}' "$(cat "$d/url")" "$(cat "$d/draft")"
  else
    echo 'no pull requests found for branch "work"' >&2; exit 1
  fi;;
"pr create")
  echo https://forge.example/o/api/pull/7 > "$d/url"
  case "$*" in *--draft*) echo true > "$d/draft";; *) echo false > "$d/draft";; esac
  echo "Creating pull request for work into main"
  echo https://forge.example/o/api/pull/7;;
"pr ready")
  case "$*" in *--undo*) echo true > "$d/draft";; *) echo false > "$d/draft";; esac;;
"pr edit") ;;
*) echo "unexpected: $*" >&2; exit 2;;
esac
`

// forgeT is a changed repository with a remote to push to, and a fake gh.
func forgeT(t *testing.T) (dir, remote string, f Forge, fdir string) {
	t.Helper()
	dir = changed(t)
	remote = filepath.Join(t.TempDir(), "remote.git")
	gitT(t, t.TempDir(), "init", "-q", "--bare", remote)
	gitT(t, dir, "remote", "add", "origin", remote)
	fdir = t.TempDir()
	bin := filepath.Join(fdir, "gh")
	if err := os.WriteFile(bin, []byte(fakeForge), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, remote, Forge{Kind: "gh", Bin: bin}, fdir
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path)
	return string(b)
}

func TestPRNeedsAPassingProof(t *testing.T) {
	dir, remote, f, fdir := forgeT(t)
	cfg := testCfg(t)
	opt := PROptions{Forge: func(string) Forge { return f }}

	res, err := OpenPR(context.Background(), cfg, "t1", []Target{target(dir, "", "echo 1 failed; exit 1")}, opt)
	if !errors.Is(err, ErrProofFailed) || res.Proof.OK {
		t.Fatalf("a failing test should refuse the pull request: %v", err)
	}
	if LoadProof(cfg, "t1").OK || LoadProof(cfg, "t1").Repos[0].Checks[0].ExitCode != 1 {
		t.Error("the failed proof was not recorded")
	}
	if log := readFile(t, filepath.Join(fdir, "log")); log != "" {
		t.Errorf("the forge was called without a proof:\n%s", log)
	}
	if refs := gitT(t, remote, "for-each-ref"); refs != "" {
		t.Errorf("something was pushed without a proof: %s", refs)
	}
}

// Uncommitted work is the agent's call: the pull request opens, and the
// output says what it leaves out.
func TestPRWarnsAboutWhatIsNotCommitted(t *testing.T) {
	dir, _, f, _ := forgeT(t)
	cfg := testCfg(t)
	write(t, dir, "scratch.txt", "notes\n")
	var log strings.Builder
	res, err := OpenPR(context.Background(), cfg, "t1", []Target{target(dir, "", "true")},
		PROptions{Forge: func(string) Forge { return f }, Log: &log})
	if err != nil || res.Proof.PR == nil {
		t.Fatalf("uncommitted work should not refuse the pull request: %v", err)
	}
	if !strings.Contains(log.String(), "api: 1 uncommitted file(s) are not part of the pull request") {
		t.Errorf("the uncommitted file was not named:\n%s", log.String())
	}
}

func TestPROpensAndUpdatesItsPullRequest(t *testing.T) {
	dir, remote, f, fdir := forgeT(t)
	cfg := testCfg(t)
	tg := []Target{target(dir, "echo built", "echo tests ok")}
	opt := PROptions{Title: "Say when ready", Body: "What this does.", Forge: func(string) Forge { return f }}

	res, err := OpenPR(context.Background(), cfg, "t1", tg, opt)
	if err != nil || res.Reused {
		t.Fatalf("a passing proof should open the pull request: %v reused=%v", err, res.Reused)
	}
	log := readFile(t, filepath.Join(fdir, "log"))
	if !strings.Contains(log, "pr create --head work --title Say when ready --body-file") ||
		!strings.Contains(log, "--base main") || strings.Contains(log, "--draft") {
		t.Errorf("the pull request should be created ready, against the base:\n%s", log)
	}
	body := readFile(t, filepath.Join(fdir, "body.md"))
	if !strings.HasPrefix(body, "What this does.") || !strings.Contains(body, proofStart) || !strings.Contains(body, "tests ok") {
		t.Errorf("the description should carry the proof and its output:\n%s", body)
	}
	if head := gitT(t, remote, "rev-parse", "work"); head != gitT(t, dir, "rev-parse", "HEAD") {
		t.Error("the branch was not pushed")
	}
	if p := LoadProof(cfg, "t1"); p.PR == nil || len(p.PR.Links) != 1 || p.PR.Links[0].URL != "https://forge.example/o/api/pull/7" {
		t.Errorf("the record should name the pull request: %+v", p.PR)
	}

	// A person made it a draft meanwhile. Changed and run again: the same
	// pull request, a new proof, and the draft left a draft.
	if err := os.WriteFile(filepath.Join(fdir, "draft"), []byte("true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "server.go", "package api\n\nfunc Serve() {\n\tlisten()\n\tawaitListen()\n\tready()\n}\n")
	gitT(t, dir, "commit", "-qam", "serve: wait for listen")
	os.Remove(filepath.Join(fdir, "log"))
	res, err = OpenPR(context.Background(), cfg, "t1", tg, opt)
	if err != nil || res.Reused {
		t.Fatalf("a moved change should be proven again: %v reused=%v", err, res.Reused)
	}
	log = readFile(t, filepath.Join(fdir, "log"))
	if strings.Contains(log, "pr create") || !strings.Contains(log, "pr edit https://forge.example/o/api/pull/7") ||
		strings.Contains(log, "pr ready") {
		t.Errorf("the open pull request should be updated, its draft state untouched:\n%s", log)
	}

	// Nothing moved: the proof holds and is not run again.
	res, err = OpenPR(context.Background(), cfg, "t1", tg, opt)
	if err != nil || !res.Reused {
		t.Errorf("an unmoved change should reuse its proof: %v reused=%v", err, res.Reused)
	}

	entries, _ := journal.Read(cfg, "t1")
	if len(entries) != 3 || !strings.Contains(entries[0].Text, "Opened https://forge.example/o/api/pull/7 with its proof") {
		t.Errorf("the decision log should record each pull request with its proof: %+v", entries)
	}
}

// fakeGlab holds an open merge request (!8) and a merged one (!3) for the
// same branch, as when a branch name is used again. Like glab, `mr view` then
// asks for an id, and `mr list` lists only the open one; the merged one is in
// the list too, should a glab ever list all states.
const fakeGlab = `#!/bin/sh
d="$(dirname "$0")"
echo "$*" >> "$d/log"
case "$1 $2" in
"mr view")
  echo 'You must select a merge request: merge request ID number required. Possible matches: !8 (work) !3 (work)' >&2; exit 1;;
"mr list")
  printf '[{"iid":3,"state":"merged","source_branch":"work","web_url":"https://forge.example/o/api/-/merge_requests/3","description":"old"},'
  printf '{"iid":8,"state":"opened","source_branch":"work","web_url":"https://forge.example/o/api/-/merge_requests/8","description":"the description"}]';;
"mr update") ;;
*) echo "unexpected: $*" >&2; exit 2;;
esac
`

func TestPRUpdatesTheOpenMergeRequestWhenAMergedOneSharesItsBranch(t *testing.T) {
	dir, _, _, fdir := forgeT(t)
	bin := filepath.Join(fdir, "glab")
	if err := os.WriteFile(bin, []byte(fakeGlab), 0o755); err != nil {
		t.Fatal(err)
	}
	f := Forge{Kind: "glab", Bin: bin}
	res, err := OpenPR(context.Background(), testCfg(t), "t1", []Target{target(dir, "", "true")},
		PROptions{Body: "What this does.", Forge: func(string) Forge { return f }})
	if err != nil {
		t.Fatalf("the open merge request should be found and updated: %v", err)
	}
	if res.Proof.PR == nil || res.Proof.PR.Links[0].URL != "https://forge.example/o/api/-/merge_requests/8" {
		t.Errorf("the record should name the open merge request: %+v", res.Proof.PR)
	}
	log := readFile(t, filepath.Join(fdir, "log"))
	if !strings.Contains(log, "mr update 8 --description What this does.") || strings.Contains(log, "mr create") {
		t.Errorf("!8 should be updated by its id, and nothing created:\n%s", log)
	}
}

func TestPRTitlesANewPullRequestByTheLastCommit(t *testing.T) {
	dir, _, f, fdir := forgeT(t)
	cfg := testCfg(t)
	if _, err := OpenPR(context.Background(), cfg, "t1", []Target{target(dir, "", "true")},
		PROptions{Forge: func(string) Forge { return f }}); err != nil {
		t.Fatal(err)
	}
	if log := readFile(t, filepath.Join(fdir, "log")); !strings.Contains(log, "--title serve: say when ready") {
		t.Errorf("want the pull request titled by the last commit:\n%s", log)
	}
}

// Open for review is not approved: a tier that needs people says so, and
// fride pr records no approval of its own.
func TestAnOpenPullRequestIsNoApproval(t *testing.T) {
	dir, _, f, _ := forgeT(t)
	cfg := testCfg(t)
	gate := Gate{Tier: settings.TierRisky, Need: 2, Repos: []RepoTier{{Repo: "api", Tier: settings.TierRisky, Need: 2}}}
	res, err := OpenPR(context.Background(), cfg, "t1", []Target{target(dir, "", "true")},
		PROptions{Forge: func(string) Forge { return f }, Gate: func() Gate { return gate }})
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Proof.PR; !strings.Contains(r.Needs, "needs 2 human approvals") {
		t.Errorf("want the approvals still needed: %+v", r)
	}
	if b := res.Proof.Brief(nil, true); !strings.Contains(b, "Open for review is not approved") {
		t.Errorf("the orchestrator should hear that people still have to approve: %q", b)
	}
	if k := LoadKept(cfg, "t1"); len(k.Approvals) != 0 {
		t.Errorf("fride pr recorded an approval: %+v", k.Approvals)
	}
}

func TestBaseBranchDropsTheRemote(t *testing.T) {
	dir, _, _, _ := forgeT(t)
	for base, want := range map[string]string{"origin/main": "main", "origin/release/2": "release/2",
		"main": "main", "HEAD": "", "0123abcd": ""} {
		if got := baseBranch(dir, base); got != want {
			t.Errorf("baseBranch(%q) = %q, want %q", base, got, want)
		}
	}
}

// In a repository with checks (a monorepo), the proof runs only the checks
// whose paths the change touches, labelled with their part. A changed file
// that no check covers falls to the repository's own commands, and without
// them fails the proof rather than passing untested.
func TestProofRunsTheChecksOfTheChangedParts(t *testing.T) {
	dir := repo(t)
	if err := os.MkdirAll(filepath.Join(dir, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "web/app.js", "ok()\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "web: start")
	ctx := context.Background()
	checks := []settings.RepoCheck{
		{Name: "backend", Paths: []string{"server.go", "internal/"}, Test: "echo backend tested"},
		{Name: "web", Paths: []string{"web/"}, Build: "echo web built", Test: "echo web tested"},
		{Name: "docs", Paths: []string{"*.md"}},
	}
	tg := Target{RepoSpec: RepoSpec{Name: "api", Dir: dir, Base: "main"}, Checks: checks}

	p := TakeProof(ctx, []Target{tg}, nil)
	var ran []string
	for _, c := range p.Repos[0].Checks {
		ran = append(ran, c.label())
	}
	if !p.OK || strings.Join(ran, ",") != "web build,web test" {
		t.Fatalf("a change to web/ should run only web's checks, ran %v: %+v", ran, p.Repos[0])
	}
	if md := p.Markdown(); !strings.Contains(md, "web test") {
		t.Errorf("the proof does not say which part was tested:\n%s", md)
	}

	write(t, dir, "notes.md", "why\n")
	write(t, dir, "Makefile", "all:\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "notes and a Makefile")
	p = TakeProof(ctx, []Target{tg}, nil)
	if p.OK || !strings.Contains(p.Repos[0].Err, "no check covers Makefile") {
		t.Fatalf("a file no check covers passed the proof: %+v", p.Repos[0])
	}

	tg.Test = "echo the rest tested"
	p = TakeProof(ctx, []Target{tg}, nil)
	ran = nil
	for _, c := range p.Repos[0].Checks {
		ran = append(ran, c.label())
	}
	if !p.OK || strings.Join(ran, ",") != "web build,web test,test" {
		t.Fatalf("the repository's own test should cover what no check does, ran %v: %+v", ran, p.Repos[0])
	}
}

// A check that runs the repository's own commands is not run a second time as
// the fallback for files no check covers.
func TestChecksForRunsACommandOnce(t *testing.T) {
	tg := Target{Build: "make", Test: "make test", Checks: []settings.RepoCheck{
		{Name: "core", Paths: []string{"core/"}, Build: "make", Test: "make test"},
	}}
	steps, uncovered := checksFor(tg, []string{"core/a.go", "README"})
	if len(uncovered) != 0 || len(steps) != 2 {
		t.Fatalf("want core's build and test once, got %+v (uncovered %v)", steps, uncovered)
	}
}

// A changed file whose name git would quote (non-ASCII bytes) is matched by
// its real path, not by git's quoted form of it (#242).
func TestProofMatchesANonASCIIPathToItsCheck(t *testing.T) {
	dir := repo(t)
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "docs/café.md", "why\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "docs: café")
	tg := Target{RepoSpec: RepoSpec{Name: "api", Dir: dir, Base: "main"},
		Checks: []settings.RepoCheck{{Name: "docs", Paths: []string{"docs/"}, Test: "echo docs tested"}}}
	p := TakeProof(context.Background(), []Target{tg}, nil)
	if !p.OK || len(p.Repos[0].Checks) != 1 || p.Repos[0].Checks[0].label() != "docs test" {
		t.Fatalf("a change to docs/café.md should run the docs check: %+v", p.Repos[0])
	}
}

// A test failure that the base commit has too is not the change's: the proof
// passes and says so. One the base does not have still fails it.
func TestProofLetsThroughFailuresTheBaseHasToo(t *testing.T) {
	dir := repo(t)
	gitT(t, dir, "switch", "-q", "main")
	write(t, dir, "fails.txt", "--- FAIL: TestFlaky (0.01s)\nFAIL\texample.com/api\t0.02s\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "a test that fails")
	gitT(t, dir, "switch", "-q", "work")
	gitT(t, dir, "reset", "-q", "--hard", "main")
	write(t, dir, "server.go", "package api\n\nfunc Serve() {}\n")
	gitT(t, dir, "commit", "-qam", "change")
	test := "cat fails.txt; test ! -s fails.txt"
	ctx := context.Background()

	p := TakeProof(ctx, []Target{target(dir, "", test)}, nil)
	c := p.Repos[0].Checks[0]
	if !p.OK || !c.PreExisting || strings.Join(c.Failures, ",") != "TestFlaky,example.com/api" {
		t.Fatalf("failures the base has too should not fail the proof: %+v", p)
	}
	if md := p.Markdown(); !strings.Contains(md, "pre-existing") {
		t.Errorf("the pull request should say the failures are pre-existing:\n%s", md)
	}
	if out, _ := git(dir, "worktree", "list"); strings.Count(out, "\n") != 0 {
		t.Errorf("the base's worktree was left behind:\n%s", out)
	}

	write(t, dir, "fails.txt", "--- FAIL: TestFlaky (0.01s)\n--- FAIL: TestNew (0.01s)\nFAIL\texample.com/api\t0.02s\n")
	gitT(t, dir, "commit", "-qam", "breaks another")
	if p = TakeProof(ctx, []Target{target(dir, "", test)}, nil); p.OK || p.Repos[0].Checks[0].PreExisting {
		t.Fatalf("a failure the base does not have should fail the proof: %+v", p)
	}

	// Output naming no test FrIDE recognises proves nothing either way.
	write(t, dir, "fails.txt", "something broke\n")
	gitT(t, dir, "commit", "-qam", "unrecognised")
	if p = TakeProof(ctx, []Target{target(dir, "", test)}, nil); p.OK {
		t.Fatalf("an unrecognised failure should fail the proof: %+v", p)
	}
}

// baseFails sets up dir with main's test output being base and the change's
// being head, both printed by the returned test command.
func baseFails(t *testing.T, dir, base, head string) string {
	t.Helper()
	gitT(t, dir, "switch", "-q", "main")
	write(t, dir, "fails.txt", base)
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "a test that fails")
	gitT(t, dir, "switch", "-q", "work")
	gitT(t, dir, "reset", "-q", "--hard", "main")
	write(t, dir, "fails.txt", head)
	gitT(t, dir, "commit", "-qam", "change")
	return "cat fails.txt; test ! -s fails.txt"
}

// A package that fails without naming a test is not the base's failing test
// in that package: its tests no longer ran at all (#320).
func TestProofPackageFailureIsNotPreExisting(t *testing.T) {
	base := "--- FAIL: TestOld (0.01s)\nFAIL\texample.com/pkg/foo\t0.01s\n"
	for name, head := range map[string]string{
		"build failed": "pkg/foo/bar_test.go:3:1: syntax error\nFAIL\texample.com/pkg/foo [build failed]\n",
		"setup failed": "FAIL\texample.com/pkg/foo [setup failed]\n",
		"package only": "FAIL\texample.com/pkg/foo\t0.01s\n",
		"panic":        "--- FAIL: TestOld (0.01s)\npanic: boom\nFAIL\texample.com/pkg/foo\t0.01s\n",
		"second pkg":   base + "FAIL\texample.com/pkg/bar\t0.01s\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := repo(t)
			test := baseFails(t, dir, base+"FAIL\texample.com/pkg/bar\t0.01s\npanic: boom\n", head)
			p := TakeProof(context.Background(), []Target{target(dir, "", test)}, nil)
			if p.OK || p.Repos[0].Checks[0].PreExisting {
				t.Fatalf("%s should fail the proof: %+v", name, p)
			}
		})
	}
}

// A run that timed out is never pre-existing, whatever its partial output
// named (#320).
func TestProofTimeoutIsNotPreExisting(t *testing.T) {
	old := proofTimeout
	proofTimeout = time.Second
	defer func() { proofTimeout = old }()
	dir := repo(t)
	out := "--- FAIL: TestOld (0.01s)\nFAIL\texample.com/pkg/foo\t0.01s\n"
	baseFails(t, dir, out, out+"x\n")
	p := TakeProof(context.Background(), []Target{target(dir, "", "cat fails.txt; exec sleep 30")}, nil)
	if c := p.Repos[0].Checks[0]; p.OK || c.PreExisting || c.Err == "" {
		t.Fatalf("a run that timed out should fail the proof: %+v", p)
	}
}

// A jest failure is matched with the base's by file and title: the same
// title failing on the base in another file is not it (#353).
func TestProofJestFailureOfAnotherFileIsNotPreExisting(t *testing.T) {
	dir := repo(t)
	test := baseFails(t, dir, "FAIL src/a.test.js\n  ● Button › renders\n",
		"PASS src/a.test.js\nFAIL src/b.test.js\n  ● Button › renders\n")
	p := TakeProof(context.Background(), []Target{target(dir, "", test)}, nil)
	if p.OK || p.Repos[0].Checks[0].PreExisting {
		t.Fatalf("another file's failure on the base should not make this one pre-existing: %+v", p)
	}
}

// pytest's and jest's output is read as theirs: a run that stopped before its
// tests is not comparable (#345), parametrised IDs stay apart, and jest's
// "FAIL file" header, coloured or not, is no Go package line (#346).
func TestFailuresOfPytestAndJest(t *testing.T) {
	const esc = "\x1b"
	for _, tc := range []struct {
		name, out  string
		comparable bool
		names      string
	}{
		{"pytest collection error", "==================================== ERRORS ====================================\n" +
			"_______________________ ERROR collecting tests/test_b.py _______________________\n" +
			"ImportError while importing test module '/repo/tests/test_b.py'.\n" +
			"=========================== short test summary info ============================\n" +
			"ERROR tests/test_b.py - ModuleNotFoundError: No module named 'foo'\n" +
			"!!!!!!!!!!!!!!!!!!!! Interrupted: 1 error during collection !!!!!!!!!!!!!!!!!!!!\n", false, "tests/test_b.py"},
		{"pytest file error, collection continued", "FAILED tests/test_a.py::test_x - assert 1 == 2\nERROR tests/test_b.py\n", false, "tests/test_a.py::test_x,tests/test_b.py"},
		{"pytest parametrised", "FAILED tests/t.py::test[a b] - assert 1 == 2\nFAILED tests/t.py::test[a c]\nERROR tests/t.py::test_fix - fixture 'db' not found\n", true, "tests/t.py::test[a b],tests/t.py::test[a c],tests/t.py::test_fix"},
		{"jest", "FAIL src/a.test.js\n  ● Sum › adds\n\n    expect(received).toBe(expected)\n", true, "src/a.test.js › Sum › adds"},
		{"jest with duration", "FAIL src/a.test.js (5.123 s)\n  ● Sum › adds\n", true, "src/a.test.js › Sum › adds"},
		{"jest coloured", esc + "[0m" + esc + "[7m" + esc + "[1m" + esc + "[31m FAIL " + esc + "[39m" + esc + "[22m" + esc + "[27m" + esc + "[0m " + esc + "[2msrc/" + esc + "[22m" + esc + "[1ma.test.js" + esc + "[22m\n" +
			esc + "[1m" + esc + "[31m  " + esc + "[1m● " + esc + "[22m" + esc + "[1mSum › adds" + esc + "[39m" + esc + "[22m\n", true, "src/a.test.js › Sum › adds"},
		{"jest with no file header", "  ● Sum › adds\n", false, "Sum › adds"},
		{"jest two files", "FAIL src/a.test.js\n  ● Button › renders\nFAIL src/b.test.js\n  ● Button › renders\n", true, "src/a.test.js › Button › renders,src/b.test.js › Button › renders"},
		{"jest suite failed to run", "  ● Test suite failed to run\n\n    Cannot find module './b'\n", false, "Test suite failed to run"},
		{"jest coloured suite failed to run", esc + "[1m" + esc + "[31m  " + esc + "[1m● " + esc + "[22m" + esc + "[1mTest suite failed to run" + esc + "[39m" + esc + "[22m\n" +
			"  ● Sum › adds\n", false, "Sum › adds,Test suite failed to run"},
		{"go package line with spaces", "--- FAIL: TestX (0.01s)\nFAIL example.com/api 0.02s\nFAIL example.com/web 0.01s\n", false, "TestX,example.com/api,example.com/web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := comparable(tc.out); got != tc.comparable {
				t.Errorf("comparable = %v, want %v", got, tc.comparable)
			}
			if got := strings.Join(failureNames(tc.out), ","); got != tc.names {
				t.Errorf("failureNames = %q, want %q", got, tc.names)
			}
		})
	}
}

// An interrupted run is no verdict (#357): TakeProof stops at once, and
// `fride pr` records nothing, so the green proof stored before survives.
func TestAnInterruptedProofRecordsNothing(t *testing.T) {
	dir, _, f, _ := forgeT(t)
	cfg := testCfg(t)
	tg := []Target{target(dir, "", "true")}
	green := TakeProof(context.Background(), tg, nil)
	if !green.OK {
		t.Fatalf("setup: %+v", green)
	}
	if err := SaveProof(cfg, "t1", green); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "server.go", "package api\n\nfunc Serve() { moved() }\n") // the proof no longer holds

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	two := append(tg, Target{RepoSpec: RepoSpec{Name: "web", Dir: dir, Base: "main"}, Test: "true"})
	if p := TakeProof(ctx, two, nil); len(p.Repos) != 0 {
		t.Errorf("an interrupted proof went on with its repositories: %+v", p.Repos)
	}
	_, err := OpenPR(ctx, cfg, "t1", tg, PROptions{Forge: func(string) Forge { return f }})
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("an interrupted pr should say so: %v", err)
	}
	if got := LoadProof(cfg, "t1"); !got.OK || !got.Taken.Equal(green.Taken) {
		t.Errorf("the interrupted run replaced the green proof: %+v", got)
	}
}

// A proof stands for the configuration it ran under (#358): another proof
// mode, test command or check makes it stop holding; the same one keeps it.
func TestProofHoldsOnlyForTheConfigItRanUnder(t *testing.T) {
	dir := changed(t)
	tg := target(dir, "", "true")
	p := TakeProof(context.Background(), []Target{tg}, nil)
	if !p.Holds([]Target{tg}) {
		t.Fatal("an unchanged config should keep the proof holding")
	}
	ci := tg
	ci.CI = true
	pci := TakeProof(context.Background(), []Target{ci}, nil)
	if !pci.Holds([]Target{ci}) || pci.Holds([]Target{tg}) {
		t.Error("a CI proof should not hold once the proof is local")
	}
	test := tg
	test.Test = "go test ./..."
	if p.Holds([]Target{test}) {
		t.Error("a changed test command still holds")
	}
	chk := tg
	chk.Checks = []settings.RepoCheck{{Name: "web", Paths: []string{"*.go"}, Test: "true"}}
	if p.Holds([]Target{chk}) {
		t.Error("an added check still holds")
	}
	old := p
	old.Repos = []ProofRepo{p.Repos[0]}
	old.Repos[0].Config = ""
	if old.Holds([]Target{tg}) {
		t.Error("a proof stored without its config should be taken again")
	}
}
