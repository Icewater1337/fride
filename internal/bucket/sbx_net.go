package bucket

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/Icewater1337/fride/internal/settings"
)

// everyBucket are the hosts any bucket in a sandbox may reach: the agents'
// own services, and the public registries builds download from. Everything
// else is the bucket's to name (Bucket.Network).
var everyBucket = []string{
	"api.anthropic.com", "platform.claude.com",
	"api.openai.com", "auth.openai.com", "chatgpt.com",
	"proxy.golang.org", "sum.golang.org", "storage.googleapis.com",
	"registry.npmjs.org", "pypi.org", "files.pythonhosted.org",
	"registry-1.docker.io", "auth.docker.io", "index.docker.io", "production.cloudflare.docker.com",
}

// gitHubHosts are what git, gh and downloads of github.com need.
var gitHubHosts = []string{
	"github.com", "api.github.com", "uploads.github.com", "codeload.github.com",
	"objects.githubusercontent.com", "raw.githubusercontent.com", "release-assets.githubusercontent.com",
}

// ownHosts are the hosts a bucket names itself: of its git logins and
// repositories, and its network list.
func ownHosts(b Bucket) []string {
	var out []string
	add := func(h string) {
		if settings.HostKey(h) == "github.com" {
			out = append(out, gitHubHosts...)
			return
		}
		out = append(out, h)
	}
	for _, id := range b.Git.Identities {
		add(id.Host)
	}
	for _, u := range b.Repos {
		if c, err := CloneURL(u); err == nil {
			if pu, err := url.Parse(c); err == nil {
				if pu.Scheme == "http" && pu.Port() == "" {
					add(pu.Host + ":80")
				} else {
					add(pu.Host)
				}
			}
		}
	}
	return append(out, b.Network...)
}

// serviceHosts are the hosts sbx puts the login of one of its own services
// into requests to.
var serviceHosts = map[string][]string{
	"anthropic":  {"api.anthropic.com", "platform.claude.com"},
	"openai":     {"api.openai.com", "auth.openai.com", "chatgpt.com"},
	"github":     gitHubHosts,
	"google":     {"*.googleapis.com"},
	"mistral":    {"api.mistral.ai"},
	"nebius":     {"*.nebius.com", "*.nebius.ai"},
	"openrouter": {"openrouter.ai"},
	"xai":        {"api.x.ai"},
}

// rulesFor are the network rules of a bucket, host:port and sorted. everyone
// are the logins sbx holds for all sandboxes: it would add them to this
// bucket's requests too, and a bucket never uses a login of this computer. So
// a host one of them covers is left out, and named in left; where the bucket
// itself asked for that host, that is an error.
func rulesFor(b Bucket, everyone sbxSecrets, allow map[string]string) (rules, left []string, err error) {
	var taken []string
	for _, s := range everyone.Services {
		h, ok := serviceHosts[s]
		if !ok {
			return nil, nil, Needs{{Text: fmt.Sprintf("Docker Sandboxes holds a login for all sandboxes that FrIDE does not know (%s), and this bucket could use it", s),
				Command: "sbx secret rm " + s}}
		}
		taken = append(taken, h...)
	}
	for _, c := range everyone.Custom {
		taken = append(taken, c.Targets...)
	}
	isTaken := func(h string) bool {
		return slices.ContainsFunc(taken, func(t string) bool { return covers(t, h) })
	}
	add := func(h string) error {
		if r, ok := allow[h]; ok {
			rules = append(rules, r)
			return nil
		}
		if thisComputer(h) {
			return fmt.Errorf("network: %s is this computer; a bucket never reaches it", h)
		}
		r, err := NetworkRule(h)
		if err == nil {
			rules = append(rules, r)
		}
		return err
	}
	for _, h := range ownHosts(b) {
		if isTaken(h) {
			return nil, nil, Needs{{Text: fmt.Sprintf("Docker Sandboxes holds a login for %s that all sandboxes use; this bucket would act with it. Remove it, or give it to the sandbox it is for (--sandbox)", h),
				Command: "sbx secret ls -g"}}
		}
		if err := add(h); err != nil {
			return nil, nil, err
		}
	}
	for _, h := range everyBucket {
		if isTaken(h) {
			left = append(left, h)
			continue
		}
		if err := add(h); err != nil {
			return nil, nil, err
		}
	}
	slices.Sort(rules)
	return slices.Compact(rules), left, nil
}

// ruleChanges is what to add to and take from a sandbox's own rules so that
// it may reach what want says and nothing else. Denials are left: they only
// ever narrow.
func ruleChanges(have []sbxRule, sandbox string, want []string) (add []string, drop []string) {
	got := map[string]bool{}
	for _, r := range have {
		if r.Scope != "sandbox:"+sandbox || r.Type != "network" || r.Decision != "allow" || !r.Editable {
			continue
		}
		if len(r.Resources) == 1 && slices.Contains(want, r.Resources[0]) && !got[r.Resources[0]] {
			got[r.Resources[0]] = true
			continue
		}
		drop = append(drop, r.ID)
	}
	for _, w := range want {
		if !got[w] {
			add = append(add, w)
		}
	}
	return add, drop
}

// setNetwork makes the sandbox's rules the bucket's. What it may no longer
// reach is closed before anything is opened.
func (p *SbxPlace) setNetwork(ctx context.Context, sandbox string, b Bucket) (left []string, err error) {
	out, err := p.run(ctx, nil, "secret", "ls", "-g", "--json")
	if err != nil {
		return nil, err
	}
	everyone, ok := sbxSecretNames(out)
	if !ok {
		return nil, errUnreadable("secret ls")
	}
	want, left, err := rulesFor(b, everyone, p.allow)
	if err != nil {
		return nil, err
	}
	if out, err = p.run(ctx, nil, "policy", "ls", "--json"); err != nil {
		return nil, err
	}
	have, ok := sbxRules(out)
	if !ok {
		return nil, errUnreadable("policy ls")
	}
	add, drop := ruleChanges(have, sandbox, want)
	for _, id := range drop {
		if _, err := p.run(ctx, nil, "policy", "rm", "network", "--sandbox", sandbox, "--id", id, "--force"); err != nil {
			return nil, err
		}
	}
	if len(add) > 0 {
		if _, err := p.run(ctx, nil, "policy", "allow", "network", "--sandbox", sandbox, strings.Join(add, ",")); err != nil {
			return nil, err
		}
	}
	return left, nil
}

// placeholderPrefix marks what stands for a token in a bucket.
const placeholderPrefix = "fride-guarded-"

// setLogins gives the sandbox the bucket's git logins without their tokens:
// inside, a login's token is a placeholder, and sbx puts the real one into the
// requests to that login's host on their way out. It asks the command Token
// for the real one each time, so a renewed token needs nothing here. It
// returns the placeholders by identity.
func (p *SbxPlace) setLogins(ctx context.Context, sandbox string, b Bucket, tokens map[string]string) (map[string]string, error) {
	out, err := p.run(ctx, nil, "secret", "ls", "--sandbox", sandbox, "--json")
	if err != nil {
		return nil, err
	}
	have, ok := sbxSecretNames(out)
	if !ok {
		return nil, errUnreadable("secret ls")
	}
	stand := map[string]string{}
	keep := map[string]bool{} // by placeholder
	for _, id := range b.Git.Identities {
		if tokens[id.ID] == "" {
			continue
		}
		stand[id.ID] = placeholder(sandbox, id.ID)
		keep[stand[id.ID]] = true
		args := []string{"secret", "set-custom", "--sandbox", sandbox}
		for _, h := range loginHosts(id.Host) {
			args = append(args, "--host", h)
		}
		if _, err := p.run(ctx, nil, append(args, "--placeholder", stand[id.ID], "--command", p.Token(b.ID, id.ID))...); err != nil {
			return nil, fmt.Errorf("the login %s: %w", id.ID, err)
		}
	}
	for _, c := range have.Custom {
		if strings.HasPrefix(c.Placeholder, placeholderPrefix) && !keep[c.Placeholder] {
			if _, err := p.run(ctx, nil, "secret", "rm", "--placeholder", c.Placeholder, "--sandbox", sandbox, "-f"); err != nil {
				return nil, err
			}
		}
	}
	return stand, nil
}

// placeholder is what stands for a login's token in a sandbox. It is always
// the same, so that what wrote it down inside goes on working after a restart.
// It needs no secrecy: it means something only in requests of that sandbox,
// whose workspaces share the login anyway.
func placeholder(sandbox, login string) string {
	sum := sha256.Sum256([]byte(sandbox + "/" + login))
	return placeholderPrefix + hex.EncodeToString(sum[:20])
}

// loginHosts are the hosts a login's token goes to, sorted.
func loginHosts(host string) []string {
	h := settings.HostKey(host)
	if h == "github.com" {
		return []string{"api.github.com", "github.com", "uploads.github.com"}
	}
	name, _, _ := strings.Cut(h, ":")
	return []string{name}
}
