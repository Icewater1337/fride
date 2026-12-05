package lessons

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/agent"
)

// Signal is one thing that went wrong in a task, collected by code from what
// FrIDE recorded: an issue in the decision log, a correction by the owner, a
// review that took several rounds.
type Signal struct{ Kind, Text string }

// MaxPerTask is how many lessons one task may add: a retro that finds ten is
// listing symptoms, and the lessons file is read by a person.
const MaxPerTask = 3

const retroSystem = `You run the retro of a finished coding task. You get what went wrong in it and
the lessons already known. For each root cause worth telling a future agent,
propose one lesson: a rule an agent can follow, naming the thing to do or avoid,
not a description of what happened. If a known lesson says the same, give its
id in "match" and nothing else matters. If nothing generalises, return none.
Fields: text (one or two sentences), cause (the root cause, one sentence),
repo (one of the task's repositories, or empty), role (coder, reviewer or
orchestrator, or empty for all), area (a folder or file inside repo it applies
to, or empty), match (an existing id, or empty).`

const retroSchema = `{"type":"object","additionalProperties":false,"required":["lessons"],"properties":{
"lessons":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["text","cause","repo","role","area","match"],
"properties":{"text":{"type":"string"},"cause":{"type":"string"},"repo":{"type":"string"},"role":{"type":"string"},"area":{"type":"string"},"match":{"type":"string"}}}}}}`

// Ask runs the retro agent; a variable so a test can answer instead.
var Ask = func(ctx context.Context, bin, dir, input string) ([]Proposal, error) {
	var out struct {
		Lessons []struct{ Text, Cause, Repo, Role, Area, Match string }
	}
	_, err := agent.Headless{Bin: bin, Dir: dir, Model: "sonnet", System: retroSystem, Schema: retroSchema, Tools: "Read,Grep,Glob"}.Run(ctx, input, &out)
	var ps []Proposal
	for _, l := range out.Lessons {
		ps = append(ps, Proposal(l))
	}
	return ps, err
}

// Retro asks the agent for lessons about a finished task's signals and
// records them. The agent only recommends: Apply decides what is kept.
func Retro(ctx context.Context, dir, bin, workDir, task string, repos []string, sig []Signal, now time.Time) (added []Lesson, crossed []Lesson, err error) {
	if len(sig) == 0 {
		return nil, nil, nil
	}
	s, err := Load(dir)
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s. Repositories: %s.\n\nWhat went wrong:\n", task, strings.Join(repos, ", "))
	for _, g := range sig {
		fmt.Fprintf(&b, "- [%s] %s\n", g.Kind, g.Text)
	}
	b.WriteString("\nKnown lessons:\n")
	for _, l := range s.Lessons {
		fmt.Fprintf(&b, "- %s [%s]: %s\n", l.ID, l.Tags(), l.Text)
	}
	ps, err := Ask(ctx, bin, workDir, b.String())
	if err != nil {
		return nil, nil, err
	}
	return Apply(dir, ps, task, repos, now)
}

// Apply records the agent's proposals, tagging them deterministically: a repo
// that is not one of the task's repos falls back to the only one, or none; a
// role it does not know, or an area that is not a plain relative path, is
// dropped to "everywhere". At most MaxPerTask are taken.
func Apply(dir string, ps []Proposal, task string, repos []string, now time.Time) (added, crossed []Lesson, err error) {
	for i, p := range ps {
		if i == MaxPerTask {
			break
		}
		switch {
		case contains(repos, p.Repo):
		case len(repos) == 1:
			p.Repo = repos[0]
		default:
			p.Repo = ""
		}
		if c := path.Clean(p.Area); p.Area == "" || path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
			p.Area = ""
		}
		if r := strings.ToLower(p.Role); r != RoleCoder && r != RoleReviewer && r != RoleOrchestrator {
			p.Role = ""
		}
		l, created, cross, rerr := Record(dir, p, task, now)
		if rerr != nil {
			if err == nil {
				err = rerr
			}
			continue
		}
		if created || cross {
			added = append(added, l)
		}
		if cross {
			crossed = append(crossed, l)
		}
	}
	return added, crossed, err
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s && s != "" {
			return true
		}
	}
	return false
}
