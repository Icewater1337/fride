package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/lessons"
)

// cmdLessons is `fride lessons`: where the learning loop's lessons live and
// what they say, most repeated first. It reads the file itself, so it works
// without a running server; edit or delete lessons in lessons.json by hand.
func cmdLessons(cfg *config.Config, args []string) {
	asJSON, args := flagBool(args, "--json")
	if len(args) > 0 {
		check(errors.New("usage: fride lessons [--json]"))
	}
	dir := lessons.Dir(cfg.StateDir)
	st, err := lessons.Load(dir)
	check(err)
	lessons.Sort(st.Lessons)
	if asJSON {
		check(json.NewEncoder(os.Stdout).Encode(st.Lessons))
		return
	}
	fmt.Printf("lessons: %s (edit lessons.json; LESSONS.md is generated)\n", dir)
	for _, l := range st.Lessons {
		flag := ""
		if l.ShouldBecomeCheck() {
			flag = "  ← should become a check"
		}
		fmt.Printf("%-5s %2d×  [%s]  %s%s\n", l.ID, l.Count, l.Tags(), l.Text, flag)
	}
	if len(st.Bad) > 0 {
		fmt.Printf("%d unreadable entries in lessons.json, kept as they are\n", len(st.Bad))
	}
}
