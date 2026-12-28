// Package signin gets a bucket's git logins (docs/BUCKETS.md): signing in with
// GitHub or GitLab through their own tools, trying an access token, finding out
// whose login it is and what it may do, and renewing the ones that run out.
package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/settings"
)

// Server is a git server a bucket can log in to.
type Server struct {
	Kind string // settings.GitHub, GitLab or Generic
	Host string // with an optional port
}

// Account is whose login it is, as the server says.
type Account struct {
	Login string `json:"login,omitempty"`
	// Name and Email are what the account's commits are usually made as. At
	// GitHub it is the private address unless the account shows another one.
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	// Expires is when the token ends, zero when it does not or the server
	// does not say.
	Expires time.Time `json:"expires,omitzero"`
	// Notes are things worth knowing before using it.
	Notes []string `json:"notes,omitempty"`
}

// Repo is a repository the login can see.
type Repo struct {
	Name string `json:"name"` // owner/name
	URL  string `json:"url"`
	Push bool   `json:"push"`
}

// ErrRefused is a server that does not accept the login (any more).
var ErrRefused = errors.New("the server does not accept this login")

// client follows no redirect: it would carry the token along.
var client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

func (s Server) base() string { return settings.HostURL(s.Host) }

func (s Server) api() string {
	switch {
	case s.Kind == settings.GitHub && settings.HostKey(s.Host) == "github.com":
		return "https://api.github.com"
	case s.Kind == settings.GitHub:
		return s.base() + "/api/v3"
	case s.Kind == settings.GitLab:
		return s.base() + "/api/v4"
	}
	return ""
}

// get reads JSON from the server's API with the login.
func (s Server) get(ctx context.Context, path, token string, oauth bool, into any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.api()+path, nil)
	if err != nil {
		return nil, err
	}
	if s.Kind == settings.GitLab && !oauth {
		req.Header.Set("Private-Token", token)
	} else {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "fride")
	res, err := client.Do(req)
	if err != nil {
		return nil, unreached(s.Host, err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return res.Header, ErrRefused
	case res.StatusCode != http.StatusOK:
		return res.Header, &statusError{s.Host, res.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(into); err != nil {
		return res.Header, fmt.Errorf("%s does not answer like a %s server", s.Host, title(s.Kind))
	}
	return res.Header, nil
}

type statusError struct {
	host string
	code int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s answers %d %s", e.host, e.code, http.StatusText(e.code))
}

// unreached leaves out the address with its query, which http's errors hold.
func unreached(host string, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("%s cannot be reached: %w", host, err)
}

func title(kind string) string {
	switch kind {
	case settings.GitHub:
		return "GitHub"
	case settings.GitLab:
		return "GitLab"
	}
	return "git"
}

// Who asks the server whose login this is. For a server that is neither GitHub
// nor GitLab there is nothing to ask.
func (s Server) Who(ctx context.Context, token string, oauth bool) (Account, error) {
	switch s.Kind {
	case settings.GitHub:
		return s.whoGitHub(ctx, token, oauth)
	case settings.GitLab:
		return s.whoGitLab(ctx, token, oauth)
	}
	return Account{}, nil
}

func (s Server) whoGitHub(ctx context.Context, token string, oauth bool) (Account, error) {
	var u struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	h, err := s.get(ctx, "/user", token, oauth, &u)
	if err != nil {
		return Account{}, err
	}
	if u.Login == "" {
		return Account{}, fmt.Errorf("%s does not answer like a GitHub server", s.Host)
	}
	a := Account{Login: u.Login, Name: or(u.Name, u.Login), Email: u.Email}
	if settings.HostKey(s.Host) == "github.com" {
		// Not the public address, which may be another job's: the account's
		// own noreply one always counts as its commits.
		a.Email = strconv.FormatInt(u.ID, 10) + "+" + u.Login + "@users.noreply.github.com"
	}
	for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(layout, h.Get("GitHub-Authentication-Token-Expiration")); err == nil {
			a.Expires = t.UTC()
			break
		}
	}
	// Only classic and direct logins have scopes; a fine-grained token's rights
	// show when it is used.
	if have, ok := h["X-Oauth-Scopes"]; ok && strings.Join(have, "") != "" {
		scopes := split(strings.Join(have, ","))
		if !slices.Contains(scopes, "repo") {
			a.Notes = append(a.Notes, "The token has no scope “repo”: it reaches public repositories at most.")
		}
		if !slices.Contains(scopes, "workflow") {
			a.Notes = append(a.Notes, "Without the scope “workflow” GitHub refuses pushes that change a GitHub Actions workflow.")
		}
	}
	return a, nil
}

func (s Server) whoGitLab(ctx context.Context, token string, oauth bool) (Account, error) {
	var u struct {
		Username    string `json:"username"`
		Name        string `json:"name"`
		Email       string `json:"email"`
		CommitEmail string `json:"commit_email"`
	}
	if _, err := s.get(ctx, "/user", token, oauth, &u); err != nil {
		var st *statusError
		if errors.As(err, &st) && st.code == http.StatusForbidden {
			// A token with write_repository alone works for git.
			return Account{Notes: []string{"The token has no scope “api”: it can push, but not say whose it is, and open no merge requests."}}, nil
		}
		return Account{}, err
	}
	if u.Username == "" {
		return Account{}, fmt.Errorf("%s does not answer like a GitLab server", s.Host)
	}
	a := Account{Login: u.Username, Name: or(u.Name, u.Username), Email: or(u.CommitEmail, u.Email)}
	if oauth {
		return a, nil
	}
	var t struct {
		Scopes  []string `json:"scopes"`
		Expires string   `json:"expires_at"`
	}
	if _, err := s.get(ctx, "/personal_access_tokens/self", token, oauth, &t); err == nil {
		if d, err := time.Parse(time.DateOnly, t.Expires); err == nil {
			a.Expires = d
		}
		if !slices.Contains(t.Scopes, "api") {
			a.Notes = append(a.Notes, "The token has no scope “api”: agents cannot open merge requests with it.")
			if !slices.Contains(t.Scopes, "write_repository") {
				a.Notes = append(a.Notes, "It has no scope “write_repository” either, so it cannot push.")
			}
		}
	}
	return a, nil
}

// Repos lists repositories of the login, those worked on last first.
func (s Server) Repos(ctx context.Context, token string, oauth bool) ([]Repo, error) {
	out := []Repo{}
	const pages = 5 // of 100; what is further down can be typed
	for page := 1; page <= pages; page++ {
		q := "?per_page=100&page=" + strconv.Itoa(page)
		n := 0
		switch s.Kind {
		case settings.GitHub:
			type row struct {
				FullName    string `json:"full_name"`
				CloneURL    string `json:"clone_url"`
				Archived    bool   `json:"archived"`
				Permissions struct{ Push bool }
			}
			var rows []row
			var err error
			if strings.HasPrefix(token, "ghs_") { // an app's, which is no user
				var app struct{ Repositories []row }
				_, err = s.get(ctx, "/installation/repositories"+q, token, oauth, &app)
				rows = app.Repositories
			} else {
				_, err = s.get(ctx, "/user/repos"+q+"&sort=pushed", token, oauth, &rows)
			}
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				if !r.Archived {
					out = append(out, Repo{r.FullName, r.CloneURL, r.Permissions.Push})
				}
			}
			n = len(rows)
		case settings.GitLab:
			var rows []struct {
				Path     string `json:"path_with_namespace"`
				URL      string `json:"http_url_to_repo"`
				Archived bool   `json:"archived"`
				Perm     struct {
					Project *struct {
						Level int `json:"access_level"`
					} `json:"project_access"`
					Group *struct {
						Level int `json:"access_level"`
					} `json:"group_access"`
				} `json:"permissions"`
			}
			if _, err := s.get(ctx, "/projects"+q+"&membership=true&order_by=last_activity_at", token, oauth, &rows); err != nil {
				return nil, err
			}
			const developer = 30
			for _, r := range rows {
				if !r.Archived {
					push := r.Perm.Project != nil && r.Perm.Project.Level >= developer || r.Perm.Group != nil && r.Perm.Group.Level >= developer
					out = append(out, Repo{r.Path, r.URL, push})
				}
			}
			n = len(rows)
		}
		if n < 100 {
			break
		}
	}
	return out, nil
}

// Access is what a login may do with a repository.
type Access struct {
	Read bool `json:"read"`
	Push bool `json:"push"`
}

// Try asks a git server what a login may do with the repository at an https
// address, in git's own words: the first request of a fetch and of a push,
// which name the right and change nothing. token "" asks as nobody.
func Try(ctx context.Context, repo, user, token string) (Access, error) {
	u, err := url.Parse(repo)
	if err != nil || u.Host == "" || u.User != nil {
		return Access{}, fmt.Errorf("%q is not the address of a repository", repo)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return Access{}, fmt.Errorf("%s: a bucket reaches repositories over https", repo)
	}
	ask := func(service string) (bool, error) {
		at := *u
		at.Path = strings.TrimSuffix(at.Path, "/") + "/info/refs"
		at.RawQuery = "service=" + service
		for range 3 {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, at.String(), nil)
			if err != nil {
				return false, err
			}
			req.Header.Set("User-Agent", "git/2.0 (fride)") // GitLab answers others with a page
			if token != "" {
				req.SetBasicAuth(user, token)
			}
			res, err := client.Do(req)
			if err != nil {
				return false, unreached(u.Host, err)
			}
			res.Body.Close()
			if to, err := res.Location(); err == nil && res.StatusCode/100 == 3 {
				// "/a/app" leads to "/a/app.git" at GitLab. Only there: the
				// token is for this server.
				if to.Host != at.Host || to.Scheme != at.Scheme {
					return false, fmt.Errorf("%s leads to %s", repo, to.Host)
				}
				at = *to
				continue
			}
			return res.StatusCode == http.StatusOK && strings.Contains(res.Header.Get("Content-Type"), service), nil
		}
		return false, nil
	}
	var a Access
	if a.Read, err = ask("git-upload-pack"); err != nil || !a.Read {
		return a, err
	}
	a.Push, err = ask("git-receive-pack")
	return a, err
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func split(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}
