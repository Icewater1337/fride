package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/gitid"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin"
	"github.com/Icewater1337/fride/internal/vault"
)

// The buckets' git logins at the front (docs/BUCKETS.md). A sign-in is first
// a thing of its own, held in memory, so that cancelling the dialog that asked
// for it leaves nothing. A bucket then takes the login over. From then on it
// is in the vault, the front renews it, and an engine is told no more of it
// than its place lets it know.

// flow is a sign-in that no bucket has taken yet.
type flow struct {
	*signin.Flow
	since time.Time
	from  string // the companion's identity it is, if any
}

// flowsLast is how long a sign-in waits to be used.
const flowsLast = 45 * time.Minute

// loginView is a bucket's login as the API shows it.
type loginView struct {
	signin.Status
	// Warning says what needs you: a login that is refused, missing or about
	// to run out.
	Warning string `json:"warning,omitempty"`
}

// warnBefore is how long before its end a login is warned about.
const warnBefore = 14 * 24 * time.Hour

func (s *Server) loginViews(b bucket.Bucket) map[string]loginView {
	if len(b.Git.Identities) == 0 {
		return nil
	}
	out := map[string]loginView{}
	for _, id := range b.Git.Identities {
		if id.SignIn == "" {
			continue
		}
		v := loginView{Status: s.buckets.keep.Status(b.ID, id.ID)}
		left := time.Until(v.Expires)
		switch {
		case id.SignIn == bucket.SignInCompanion && v.Refused:
			v.Warning = id.Host + " refuses the login the companion gave. It has to give a new one, or sign in here."
		case id.SignIn == bucket.SignInCompanion && !v.Set && v.Note == "":
			v.Warning = "The companion gives no login for " + id.Host + " any more. Sign in here instead."
		case v.Refused:
			v.Warning = id.Host + " refuses this login. Sign in again."
		case !v.Set && v.Note == "":
			v.Warning = "Not signed in at " + id.Host + "."
		case !v.Set:
			v.Warning = v.Note
		case v.Renews || v.Expires.IsZero() || id.SignIn == bucket.SignInCompanion:
		case left <= 0:
			v.Warning = "The login for " + id.Host + " has run out. Sign in again."
		case left < warnBefore:
			v.Warning = fmt.Sprintf("The login for %s ends in %s.", id.Host, days(left))
		}
		out[id.ID] = v
	}
	return out
}

func days(d time.Duration) string {
	switch n := int(d.Hours() / 24); n {
	case 0:
		return "less than a day"
	case 1:
		return "a day"
	default:
		return strconv.Itoa(n) + " days"
	}
}

func serverOf(id bucket.Identity) signin.Server { return signin.Server{Kind: id.Kind, Host: id.Host} }

// prepare tells an engine that starts the tokens of its bucket's logins, each
// good for a while, and its secrets. With an error h is not to be used, but it
// says of each whether the bucket is to have it: one that cannot be read now
// is not one that was taken away.
func (s *Server) prepare(ctx context.Context, b bucket.Bucket, h *bucket.Hello) error {
	h.Tokens = map[string]string{}
	var errs []error
	for _, id := range b.Git.Identities {
		if _, err := s.companionLogin(b.ID, id); err != nil {
			errs = append(errs, err)
		}
		l, _, err := s.buckets.keep.Fresh(ctx, b.ID, id.ID, serverOf(id))
		switch {
		case err == nil:
			h.Tokens[id.ID] = l.Token
		case !errors.Is(err, vault.ErrNone):
			errs = append(errs, err)
			h.Tokens[id.ID] = "unreadable"
		case id.SignIn != "":
			h.Tokens[id.ID] = "" // its login is kept here, and there is none
		}
	}
	secrets, err := s.secretsOf(b)
	h.Secrets = secrets
	return errors.Join(append(errs, err)...)
}

// checkLogins is how often a server is asked whether it still takes a login.
const checkLogins = time.Hour

// freshLogins renews the logins of a bucket that is awake, in time for its
// agents not to notice. A walled bucket's stay outside, where the next request
// takes the new one; an engine that runs here is told.
func (s *Server) freshLogins(e *bucket.Engine) {
	b, err := s.buckets.m.Get(e.Bucket)
	if err != nil {
		return
	}
	s.buckets.mu.Lock()
	v := s.buckets.viewLocked(b.ID)
	check := time.Since(v.checked) > checkLogins
	if check {
		v.checked = time.Now()
	}
	s.buckets.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tell := false
	for _, id := range b.Git.Identities {
		if id.SignIn == "" {
			continue
		}
		if id.SignIn == bucket.SignInCompanion {
			s.followCompanion(b, id)
		}
		_, renewed, err := s.buckets.keep.Fresh(ctx, b.ID, id.ID, serverOf(id))
		if err != nil {
			continue // Status says it
		}
		tell = tell || renewed
		if check && !renewed {
			if _, err := s.buckets.keep.Check(ctx, b.ID, id.ID, serverOf(id)); errors.Is(err, signin.ErrRefused) {
				log.Printf("bucket %s: %s refuses the login %s", b.ID, id.Host, id.ID)
			}
		}
	}
	if tell && !e.Walled {
		if err := s.buckets.m.Apply(b.ID); err != nil {
			log.Printf("bucket %s: handing over a renewed login: %v", b.ID, err)
		}
	}
}

// companionLogin brings a login that is the companion's in line with what the
// companion gives now, and reports whether that changed it. The bucket has a
// copy of its own, so that nothing but this knows of the companion.
func (s *Server) companionLogin(bucketID string, id bucket.Identity) (changed bool, err error) {
	if id.SignIn != bucket.SignInCompanion {
		return false, nil
	}
	var now signin.Login
	if g, ok := s.companionIdentity(id.From); ok && serverOf(id) == serverOf(bucket.Identity{GitIdentity: g}) {
		switch t, err := gitid.Token(s.cfg.StateDir, g.ID); {
		case err == nil:
			now.Token = t
		case !errors.Is(err, os.ErrNotExist):
			return false, fmt.Errorf("the companion's login %s: %w", g.ID, err)
		}
	}
	old, err := s.buckets.keep.Login(bucketID, id.ID)
	if err != nil && !errors.Is(err, vault.ErrNone) {
		return false, err
	}
	if old.Token == now.Token {
		return false, nil
	}
	now.Account = old.Account
	return true, s.buckets.keep.Set(bucketID, id.ID, now)
}

// companionIdentity is a git identity the companion set. One of the user's own
// with the same id hides it, and is never given to a bucket.
func (s *Server) companionIdentity(id string) (settings.GitIdentity, bool) {
	g, ok := s.cfg.Settings.GitIdentity(id)
	g.Host = settings.HostKey(g.Host)
	return g, ok && g.Managed
}

// followCompanion is companionLogin for a bucket that may be running.
func (s *Server) followCompanion(b bucket.Bucket, id bucket.Identity) {
	changed, err := s.companionLogin(b.ID, id)
	if err != nil {
		log.Printf("bucket %s: %v", b.ID, err)
	}
	if !changed {
		return
	}
	if l, _ := s.buckets.keep.Login(b.ID, id.ID); l.Token != "" && b.Walled() {
		return // it stays outside, where the next request takes the new one
	}
	if err := s.buckets.m.Apply(b.ID); err != nil {
		log.Printf("bucket %s: handing over the companion's login: %v", b.ID, err)
	}
}

// companionChanged passes on what the companion did to its identity id.
func (s *Server) companionChanged(id string) {
	if s.buckets == nil {
		return
	}
	s.buckets.ending.Go(func() {
		for _, b := range s.buckets.m.List() {
			for _, g := range b.Git.Identities {
				if g.From == id {
					s.followCompanion(b.Bucket, g)
				}
			}
		}
	})
}

// ---------------------------------------------------------------- signing in

func (s *Server) flow(id string) *flow {
	s.buckets.mu.Lock()
	defer s.buckets.mu.Unlock()
	return s.buckets.flows[id]
}

// endFlow is for a sign-in nobody wants (any more). One that was confirmed is
// a login at the server by now, and is ended there. An access token is yours
// and stays.
func (s *Server) endFlow(id string) {
	if f := s.flow(id); f != nil {
		if l, done := f.Login(); done && l.OAuth {
			s.endLogin(f.Server, l)
		}
	}
	s.dropFlow(id)
}

// dropFlow forgets a sign-in, and ends it if it is under way.
func (s *Server) dropFlow(id string) {
	s.buckets.mu.Lock()
	f := s.buckets.flows[id]
	delete(s.buckets.flows, id)
	s.buckets.mu.Unlock()
	if f != nil {
		f.Cancel()
	}
}

// dropOldFlows forgets the sign-ins nobody came back for; all at the end.
func (s *Server) dropOldFlows(all bool) {
	s.buckets.mu.Lock()
	var old []string
	for id, f := range s.buckets.flows {
		if all || time.Since(f.since) > flowsLast {
			old = append(old, id)
		}
	}
	s.buckets.mu.Unlock()
	for _, id := range old {
		s.endFlow(id)
	}
}

// signinView is a sign-in as the API shows it.
type signinView struct {
	ID string `json:"id"`
	signin.View
}

func (s *Server) signinView(id string, f *flow) signinView {
	v := signinView{ID: id, View: f.View()}
	l, done := f.Login()
	if !done || !l.OAuth || f.Server.Kind != settings.GitHub {
		return v
	}
	// GitHub keeps ten logins of one tool per account and ends the oldest
	// when an eleventh comes.
	n := 1
	for _, b := range s.buckets.m.List() {
		for _, id := range b.Git.Identities {
			if st := s.buckets.keep.Status(b.ID, id.ID); id.Kind == settings.GitHub && st.OAuth && st.Account == l.Account && settings.HostKey(id.Host) == settings.HostKey(f.Server.Host) {
				n++
			}
		}
	}
	v.Account.Notes = slices.Clone(v.Account.Notes)
	if n >= 8 {
		v.Account.Notes = append(v.Account.Notes, fmt.Sprintf("This is direct login number %d of this account in FrIDE. GitHub keeps ten, your own gh included, and ends the oldest one then. An access token does not count.", n))
	}
	return v
}

// handleSignIn: POST /api/signin starts a sign-in or tries a token,
// GET /api/signin/<id> is where it stands, DELETE cancels it.
// GET …/<id>/repos lists what it reaches, POST …/<id>/try {repo} asks what it
// may do there.
func (s *Server) handleSignIn(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/signin"), "/")
	id, action, _ := strings.Cut(rest, "/")
	if id == "" {
		if r.Method != http.MethodPost {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		s.startSignIn(w, r)
		return
	}
	if id == "none" && action == "try" && r.Method == http.MethodPost {
		s.tryRepo(w, r, signin.Server{}, signin.Login{})
		return
	}
	f := s.flow(id)
	if f == nil {
		writeErr(w, 404, errors.New("this sign-in is over; start again"))
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.signinView(id, f))
	case action == "" && r.Method == http.MethodDelete:
		s.endFlow(id)
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		l, done := f.Login()
		if !done {
			writeErr(w, 409, errors.New("the sign-in is not done"))
			return
		}
		s.useLogin(w, r, action, f.Server, l)
	}
}

// useLogin answers what a login can see and do.
func (s *Server) useLogin(w http.ResponseWriter, r *http.Request, action string, at signin.Server, l signin.Login) {
	switch {
	case action == "repos" && r.Method == http.MethodGet:
		repos, err := at.Repos(r.Context(), l.Token, l.OAuth)
		if err != nil {
			writeErr(w, 502, err)
			return
		}
		writeJSON(w, 200, map[string]any{"repos": repos})
	case action == "try" && r.Method == http.MethodPost:
		s.tryRepo(w, r, at, l)
	default:
		writeErr(w, 404, fmt.Errorf("no route for %s %s", r.Method, r.URL.Path))
	}
}

func (s *Server) tryRepo(w http.ResponseWriter, r *http.Request, at signin.Server, l signin.Login) {
	var req struct {
		Repo string `json:"repo"`
	}
	if !decode(w, r, &req) {
		return
	}
	address, err := bucket.CloneURL(req.Repo)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	token := ""
	// Only at its own server is the login shown, and never in the clear.
	if h, _ := gitid.RemoteHost(address); at.Host != "" && settings.HostKey(h) == settings.HostKey(at.Host) {
		if !strings.HasPrefix(address, "https://") && !settings.Loopback(h) {
			writeErr(w, 400, fmt.Errorf("%s is not encrypted, so the login is not sent there. Use its https:// address", address))
			return
		}
		token = l.Token
	}
	a, err := signin.Try(r.Context(), address, gitid.Username(at.Kind), token)
	if err != nil {
		writeErr(w, 502, err)
		return
	}
	writeJSON(w, 200, a)
}

func (s *Server) startSignIn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind     string `json:"kind"`
		Host     string `json:"host"`
		Token    string `json:"token"`
		ClientID string `json:"client_id"`
		// Companion is the companion's git identity to use.
		Companion string `json:"companion"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&req); err != nil {
		writeErr(w, 400, errors.New("not understood")) // the body holds a token
		return
	}
	if err := (settings.GitIdentity{ID: "x", Kind: req.Kind, Host: req.Host}).Validate(); err != nil {
		writeErr(w, 400, err)
		return
	}
	at := signin.Server{Kind: req.Kind, Host: settings.HostKey(req.Host)}
	var f *signin.Flow
	var err error
	if req.Companion != "" {
		f, err = s.fromCompanion(r.Context(), at, req.Companion)
	} else if req.Token != "" {
		var tok string
		if tok, err = gitid.CleanToken(req.Token); err == nil {
			f, err = signin.WithToken(r.Context(), at, tok)
		}
	} else {
		f, err = signin.Start(r.Context(), at, strings.TrimSpace(req.ClientID))
	}
	var missing *signin.Missing
	var app *signin.NeedsApp
	switch {
	case errors.As(err, &missing):
		writeJSON(w, 409, map[string]any{"error": err.Error(), "missing": missing})
		return
	case errors.As(err, &app):
		writeJSON(w, 409, map[string]any{"error": err.Error(), "needsApp": app})
		return
	case err != nil:
		writeErr(w, 400, err)
		return
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		f.Cancel()
		writeErr(w, 500, err)
		return
	}
	id := hex.EncodeToString(b)
	e := &flow{Flow: f, since: time.Now(), from: req.Companion}
	s.buckets.mu.Lock()
	s.buckets.flows[id] = e
	s.buckets.mu.Unlock()
	writeJSON(w, 201, s.signinView(id, e))
}

// fromCompanion is a sign-in with what the companion gave for its identity id.
func (s *Server) fromCompanion(ctx context.Context, at signin.Server, id string) (*signin.Flow, error) {
	g, ok := s.companionIdentity(id)
	if !ok || (at != signin.Server{Kind: g.Kind, Host: g.Host}) {
		return nil, fmt.Errorf("the companion gives no login %q for %s", id, at.Host)
	}
	token, err := gitid.Token(s.cfg.StateDir, id)
	if err != nil {
		return nil, fmt.Errorf("the companion gives no login for %s now", at.Host)
	}
	a, err := at.Who(ctx, token, false)
	if errors.Is(err, signin.ErrRefused) {
		return nil, err
	}
	if a.Login == "" { // a login of an app is nobody's account
		a.Login = g.Label
	}
	if a.Login == "" {
		a.Login = g.ID
	}
	if g.Name != "" && g.Email != "" {
		a.Name, a.Email = g.Name, g.Email
	}
	return signin.Handed(at, token, a), nil
}

// takeLogin is the login of a finished sign-in for the identity id, which
// learns from it how it was made. The sign-in is this caller's then: two
// buckets with one login would end each other's at the first renewal. back
// returns it when nothing came of it.
func (s *Server) takeLogin(from string, id *bucket.Identity) (l signin.Login, back func(), err error) {
	s.buckets.mu.Lock()
	defer s.buckets.mu.Unlock()
	f := s.buckets.flows[from]
	if f == nil {
		return l, nil, errors.New("this sign-in is over; start again")
	}
	l, done := f.Login()
	if !done {
		return l, nil, errors.New("the sign-in is not done")
	}
	if f.Server.Kind != id.Kind || f.Server.Host != settings.HostKey(id.Host) {
		return l, nil, fmt.Errorf("the sign-in was at %s, not at %s", f.Server.Host, id.Host)
	}
	delete(s.buckets.flows, from)
	back = func() {
		s.buckets.mu.Lock()
		defer s.buckets.mu.Unlock()
		s.buckets.flows[from] = f
	}
	id.SignIn, id.ClientID, id.From = bucket.SignInToken, "", ""
	if f.from != "" {
		id.SignIn, id.From = bucket.SignInCompanion, f.from
	}
	if l.OAuth {
		id.SignIn, id.ClientID = bucket.SignInBrowser, l.ClientID
	}
	return l, back, nil
}

// ---------------------------------------------------------------- a bucket's logins

// handleLogins: /api/buckets/<id>/logins/<login>. PUT {"signin", "identity"}
// takes over a sign-in, for a new login or in place of the old one; DELETE
// removes the login. POST …/check asks the server; …/repos and …/try as for a
// sign-in.
func (s *Server) handleLogins(w http.ResponseWriter, r *http.Request, bucketID, rest string) {
	b, err := s.buckets.m.Get(bucketID)
	if err != nil || bucketID == bucket.Default {
		writeErr(w, 404, fmt.Errorf("no bucket %q with logins", bucketID))
		return
	}
	name, action, _ := strings.Cut(rest, "/")
	at := slices.IndexFunc(b.Git.Identities, func(i bucket.Identity) bool { return i.ID == name })
	switch {
	case action == "" && r.Method == http.MethodPut:
		s.putLogin(w, r, b, name, at)
		return
	case at < 0:
		writeErr(w, 404, fmt.Errorf("the bucket %s has no login %q", b.ID, name))
		return
	}
	id := b.Git.Identities[at]
	switch {
	case action == "" && r.Method == http.MethodDelete:
		l, _ := s.buckets.keep.Login(b.ID, id.ID)
		b.Git.Identities = slices.Delete(slices.Clone(b.Git.Identities), at, at+1)
		if b.Git.Default == id.ID {
			b.Git.Default = ""
		}
		// The settings first: a login without its identity is used nowhere.
		saved, err := s.saveBucket(b)
		if saved {
			err = errors.Join(err, s.buckets.keep.Set(b.ID, id.ID, signin.Login{}))
		}
		if err != nil {
			writeErr(w, saveCode(saved), err)
			return
		}
		s.endLogin(serverOf(id), l)
		v, _ := s.findBucket(b.ID)
		writeJSON(w, 200, v)
	case action == "check" && r.Method == http.MethodPost:
		if _, err := s.buckets.keep.Check(r.Context(), b.ID, id.ID, serverOf(id)); err != nil && !errors.Is(err, signin.ErrRefused) {
			writeErr(w, 502, err)
			return
		}
		writeJSON(w, 200, s.loginViews(b)[id.ID])
	default:
		l, _, err := s.buckets.keep.Fresh(r.Context(), b.ID, id.ID, serverOf(id))
		if err != nil {
			writeErr(w, 409, fmt.Errorf("the login %s: %w", id.ID, err))
			return
		}
		s.useLogin(w, r, action, serverOf(id), l)
	}
}

// endLogin ends a login at its server, as far as that lets us.
func (s *Server) endLogin(at signin.Server, l signin.Login) {
	if l.Token == "" {
		return
	}
	s.buckets.ending.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := at.Revoke(ctx, l); err != nil {
			log.Printf("ending a login at %s: %v", at.Host, err)
		}
	})
}

func (s *Server) putLogin(w http.ResponseWriter, r *http.Request, b bucket.Bucket, name string, at int) {
	var req struct {
		Signin   string           `json:"signin"`
		Identity *bucket.Identity `json:"identity"`
	}
	if !decode(w, r, &req) {
		return
	}
	var id bucket.Identity
	switch {
	case at >= 0:
		id = b.Git.Identities[at]
		if n := req.Identity; n != nil { // who it commits as may change with it
			id.Name, id.Email, id.Label = n.Name, n.Email, n.Label
		}
	case req.Identity == nil:
		writeErr(w, 404, fmt.Errorf("the bucket %s has no login %q", b.ID, name))
		return
	default:
		id = *req.Identity
	}
	id.ID = name
	l, back, err := s.takeLogin(req.Signin, &id)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	taken := false
	defer func() {
		if !taken {
			back()
		}
	}()
	old, _ := s.buckets.keep.Login(b.ID, name)
	b.Git.Identities = slices.Clone(b.Git.Identities)
	if at >= 0 {
		b.Git.Identities[at] = id
	} else {
		b.Git.Identities = append(b.Git.Identities, id)
	}
	if err := b.Validate(); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.buckets.keep.Set(b.ID, name, l); err != nil {
		writeErr(w, 500, err)
		return
	}
	saved, err := s.saveBucket(b)
	if !saved { // as it was
		_ = s.buckets.keep.Set(b.ID, name, old)
		writeErr(w, saveCode(saved), err)
		return
	}
	taken = true
	if old.Token != l.Token {
		s.endLogin(serverOf(id), old)
	}
	log.Printf("bucket %s: signed in at %s as %s", b.ID, id.Host, l.Account)
	if err != nil {
		writeErr(w, saveCode(saved), err)
		return
	}
	v, _ := s.findBucket(b.ID)
	writeJSON(w, 200, v)
}

// ---------------------------------------------------------------- places

// handlePlaces: GET /api/places says where a bucket can run on this computer,
// and what is missing for it.
func (s *Server) handlePlaces(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, fmt.Errorf("method not allowed"))
		return
	}
	type place struct {
		ID       string        `json:"id"`
		Isolated bool          `json:"isolated"`
		Ready    bool          `json:"ready"`
		Needs    []bucket.Need `json:"needs,omitempty"`
	}
	out := []place{}
	for _, id := range []string{bucket.Sbx, bucket.Here} {
		p := place{ID: id, Isolated: bucket.Bucket{RunsIn: id}.Walled()}
		err := s.buckets.m.Check(r.Context(), id)
		var needs bucket.Needs
		switch {
		case err == nil:
			p.Ready = true
		case errors.As(err, &needs):
			p.Needs = needs
		default:
			p.Needs = []bucket.Need{{Text: err.Error()}}
		}
		out = append(out, p)
	}
	writeJSON(w, 200, map[string]any{"places": out, "runsHere": s.buckets.m.Owner()})
}

// freeID is an id for a new bucket of that name, "" when the name is blank.
// A name nothing of which can be an id, "日本語", gets "bucket", "bucket-2", …
func (s *Server) freeID(title string) string {
	if strings.TrimSpace(title) == "" {
		return ""
	}
	base := cmp.Or(bucket.IDFor(title), "bucket")
	id := base
	taken := s.buckets.m.Others()
	for n := 2; id == bucket.Default || slices.Contains(taken, id); n++ {
		id = strings.TrimSuffix(base[:min(len(base), 21)], "-") + "-" + strconv.Itoa(n)
	}
	return id
}
