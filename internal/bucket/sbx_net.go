package bucket

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/Icewater1337/fride/internal/settings"
)

// everyBucket are the hosts any bucket in a sandbox may reach: the agents'
// own services, and the public registries builds download from. Everything
// else is the bucket's to name (Bucket.Network). The package servers of Debian
// and Ubuntu are asked without encryption, as apt is set up there: it checks
// their signatures itself.
var everyBucket = []string{
	"api.anthropic.com", "platform.claude.com",
	"api.openai.com", "auth.openai.com", "chatgpt.com",
	"proxy.golang.org", "sum.golang.org", "storage.googleapis.com",
	"registry.npmjs.org", "pypi.org", "files.pythonhosted.org",
	"index.crates.io", "static.crates.io", "static.rust-lang.org",
	"deb.debian.org", "deb.debian.org:80", "security.debian.org", "security.debian.org:80",
	"archive.ubuntu.com", "archive.ubuntu.com:80", "security.ubuntu.com", "security.ubuntu.com:80",
	"ports.ubuntu.com", "ports.ubuntu.com:80", // Ubuntu on ARM
	"registry-1.docker.io", "auth.docker.io", "index.docker.io",
	"production.cloudflare.docker.com", "production.cloudfront.docker.com", // where Docker Hub sends downloads: one or the other
	"dl-cdn.alpinelinux.org", "cdn.alpinelinux.org", // packages for the many images built on Alpine
}

// gitHubHosts are what git, gh and downloads of github.com need.
var gitHubHosts = []string{
	"github.com", "api.github.com", "uploads.github.com", "codeload.github.com",
	"objects.githubusercontent.com", "raw.githubusercontent.com", "release-assets.githubusercontent.com",
}

// ownHosts are the hosts a bucket names itself: of its secrets, git logins and
// repositories, and its network list.
func ownHosts(b Bucket, secrets ...Secret) []string {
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
	for _, s := range secrets {
		for _, h := range s.SecretHosts() {
			add(h)
		}
	}
	return append(out, b.Network...)
}

// newHosts refuses a host that b, but not old, asks for and never could reach.
// The start would refuse it too, but by then the bucket is made. What old had
// is left alone: an address can become this computer's later, and that must
// not keep the rest of the settings from being changed.
func newHosts(b, old Bucket) error {
	if !b.Walled() {
		return nil
	}
	had := ownHosts(old)
	for _, h := range ownHosts(b) {
		if slices.Contains(had, h) {
			continue
		}
		if _, err := hostRule(h); err != nil {
			return err
		}
	}
	return nil
}

// hostRule is the rule for a host that is not this computer.
func hostRule(h string) (string, error) {
	if thisComputer(h) {
		return "", fmt.Errorf("%s is this computer; a bucket in a virtual machine never reaches it", h)
	}
	return NetworkRule(h)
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
// itself asked for that host, that is an error. The rules are right with an
// error too: they are then those that may stay.
func rulesFor(b Bucket, secrets []Secret, everyone sbxSecrets, allow map[string]string) (rules, left []string, err error) {
	var taken []string
	var errs []error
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
		r, err := hostRule(h)
		if err == nil {
			rules = append(rules, r)
		}
		return err
	}
	for _, h := range ownHosts(b, secrets...) {
		if isTaken(h) {
			errs = append(errs, Needs{{Text: fmt.Sprintf("Docker Sandboxes holds a login for %s that all sandboxes use; this bucket would act with it. Remove it, or give it to the sandbox it is for (--sandbox)", h),
				Command: "sbx secret ls -g"}})
			continue
		}
		if err := add(h); err != nil {
			errs = append(errs, err)
		}
	}
	for _, h := range everyBucket {
		if isTaken(h) {
			left = append(left, h)
			continue
		}
		if err := add(h); err != nil {
			errs = append(errs, err)
		}
	}
	slices.Sort(rules)
	if len(errs) > 0 {
		err = errs[0] // one is enough to act on
	}
	return slices.Compact(rules), left, err
}

// ruleChanges is what to add to and take from a sandbox's own rules so that
// it may reach what want says and nothing else. Denials are left: they only
// ever narrow. fixed is what rules allow that cannot be removed: they come
// with the kit of Docker's that a sandbox is made of.
func ruleChanges(have []sbxRule, sandbox string, want []string) (add, drop, fixed []string) {
	got := map[string]bool{}
	for _, r := range have {
		if r.Scope != "sandbox:"+sandbox || !r.opens() {
			continue
		}
		if !r.Editable {
			fixed = append(fixed, r.Resources...)
			continue
		}
		if r.Type == "network" && len(r.Resources) == 1 && slices.Contains(want, r.Resources[0]) && !got[r.Resources[0]] {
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
	return add, drop, fixed
}

// closeNetwork takes from the sandbox's rules what the bucket may not reach
// (any more), also when something else is wrong. open then adds what is new.
func (p *SbxPlace) closeNetwork(ctx context.Context, sandbox string, b Bucket, secrets []Secret) (open func() error, left []string, err error) {
	out, err := p.run(ctx, nil, "secret", "ls", "-g", "--json")
	if err != nil {
		return nil, nil, err
	}
	everyone, ok := sbxSecretNames(out)
	if !ok {
		return nil, nil, errUnreadable("secret ls")
	}
	want, left, err := rulesFor(b, secrets, everyone, p.allow)
	errs := []error{err}
	if out, err = p.run(ctx, nil, "policy", "ls", "--json"); err != nil {
		return nil, nil, err
	}
	have, ok := sbxRules(out)
	if !ok {
		return nil, nil, errUnreadable("policy ls")
	}
	add, drop, fixed := ruleChanges(have, sandbox, want)
	for _, id := range drop {
		if _, err := p.run(ctx, nil, "policy", "rm", "network", "--sandbox", sandbox, "--id", id, "--force"); err != nil {
			errs = append(errs, err)
		}
	}
	for _, h := range fixed {
		name, _, _ := strings.Cut(h, ":")
		if strings.Trim(name, "*.") == "" || ownAddress(strings.TrimLeft(name, "*.")) || thisComputer(h) {
			errs = append(errs, fmt.Errorf("Docker's own rules let this sandbox reach %s, and they cannot be removed", h))
		}
	}
	return func() error {
		if len(add) == 0 {
			return nil
		}
		_, err := p.run(ctx, nil, "policy", "allow", "network", "--sandbox", sandbox, strings.Join(add, ","))
		return err
	}, left, errors.Join(errs...)
}

// placeholderPrefix marks what stands for a token in a bucket.
const placeholderPrefix = "fride-guarded-"

// guard is something whose value stays outside of the sandbox.
type guard struct {
	id    string   // what the command Token calls it: an identity, or a secret's TokenID
	label string   // for errors
	hosts []string // sorted
}

// guards are what a bucket has of these.
func guards(h Hello) (out []guard) {
	for _, id := range h.Bucket.Git.Identities {
		if h.Tokens[id.ID] != "" {
			out = append(out, guard{id: id.ID, label: "the login " + id.ID, hosts: loginHosts(id.Host)})
		}
	}
	for _, s := range h.Secrets {
		if hosts := s.Guarded(h.Bucket); len(hosts) > 0 {
			out = append(out, guard{id: s.TokenID(), label: s.Label(), hosts: hosts})
		}
	}
	return out
}

// takeGuarded takes from the sandbox what the bucket does not have (any more).
// give then gives it the bucket's, without the values: inside, there is a
// placeholder, and sbx puts the real value into the requests to its hosts on
// their way out. It asks the command Token for the real one each time, so a
// renewed token needs nothing here.
func (p *SbxPlace) takeGuarded(ctx context.Context, sandbox string, b Bucket, have []guard) (give func() error, err error) {
	out, err := p.run(ctx, nil, "secret", "ls", "--sandbox", sandbox, "--json")
	if err != nil {
		return nil, err
	}
	is, ok := sbxSecretNames(out)
	if !ok {
		return nil, errUnreadable("secret ls")
	}
	hosts := map[string][]string{} // by placeholder
	for _, g := range have {
		hosts[placeholder(sandbox, g.id)] = g.hosts
	}
	var errs []error
	for _, c := range is.Custom {
		if !strings.HasPrefix(c.Placeholder, placeholderPrefix) || slices.Equal(slices.Sorted(slices.Values(c.Targets)), hosts[c.Placeholder]) {
			continue
		}
		if _, err := p.run(ctx, nil, "secret", "rm", "--placeholder", c.Placeholder, "--sandbox", sandbox, "-f"); err != nil {
			errs = append(errs, err)
		}
	}
	return func() error {
		for _, g := range have {
			args := []string{"secret", "set-custom", "--sandbox", sandbox}
			for _, h := range g.hosts {
				args = append(args, "--host", h)
			}
			if _, err := p.run(ctx, nil, append(args, "--placeholder", placeholder(sandbox, g.id), "--command", p.Token(b.ID, g.id, sandbox))...); err != nil {
				return fmt.Errorf("%s: %w", g.label, err)
			}
		}
		return nil
	}, errors.Join(errs...)
}

// placeholder is what stands for a guarded value in a sandbox. It is always
// the same, so that what wrote it down inside goes on working after a restart.
// It needs no secrecy: it means something only in requests of that sandbox,
// whose workspaces share the login anyway.
func placeholder(sandbox, id string) string {
	sum := sha256.Sum256([]byte(sandbox + "/" + id))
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
