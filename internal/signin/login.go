package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/settings"
)

// Login is what is kept of a sign-in, in the vault and nowhere else.
type Login struct {
	Token string `json:"token"`
	// OAuth: from a direct sign-in, not an access token that was typed in.
	OAuth bool `json:"oauth,omitempty"`
	// Refresh and ClientID renew it. GitHub's direct logins do not run out.
	Refresh  string `json:"refresh,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	// Expires is when Token ends, zero when that is not known.
	Expires time.Time `json:"expires,omitzero"`
	// Since is when Token was handed out.
	Since   time.Time `json:"since,omitzero"`
	Account string    `json:"account,omitempty"`
	// Refused is set when the server turned it down; only a new sign-in helps.
	Refused bool `json:"refused,omitempty"`
}

// glabClientID is the application glab signs in with where none is named. It
// comes with GitLab 19.7 and newer, and gitlab.com has it.
const glabClientID = "41d48f9422ebd655dd9cf2947d6979681dfaddc6d0c56f7628f6ada59559af1e"

// Renew trades a login's refresh token for a new pair. The old pair is of no
// use from then on, so whoever calls this has to keep what it returns, and
// nobody else may do it. ErrRefused means that only a new sign-in helps.
func (s Server) Renew(ctx context.Context, l Login) (Login, error) {
	if s.Kind != settings.GitLab || l.Refresh == "" {
		return l, errors.New("this login cannot be renewed")
	}
	var t struct {
		Token   string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Seconds int64  `json:"expires_in"`
		Error   string `json:"error"`
	}
	code, err := s.form(ctx, "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {l.Refresh},
		"client_id": {or(l.ClientID, glabClientID)}}, &t)
	switch {
	case err != nil:
		return l, err
	case t.Error == "invalid_grant" || t.Error == "invalid_client" || t.Error == "unauthorized_client":
		return l, ErrRefused
	case code != http.StatusOK || t.Token == "" || t.Refresh == "":
		return l, &statusError{s.Host, code}
	}
	l.Token, l.Refresh, l.Refused = t.Token, t.Refresh, false
	l.Since, l.Expires = time.Now().UTC(), time.Time{}
	if t.Seconds > 0 {
		l.Expires = l.Since.Add(time.Duration(t.Seconds) * time.Second)
	}
	return l, nil
}

// Revoke ends a direct sign-in at the server, where the server lets its own
// client do that: GitLab does, GitHub does not.
func (s Server) Revoke(ctx context.Context, l Login) error {
	if s.Kind != settings.GitLab || !l.OAuth {
		return nil
	}
	var none json.RawMessage
	for _, t := range []string{l.Refresh, l.Token} {
		if t == "" {
			continue
		}
		if code, err := s.form(ctx, "/oauth/revoke", url.Values{"token": {t}, "client_id": {or(l.ClientID, glabClientID)}}, &none); err != nil {
			return err
		} else if code != http.StatusOK {
			return &statusError{s.Host, code}
		}
	}
	return nil
}

func (s Server) form(ctx context.Context, path string, v url.Values, into any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base()+path, strings.NewReader(v.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "fride")
	res, err := client.Do(req)
	if err != nil {
		return 0, unreached(s.Host, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, unreached(s.Host, err)
	}
	if json.Unmarshal(b, into) != nil && res.StatusCode == http.StatusOK {
		return res.StatusCode, fmt.Errorf("%s does not answer like a %s server", s.Host, title(s.Kind))
	}
	return res.StatusCode, nil
}
