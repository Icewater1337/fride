package gitid

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/Icewater1337/fride/internal/atomicfile"
	"github.com/Icewater1337/fride/internal/settings"
)

// A direct GitLab sign-in's token lasts two hours and is renewed by whoever
// holds the login (settings.GitIdentity.OAuth), so glab gets it the way gh
// does: a config folder of the identity's own, rewritten with each new token.
// It also has to be told what kind of token it is, since GitLab takes these as
// Bearer only.

// GlabConfigDir is the glab config folder of identity id, beside its token.
func GlabConfigDir(stateDir, id string) (string, error) {
	if !settings.ValidGitID(id) {
		return "", errors.New("not a git identity id: " + id)
	}
	return filepath.Join(stateDir, "secrets", "glab", id), nil
}

// glabConfig is glab's config.yml with the login. The refresh token is not in
// it, and must not be missing either: glab would look for one in the keychain,
// where the user's own may be. The date keeps glab from trying to renew.
func glabConfig(host, token string) string {
	proto := "https"
	if settings.Loopback(host) {
		proto = "http"
	}
	return "git_protocol: https\n" +
		"check_update: false\n" +
		"host: " + yamlQuote(host) + "\n" +
		"hosts:\n" +
		"    " + yamlQuote(host) + ":\n" +
		"        token: " + yamlQuote(token) + "\n" +
		"        is_oauth2: \"true\"\n" +
		"        oauth2_refresh_token: held-by-fride\n" +
		"        oauth2_expiry_date: \"2100-01-01T00:00:00Z\"\n" +
		"        api_host: " + yamlQuote(host) + "\n" +
		"        api_protocol: " + proto + "\n" +
		"        git_protocol: https\n"
}

// yamlQuote is a single quoted scalar. Hosts and tokens hold no line breaks.
func yamlQuote(s string) string {
	out := "'"
	for _, r := range s {
		if r == '\'' {
			out += "'"
		}
		out += string(r)
	}
	return out + "'"
}

func writeGlab(stateDir string, g settings.GitIdentity, token string) error {
	dir, err := GlabConfigDir(stateDir, g.ID)
	if err != nil {
		return err
	}
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	return atomicfile.Write(filepath.Join(dir, "config.yml"), []byte(glabConfig(settings.HostKey(g.Host), token)), 0o600)
}

func removeGlab(stateDir, id string) error {
	dir, err := GlabConfigDir(stateDir, id)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}
