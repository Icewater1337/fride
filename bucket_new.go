package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin"
)

// `fride bucket new`: the questions of the New bucket dialog, in a terminal.
// A flag answers its question beforehand. Like the dialog it makes nothing
// before the check at the end was looked at.

// asker asks questions on the terminal, or reads the answers from a file.
type asker struct {
	in  *bufio.Reader
	tty bool
}

func newAsker() *asker {
	return &asker{in: bufio.NewReader(os.Stdin), tty: term.IsTerminal(int(os.Stdin.Fd()))}
}

// ask returns the answer, or def for an empty one.
func (a *asker) ask(question, def string) string {
	if def != "" {
		question += " [" + def + "]"
	}
	fmt.Print(question + ": ")
	line, err := a.in.ReadString('\n')
	if err != nil && line == "" {
		fmt.Println()
		fail(errors.New("no answer to that, so nothing was made"))
	}
	if !a.tty {
		fmt.Println() // the answer is not echoed
	}
	if line = strings.TrimSpace(line); line == "" {
		return def
	}
	return line
}

func (a *asker) yes(question string, def bool) bool {
	hint := " (y/N)"
	if def {
		hint = " (Y/n)"
	}
	switch strings.ToLower(a.ask(question+hint, "")) {
	case "":
		return def
	case "y", "yes":
		return true
	}
	return false
}

// secret reads a line without showing it.
func (a *asker) secret(question string) string {
	if !a.tty {
		return a.ask(question, "")
	}
	fmt.Print(question + ": ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	check(err)
	return strings.TrimSpace(string(b))
}

// cleanup is what has to be undone when the command ends early.
var cleanup func()

func fail(err error) {
	if cleanup != nil {
		cleanup()
	}
	check(err)
}

// apiCall is a call that ends the command, tidily, when it fails.
func apiCall(method, path string, in, out any, timeout time.Duration) {
	if err := serverCall(method, path, in, out, timeout); err != nil {
		fail(err)
	}
}

type signinAnswer struct {
	ID string `json:"id"`
	signin.View
}

// signInHere signs in at a git server and returns the finished sign-in. It is
// cancelled when the command ends before a bucket took it. companion is the
// companion's git identity to use instead, if any.
func signInHere(a *asker, kind, host string, byToken bool, companion string) signinAnswer {
	req := map[string]string{"kind": kind, "host": host}
	if companion != "" {
		req["companion"], byToken = companion, false
	}
	for {
		if byToken {
			req["token"] = a.secret("Access token for " + host + " (not shown)")
		}
		var v signinAnswer
		err := serverCall("POST", "/api/signin", req, &v, time.Minute)
		var said struct {
			Missing  *signin.Missing  `json:"missing"`
			NeedsApp *signin.NeedsApp `json:"needsApp"`
		}
		replyBody(err, &said)
		switch {
		case said.Missing != nil:
			fmt.Println(said.Missing.Text)
			if said.Missing.Command != "" {
				fmt.Println("  run: " + said.Missing.Command)
			}
			if !a.yes("Try again?", true) {
				fail(errors.New("not signed in, so nothing was made"))
			}
			continue
		case said.NeedsApp != nil:
			fmt.Printf("%s\n  1. open %s\n  2. add an application called %q, not confidential, with the scopes %s\n",
				err, said.NeedsApp.Page, said.NeedsApp.Name, strings.Join(said.NeedsApp.Scopes, ", "))
			req["client_id"] = a.ask("  3. its application ID", "")
			continue
		case err != nil && byToken && a.tty:
			fmt.Println(err)
			continue
		case err != nil:
			fail(err)
		}
		cancel := func() { _ = serverCall("DELETE", "/api/signin/"+url.PathEscape(v.ID), nil, nil, 10*time.Second) }
		cleanup = cancel
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt)
		go func() {
			<-stop
			cancel()
			os.Exit(130)
		}()
		said1 := false
		for v.State == signin.Waiting {
			if v.Code != "" && !said1 {
				said1 = true
				fmt.Printf("\n  Open   %s\n  Enter  %s\n\nWaiting for you to confirm it there (Ctrl-C cancels)…\n", v.URL, v.Code)
			}
			time.Sleep(700 * time.Millisecond)
			apiCall("GET", "/api/signin/"+url.PathEscape(v.ID), nil, &v, 30*time.Second)
		}
		if v.State != signin.Done {
			fail(errors.New(v.Error))
		}
		fmt.Printf("Signed in at %s as %s.\n", host, v.Account.Login)
		for _, n := range v.Account.Notes {
			fmt.Println("  " + n)
		}
		return v
	}
}

// companionLogins are the git identities the companion gave this FrIDE.
func companionLogins() (out []settings.GitIdentity) {
	var have struct {
		Identities []struct {
			settings.GitIdentity
			Managed  bool `json:"managed"`
			HasToken bool `json:"has_token"`
		} `json:"identities"`
	}
	apiCall("GET", "/api/git/identities", nil, &have, time.Minute)
	for _, g := range have.Identities {
		if g.Managed && g.HasToken {
			out = append(out, g.GitIdentity)
		}
	}
	return out
}

// askLogin asks which git server, and signs in. ok is false for "not now".
// companion is the companion's git identity to use, which says where, too.
func askLogin(a *asker, kind, host string, byToken, browser bool, companion string) (id settings.GitIdentity, from signinAnswer, ok bool) {
	given := companionLogins()
	if companion != "" {
		at := slices.IndexFunc(given, func(g settings.GitIdentity) bool { return g.ID == companion })
		if at < 0 {
			fail(fmt.Errorf("the companion gives no login %q", companion))
		}
		kind, host = given[at].Kind, given[at].Host
	}
	if kind == "" {
		switch strings.ToLower(a.ask("Git login: github, gitlab, other, or none for not now", "github")) {
		case "github":
			kind = settings.GitHub
		case "gitlab":
			kind = settings.GitLab
		case "other":
			kind = settings.Generic
		case "none":
			kind = "none"
		default:
			fail(errors.New("one of github, gitlab, other, none"))
		}
	}
	if kind == "none" {
		return id, from, false
	}
	if kind == "other" {
		kind = settings.Generic
	}
	if host == "" {
		def := map[string]string{settings.GitHub: "github.com", settings.GitLab: "gitlab.com"}[kind]
		host = a.ask("Its server", def)
	}
	if companion == "" && !byToken && !browser {
		for _, g := range given {
			if g.Kind == kind && settings.HostKey(g.Host) == settings.HostKey(host) && a.yes(fmt.Sprintf("Use the login %s of the companion?", g.ID), false) {
				companion = g.ID
				break
			}
		}
	}
	if kind == settings.Generic {
		byToken = true
	}
	if companion == "" && !byToken && !browser {
		byToken = strings.HasPrefix(strings.ToLower(a.ask("Sign in with a code in the browser, or with an access token? (code/token)", "code")), "t")
	}
	from = signInHere(a, kind, host, byToken, companion)
	name := kind
	if kind == settings.Generic {
		name = "git"
	}
	return settings.GitIdentity{ID: name, Kind: kind, Host: host}, from, true
}

const bucketNewUsage = `usage: fride bucket new [<name>] [--color <c>] [--no-wall]
         [--login github|gitlab|other|none] [--host <server>] [--token | --code]
         [--companion <git identity of the companion>]
         [--commit-name <n>] [--commit-email <e>] [--repo <address>]... [--yes]
What no flag answers is asked.`

func bucketNew(args []string) {
	b := bucket.Bucket{RunsIn: bucket.Sbx}
	color, args := flagValue(args, "--color")
	kind, args := flagValue(args, "--login")
	host, args := flagValue(args, "--host")
	companion, args := flagValue(args, "--companion")
	person, args := flagValue(args, "--commit-name")
	email, args := flagValue(args, "--commit-email")
	noWall, args := flagBool(args, "--no-wall")
	byToken, args := flagBool(args, "--token")
	byCode, args := flagBool(args, "--code")
	yes, args := flagBool(args, "--yes")
	repos, args := flagValues(args, "--repo")
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) || !slices.Contains([]string{"", "github", "gitlab", "other", "none"}, kind) {
		check(errors.New(bucketNewUsage))
	}
	a := newAsker()

	var places struct {
		Places []struct {
			ID    string        `json:"id"`
			Ready bool          `json:"ready"`
			Needs []bucket.Need `json:"needs"`
		} `json:"places"`
	}
	apiCall("GET", "/api/places", nil, &places, time.Minute)
	if len(args) == 1 {
		b.Title = args[0]
	} else if b.Title = a.ask("Name of the bucket", ""); b.Title == "" {
		fail(errors.New("a bucket needs a name"))
	}
	if b.Color = color; color == "" {
		var have bucketList
		apiCall("GET", "/api/buckets", nil, &have, time.Minute)
		b.Color = bucket.Colors[len(have.Buckets)%(len(bucket.Colors)-1)]
	}
	for _, p := range places.Places {
		if p.ID != bucket.Sbx || p.Ready || noWall {
			continue
		}
		fmt.Println("A bucket runs in a virtual machine of its own, and this computer cannot run one yet:")
		for _, n := range p.Needs {
			fmt.Println("  " + n.Text)
			if n.Command != "" {
				fmt.Println("    run: " + n.Command)
			}
		}
		if !a.yes("Make it without a wall? It only sorts then: its agents can read what you can on this computer", false) {
			fail(errors.New("nothing was made"))
		}
		noWall = true
	}
	if noWall {
		b.RunsIn = bucket.Here
	}

	id, from, signed := askLogin(a, kind, host, byToken, byCode, companion)
	fmt.Println("\nWho commits in this bucket? This computer's own git settings are never used in it.")
	if person == "" {
		person = a.ask("  Name", from.Account.Name)
	}
	if email == "" {
		email = a.ask("  Email", from.Account.Email)
	}
	if person == "" || email == "" {
		fail(errors.New("the commit identity cannot stay empty"))
	}
	b.Commit = bucket.Person{Name: person, Email: email}
	req := struct {
		bucket.Bucket
		Signins map[string]string `json:"signins,omitempty"`
	}{}
	if signed {
		id.Name, id.Email = person, email
		b.Git = bucket.Git{Identities: []bucket.Identity{{GitIdentity: id}}, Default: id.ID}
		req.Signins = map[string]string{id.ID: from.ID}
	}
	if b.Repos = repos; len(repos) == 0 && !yes {
		b.Repos = askRepos(a, from.ID)
	}

	req.Bucket = b
	apiCall("POST", "/api/buckets?check=1", req, nil, time.Minute)
	fmt.Println("\nThe check:")
	bad := false
	try := from.ID
	if signed {
		until := ""
		if e := from.Account.Expires; !e.IsZero() {
			until = ", until " + e.Local().Format("2 Jan 2006")
		}
		fmt.Printf("  ok  signed in at %s as %s%s\n", id.Host, from.Account.Login, until)
	} else {
		try = "none"
		fmt.Println("  !   no git login: nothing can be pushed until you sign in")
	}
	for _, u := range b.Repos {
		var may signin.Access
		err := serverCall("POST", "/api/signin/"+url.PathEscape(try)+"/try", map[string]string{"repo": u}, &may, time.Minute)
		switch {
		case err != nil:
			fmt.Printf("  x   %s: %v\n", u, err)
			bad = true
		case !may.Read:
			fmt.Printf("  x   %s: this login cannot read it, or it does not exist\n", u)
			bad = true
		case !may.Push:
			fmt.Printf("  !   %s: can be read, but not pushed to\n", u)
		default:
			fmt.Printf("  ok  %s: can be read and pushed to\n", u)
		}
	}
	fmt.Printf("  ok  commits are made by %s <%s>\n", person, email)
	if b.Walled() {
		fmt.Println("  ok  runs in a virtual machine of its own")
	} else {
		fmt.Println("  !   not isolated: its agents can read what you can on this computer")
	}
	if bad {
		fail(errors.New("nothing was made: leave out what cannot be read, or sign in with a login that can"))
	}
	if !yes && !a.yes("Make the bucket?", true) {
		fail(errors.New("nothing was made"))
	}
	var made bucketInfo
	apiCall("POST", "/api/buckets", req, &made, 2*time.Minute)
	cleanup = nil // the bucket has the login now
	fmt.Printf("\nThe bucket %s is made. Starting it…\n", made.ID)
	check(serverCall("POST", "/api/buckets/"+made.ID+"/start", nil, &made, 10*time.Minute))
	fmt.Printf("It is awake. A task in it: fride task new --bucket %s <name>\n", made.ID)
}

// askRepos lets the repositories of a login be picked by number, and others be
// typed.
func askRepos(a *asker, from string) (out []string) {
	var can struct {
		Repos []signin.Repo `json:"repos"`
	}
	if from != "" {
		if err := serverCall("GET", "/api/signin/"+url.PathEscape(from)+"/repos", nil, &can, time.Minute); err != nil {
			fmt.Printf("\nThe repositories could not be listed: %v\n", err)
		}
	}
	if len(can.Repos) > 0 {
		fmt.Println("\nRepositories this login can see:")
		for i, r := range can.Repos {
			if i == 60 {
				fmt.Printf("  … and %d more, by their address\n", len(can.Repos)-i)
				break
			}
			fmt.Printf("  %3d  %s\n", i+1, r.Name)
		}
	}
	for _, w := range strings.Fields(strings.ReplaceAll(a.ask("Repositories for the bucket: numbers or addresses, empty for none yet", ""), ",", " ")) {
		n, err := strconv.Atoi(w)
		switch {
		case err != nil:
			out = append(out, w)
		case n < 1 || n > len(can.Repos):
			fail(fmt.Errorf("there is no repository number %d", n))
		default:
			out = append(out, can.Repos[n-1].URL)
		}
	}
	return out
}

// flagValues is flagValue for a flag that can come several times.
func flagValues(args []string, name string) (vals, rest []string) {
	for slices.ContainsFunc(args, func(a string) bool { return a == name || strings.HasPrefix(a, name+"=") }) {
		i := slices.IndexFunc(args, func(a string) bool { return a == name || strings.HasPrefix(a, name+"=") })
		n := 1
		if args[i] == name {
			n = 2
		}
		if i+n > len(args) {
			check(fmt.Errorf("%s needs a value", name))
		}
		v, _ := flagValue(args[i:i+n], name)
		vals = append(vals, v)
		args = slices.Delete(slices.Clone(args), i, i+n)
	}
	return vals, args
}

// ---------------------------------------------------------------- the others

type bucketInfo struct {
	bucket.View
	Label string `json:"label"`
	Tasks int    `json:"tasks"`
	Info  struct {
		Problems []string `json:"problems"`
	} `json:"info"`
	Logins map[string]struct {
		signin.Status
		Warning string `json:"warning"`
	} `json:"logins"`
}

type bucketList struct {
	Buckets []bucketInfo `json:"buckets"`
}

func bucketLs(w io.Writer) {
	var l bucketList
	check(serverCall("GET", "/api/buckets", nil, &l, time.Minute))
	fmt.Fprintf(w, "%-20s %-10s %-14s %5s  %s\n", "BUCKET", "STATE", "WALL", "TASKS", "NAME")
	for _, b := range l.Buckets {
		wall := "own machine"
		if b.ID == bucket.Default {
			wall = "none"
		} else if !b.Isolated {
			wall = "not isolated"
		}
		fmt.Fprintf(w, "%-20s %-10s %-14s %5d  %s\n", b.ID, b.State, wall, b.Tasks, b.Label)
		if b.Companion {
			fmt.Fprintf(w, "    the companion may hand work to it\n")
		}
		if b.Error != "" {
			fmt.Fprintf(w, "    ! %s\n", b.Error)
		}
		for _, p := range b.Info.Problems {
			fmt.Fprintf(w, "    ! not handed over: %s\n", p)
		}
		for _, id := range b.Git.Identities {
			if l := b.Logins[id.ID]; l.Warning != "" {
				fmt.Fprintf(w, "    ! %s  (fride bucket sign-in %s %s)\n", l.Warning, b.ID, id.ID)
			}
		}
	}
	var gone struct {
		Buckets []bucket.Deleted `json:"buckets"`
	}
	check(serverCall("GET", "/api/deleted-buckets", nil, &gone, time.Minute))
	for _, d := range gone.Buckets {
		fmt.Fprintf(w, "deleted: %s, kept until %s  (fride bucket restore %s)\n", d.Bucket.Label(), d.Expires.Local().Format("2 Jan 2006"), d.Entry)
	}
}

// bucketSignIn signs in again, or, with add or for the first time, anew.
func bucketSignIn(id, login string, add bool) {
	var b bucketInfo
	check(serverCall("GET", "/api/buckets/"+url.PathEscape(id), nil, &b, time.Minute))
	a := newAsker()
	if login == "" && !add && len(b.Git.Identities) > 0 {
		if len(b.Git.Identities) > 1 {
			var have []string
			for _, i := range b.Git.Identities {
				have = append(have, i.ID)
			}
			check(fmt.Errorf("which login of %s: %s? --add signs in at another server", b.ID, strings.Join(have, ", ")))
		}
		login = b.Git.Identities[0].ID
	}
	at := slices.IndexFunc(b.Git.Identities, func(i bucket.Identity) bool { return i.ID == login })
	req := map[string]any{}
	if at >= 0 {
		have := b.Git.Identities[at]
		_, from, _ := askLogin(a, have.Kind, have.Host, false, false, "")
		req["signin"] = from.ID
	} else if login != "" {
		check(fmt.Errorf("the bucket %s has no login %q", b.ID, login))
	} else {
		n, from, ok := askLogin(a, "", "", false, false, "")
		if !ok {
			return
		}
		n.Name, n.Email = a.ask("Commits there are made by: name", b.Commit.Name), a.ask("  email", b.Commit.Email)
		base := n.ID
		for i := 2; slices.ContainsFunc(b.Git.Identities, func(x bucket.Identity) bool { return x.ID == n.ID }); i++ {
			n.ID = base + "-" + strconv.Itoa(i)
		}
		login = n.ID
		req["signin"], req["identity"] = from.ID, n
	}
	apiCall("PUT", "/api/buckets/"+b.ID+"/logins/"+url.PathEscape(login), req, nil, 2*time.Minute)
	cleanup = nil
	fmt.Printf("%s is signed in.\n", b.Label)
}

func bucketRm(id, confirm string) {
	var b bucketInfo
	check(serverCall("GET", "/api/buckets/"+url.PathEscape(id), nil, &b, time.Minute))
	if confirm == "" {
		fmt.Printf("This deletes the bucket %s with its %d task(s), uncommitted work included. A copy stays for 30 days, without its logins.\n", b.Label, b.Tasks)
		confirm = newAsker().ask("Type its name to delete it", "")
	}
	var d bucket.Deleted
	check(serverCall("DELETE", "/api/buckets/"+b.ID+"?confirm="+url.QueryEscape(confirm), nil, &d, 5*time.Minute))
	fmt.Printf("Deleted %s. Until %s it comes back with: fride bucket restore %s\n", b.Label, d.Expires.Local().Format("2 Jan 2006"), d.Entry)
}

// taskInBucket is `fride task new --bucket`: the bucket's engine makes it.
func taskInBucket(id string, req map[string]any, names []string) {
	at := "/api/node/@" + url.PathEscape(id)
	if id != bucket.Default {
		check(serverCall("POST", "/api/buckets/"+url.PathEscape(id)+"/start", nil, nil, 10*time.Minute))
	}
	var cfg struct {
		CoreRepos []string `json:"coreRepos"`
	}
	check(serverCall("GET", at+"/config", nil, &cfg, time.Minute))
	repos := []map[string]string{}
	add := func(spec string) {
		name, base, _ := strings.Cut(spec, ":")
		repos = append(repos, map[string]string{"name": name, "baseRef": base})
	}
	for _, n := range names {
		add(n)
	}
	if len(repos) == 0 {
		for _, n := range cfg.CoreRepos {
			add(n)
		}
	}
	if len(repos) == 0 { // the only one there is
		var have []struct {
			Name string `json:"name"`
		}
		check(serverCall("GET", at+"/repos", nil, &have, time.Minute))
		if len(have) != 1 {
			var l []string
			for _, h := range have {
				l = append(l, h.Name)
			}
			check(fmt.Errorf("name at least one repository of the bucket %s: %s", id, strings.Join(l, ", ")))
		}
		add(have[0].Name)
	}
	req["repos"] = repos
	var t struct {
		Slug string `json:"slug"`
	}
	check(serverCall("POST", at+"/tasks", req, &t, 10*time.Minute))
	fmt.Printf("the task %s is in the bucket %s: open it in FrIDE\n", t.Slug, id)
}
