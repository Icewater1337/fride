package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/review"
	"github.com/Icewater1337/fride/internal/stack"
	"github.com/Icewater1337/fride/internal/store"
	"github.com/Icewater1337/fride/internal/task"
)

// parkTimeout covers a push per repository and deleting what a build left.
const parkTimeout = 30 * time.Minute

// cmdTaskStatus moves a task. A running server does it where there is one: it
// owns the task's terminals, which have to end before the code goes.
func cmdTaskStatus(cfg *config.Config, st *store.Store, t *store.Task, s store.Status) error {
	var notes []string
	if servesHome(cfg) {
		var v struct {
			EvidenceWarning string   `json:"evidenceWarning"`
			Notes           []string `json:"notes"`
		}
		if err := serverCall(http.MethodPut, "/api/tasks/"+t.Slug+"/status", map[string]any{"status": s}, &v, parkTimeout); err != nil {
			return err
		}
		if notes = v.Notes; v.EvidenceWarning != "" {
			notes = append(notes, v.EvidenceWarning)
		}
	} else if s != store.StatusDone {
		var err error
		if _, notes, err = task.Reopen(cfg, st, t.Slug, s); err != nil {
			return err
		}
	} else if t.Status != s || t.CodeHere() == nil {
		if !cfg.Settings.ReviewTabDisabled() {
			if err := review.CheckDone(cfg, t.Slug); err != nil {
				return err
			}
		}
		if _, err := st.Update(t.Slug, func(t *store.Task) error { t.Status = s; return nil }); err != nil {
			return err
		}
		if cfg.Settings != nil && !cfg.Settings.KeepDoneCode {
			p, err := task.Park(cfg, st, t.Slug)
			if err != nil {
				return err
			}
			printParked(p)
		} else if cur := stack.Get(cfg, t.Slug); cur.Up {
			fmt.Println("task done — stopping the stack")
			_, _ = stack.Down(cfg, t.Slug)
		}
	}
	for _, n := range notes {
		fmt.Printf("  %s\n", n)
	}
	fmt.Printf("%s -> %s\n", t.Slug, s)
	return nil
}

func printParked(p *store.Parked) {
	for _, r := range p.Repos {
		where := "nothing uncommitted"
		if r.Pushed != "" {
			where = "uncommitted work on origin/" + r.Pushed
		} else if r.WIP != "" {
			where = "uncommitted work in commit " + r.WIP + " here (no origin to push to)"
		}
		fmt.Printf("  %s: parked, %s\n", r.Name, where)
	}
	for repo, why := range p.Kept {
		fmt.Printf("  %s: KEPT, %s\n", repo, why)
	}
}

// cmdTaskPark parks done tasks: those from before parking existed, and those
// something was in the way of.
func cmdTaskPark(cfg *config.Config, st *store.Store, args []string) {
	all, args := flagBool(args, "--all")
	dry, args := flagBool(args, "--dry-run")
	if all == (len(args) == 1) {
		check(errors.New("usage: fride task park <task>|--all [--dry-run]"))
	}
	var tasks []*store.Task
	if all {
		list, err := st.List()
		check(err)
		for _, t := range list {
			if t.Status == store.StatusDone && (t.Parked == nil || t.Parked.Pending || len(t.Parked.Kept) > 0) {
				tasks = append(tasks, t)
			}
		}
	} else {
		t, err := st.Resolve(args[0])
		check(err)
		tasks = []*store.Task{t}
	}
	served := servesHome(cfg)
	failed := 0
	for i, t := range tasks {
		fmt.Printf("[%d/%d] %s\n", i+1, len(tasks), t.Slug)
		if dry {
			dirty, keep := task.Uncommitted(cfg, t), task.WouldKeep(cfg, t)
			for _, r := range t.Repos {
				if err := keep[r.Name]; err != nil {
					fmt.Printf("  %s: would be KEPT, %v\n", r.Name, err)
				} else if lines := dirty[r.Name]; len(lines) > 0 {
					fmt.Printf("  %s: would push %d uncommitted file(s)\n    %s\n", r.Name, len(lines), strings.Join(lines, "\n    "))
				}
			}
			continue
		}
		p, err := &store.Parked{}, error(nil)
		if served {
			err = serverCall(http.MethodPost, "/api/tasks/"+t.Slug+"/park", nil, p, parkTimeout)
		} else {
			p, err = task.Park(cfg, st, t.Slug)
		}
		if err != nil {
			fmt.Printf("  not parked: %v\n", err)
			failed++
			continue
		}
		if printParked(p); len(p.Kept) > 0 {
			failed++
		}
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "%d of %d task(s) still have code in their workspace\n", failed, len(tasks))
		os.Exit(1)
	}
}
