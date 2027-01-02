// Package bucket is the level above workspaces: a bucket owns its
// repositories, workspaces, secrets, logins, orchestrator and network rules
// (docs/BUCKETS.md).
//
// Every bucket but one has an engine: a whole FrIDE of its own, with its own
// FRIDE_HOME, in the place the bucket runs in. The front, the `fride serve`
// whose UI the browser shows, starts the engines and passes requests on to
// them. The one without an engine is Default: the front itself, with the
// folders FrIDE has always used, so an installation without other buckets is
// exactly what it was before buckets existed.
//
// The bucket is the wall, not the workspace: all workspaces of a bucket share
// one place and can read each other. Two buckets never share one.
package bucket

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Icewater1337/fride/internal/settings"
)

// Default is the bucket of the front itself: whatever names no bucket means
// this one. It always exists and is never started or stopped by itself.
const Default = "default"

// Where a bucket runs.
const (
	// Here is on this computer, as you, with no wall: only its own folder and
	// settings. What Default is, and never what a new bucket falls back to.
	Here = "here"
	// Sbx is a virtual machine of Docker Sandboxes.
	Sbx = "sbx"
)

// Colors are the colours a bucket can have in the UI.
var Colors = []string{"blue", "green", "amber", "red", "purple", "teal", "pink", "gray"}

// DefaultIdleStop is after how many idle minutes a bucket is put to sleep
// unless it says otherwise.
const DefaultIdleStop = 30

// The size of a bucket's virtual machine: what it may use at most, not what it
// takes at once.
const (
	DefaultMemoryMB = 8192
	MinMemoryMB     = 2048
)

// Person is who commits are made as.
type Person struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Set reports whether both parts are given.
func (p Person) Set() bool { return p.Name != "" && p.Email != "" }

func (p Person) String() string { return p.Name + " <" + p.Email + ">" }

// Identity is one git login of a bucket: settings.GitIdentity, and how its
// token is got.
type Identity struct {
	settings.GitIdentity
	// SignIn is "browser" (signed in with GitHub or GitLab), "token" (an
	// access token typed in) or "companion" (its identity From, handed over
	// and renewed by it). The login itself is never in here.
	SignIn string `json:"sign_in,omitempty"`
	From   string `json:"from,omitempty"`
	// ClientID is the application a browser sign-in at a GitLab server of
	// your own used, which renewing the login needs again.
	ClientID string `json:"client_id,omitempty"`
}

// The ways to sign in.
const (
	SignInBrowser   = "browser"
	SignInToken     = "token"
	SignInCompanion = "companion"
)

// Git is a bucket's git logins.
type Git struct {
	Identities []Identity `json:"identities,omitempty"`
	Default    string     `json:"default,omitempty"`
}

// Bucket is a bucket's settings, bucket.json. It never holds a secret.
type Bucket struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Color  string `json:"color,omitempty"`
	RunsIn string `json:"runs_in,omitempty"`
	// Repos are the URLs of the repositories cloned into the bucket.
	Repos []string `json:"repos,omitempty"`
	// Commit is who the bucket's commits are made as where no identity of a
	// task says otherwise. It is never empty for a bucket with an engine, and
	// never read from this computer's git settings.
	Commit Person `json:"commit,omitzero"`
	Git    Git    `json:"git,omitzero"`
	// Network are the hosts the bucket may reach beside the ones every bucket
	// may and its git logins' own: "host", "*.domain" or "host:port".
	Network []string `json:"network,omitempty"`
	// MemoryMB is the size of its virtual machine, 0 for DefaultMemoryMB.
	MemoryMB int `json:"memory_mb,omitempty"`
	// IdleStopMinutes puts the bucket to sleep after that many idle minutes;
	// nil is DefaultIdleStop, 0 is never.
	IdleStopMinutes *int `json:"idle_stop_minutes,omitempty"`
	// Companion lets the companion hand work to this bucket and follow it
	// (docs/COMPANION.md). Closed unless its owner says otherwise.
	Companion bool      `json:"companion,omitempty"`
	Created   time.Time `json:"created,omitzero"`
}

var (
	idRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	// hostRe is a host, or *. and a domain, with an optional port.
	hostRe     = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*(:[0-9]{1,5})?$`)
	repoNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)
)

// ValidID reports whether id can name a bucket. It also keeps an id safe as a
// folder's and a sandbox's name.
func ValidID(id string) bool { return idRe.MatchString(id) && !strings.HasSuffix(id, "-") }

// IDFor is an id made from a title: "My work" is "my-work". "" when nothing of
// the title can be one.
func IDFor(title string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9' && b.Len() > 0:
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	id := b.String()
	if len(id) > 24 {
		id = id[:24]
	}
	id = strings.Trim(id, "-")
	if !ValidID(id) {
		return ""
	}
	return id
}

// Label is the title, or the id when it has none.
func (b Bucket) Label() string {
	if b.Title != "" {
		return b.Title
	}
	return b.ID
}

// Walled reports whether the bucket runs in a place that keeps it from this
// computer and the other buckets, and does not only sort.
func (b Bucket) Walled() bool { return b.RunsIn != "" && b.RunsIn != Here }

// IdleStop is after how long without use the bucket is put to sleep, 0 for
// never.
func (b Bucket) IdleStop() time.Duration {
	if b.IdleStopMinutes == nil {
		return DefaultIdleStop * time.Minute
	}
	return time.Duration(*b.IdleStopMinutes) * time.Minute
}

// Validate says what is wrong with a bucket's settings, naming the field.
func (b Bucket) Validate() error {
	if !ValidID(b.ID) {
		return fmt.Errorf("id %q: a lowercase letter, then letters, digits and -, up to 24", b.ID)
	}
	if utf8.RuneCountInString(b.Title) > 60 || strings.ContainsFunc(b.Title, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return errors.New("title: one line of up to 60 characters")
	}
	if b.Color != "" && !slices.Contains(Colors, b.Color) {
		return fmt.Errorf("color %q: one of %s", b.Color, strings.Join(Colors, ", "))
	}
	if b.ID == Default {
		return b.validateDefault()
	}
	if b.RunsIn != Here && b.RunsIn != Sbx {
		return fmt.Errorf("runs_in %q: %s or %s", b.RunsIn, Sbx, Here)
	}
	if err := b.Commit.validate(); err != nil {
		return err
	}
	if err := b.Git.validate(); err != nil {
		return err
	}
	names := map[string]string{}
	for _, u := range b.Repos {
		name, err := RepoName(u)
		if err != nil {
			return err
		}
		if other, ok := names[strings.ToLower(name)]; ok {
			return fmt.Errorf("repos: %s and %s would both be the folder %s", other, u, name)
		}
		names[strings.ToLower(name)] = u
	}
	for _, h := range b.Network {
		if _, err := NetworkRule(h); err != nil {
			return err
		}
	}
	if b.MemoryMB != 0 && (b.MemoryMB < MinMemoryMB || b.MemoryMB > 1<<20) {
		return fmt.Errorf("memory_mb %d: at least %d, or 0 for the default", b.MemoryMB, MinMemoryMB)
	}
	if m := b.IdleStopMinutes; m != nil && (*m < 0 || *m > 7*24*60) {
		return fmt.Errorf("idle_stop_minutes %d: 0 for never, up to a week", *m)
	}
	return nil
}

// validateDefault: only how Default looks is kept here. Everything else about
// it is FrIDE's own config.json, so that nothing is kept twice.
func (b Bucket) validateDefault() error {
	if b.RunsIn != "" && b.RunsIn != Here {
		return errors.New("the default bucket runs here")
	}
	if len(b.Repos) > 0 || b.Commit != (Person{}) || len(b.Git.Identities) > 0 || b.Git.Default != "" ||
		len(b.Network) > 0 || b.MemoryMB != 0 || b.IdleStopMinutes != nil || b.Companion {
		return errors.New("only the title and the color of the default bucket are set here; the rest is in config.json")
	}
	return nil
}

func (p Person) validate() error {
	if strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.Email) == "" {
		return errors.New("commit: a name and an email are needed; a bucket never takes them from this computer's git settings")
	}
	return settings.GitIdentity{ID: "x", Kind: settings.Generic, Host: "x", Name: p.Name, Email: p.Email}.Validate()
}

func (g Git) validate() error {
	hosts, ids := map[string]string{}, map[string]bool{}
	for i, id := range g.Identities {
		where := fmt.Sprintf("git.identities[%d]", i)
		if err := id.Validate(); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if ids[id.ID] {
			return fmt.Errorf("%s: id %q is used twice", where, id.ID)
		}
		ids[id.ID] = true
		// One token stands for one host outside the wall, so two logins for a
		// host could not be told apart there.
		host := settings.HostKey(id.Host)
		if other, ok := hosts[host]; ok {
			return fmt.Errorf("%s: %s and %s are both for %s; a bucket has one login per server", where, other, id.ID, host)
		}
		hosts[host] = id.ID
		if !(Person{id.Name, id.Email}).Set() {
			return fmt.Errorf("%s: %s needs a commit name and email", where, id.ID)
		}
		switch id.SignIn {
		case "", SignInToken, SignInBrowser, SignInCompanion:
		default:
			return fmt.Errorf("%s: sign_in %q: %s, %s or %s", where, id.SignIn, SignInBrowser, SignInToken, SignInCompanion)
		}
		if (id.SignIn == SignInCompanion) != (id.From != "") || id.From != "" && !settings.ValidGitID(id.From) {
			return fmt.Errorf("%s: from names the companion's git identity, with sign_in %q and only then", where, SignInCompanion)
		}
		if strings.ContainsFunc(id.ClientID, func(r rune) bool { return r <= ' ' || r > '~' }) || len(id.ClientID) > 200 {
			return fmt.Errorf("%s: client_id is not an application ID", where)
		}
	}
	if g.Default != "" && !ids[g.Default] {
		return fmt.Errorf("git.default: %q is not one of the bucket's logins", g.Default)
	}
	return nil
}

// Identity is the login id of the bucket.
func (b Bucket) Identity(id string) (Identity, bool) {
	for _, g := range b.Git.Identities {
		if g.ID == id {
			return g, true
		}
	}
	return Identity{}, false
}

// CloneURL is a repository's address as a bucket clones it: over https, since
// a bucket's logins are tokens and your SSH keys stay outside. The ssh forms
// (git@host:path, ssh://git@host/path) become https.
func CloneURL(u string) (string, error) {
	u = strings.TrimSpace(u)
	bad := fmt.Errorf("repository %q: an address such as https://github.com/owner/name", u)
	if u == "" || strings.HasPrefix(u, "-") || strings.ContainsFunc(u, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", bad
	}
	if !strings.Contains(u, "://") {
		host, p, ok := strings.Cut(u, ":")
		if !ok || strings.Contains(host, "/") {
			return "", bad
		}
		if _, after, ok := strings.Cut(host, "@"); ok {
			host = after
		}
		u = "https://" + host + "/" + strings.TrimLeft(p, "/")
	}
	pu, err := url.Parse(u)
	if err != nil || pu.Hostname() == "" || strings.Trim(pu.Path, "/") == "" {
		return "", bad
	}
	switch pu.Scheme {
	case "ssh", "git+ssh":
		// The port is ssh's, not the one the server answers https on.
		pu.Scheme, pu.Host, pu.User = "https", pu.Hostname(), nil
	case "https":
	case "http":
		// A server without TLS is a test's or a home network's; a token would
		// go over it in the clear, which the logins refuse on their own.
	default:
		return "", bad
	}
	if pu.User != nil {
		return "", fmt.Errorf("repository %s: leave the user name and password out of the address; the bucket's login is used", pu.Redacted())
	}
	if pu.RawQuery != "" || pu.Fragment != "" {
		return "", bad
	}
	return pu.String(), nil
}

// RepoName is the folder a repository is cloned into: the address's last part
// without .git.
func RepoName(u string) (string, error) {
	c, err := CloneURL(u)
	if err != nil {
		return "", err
	}
	pu, _ := url.Parse(c)
	name := strings.TrimSuffix(path.Base(strings.TrimRight(pu.Path, "/")), ".git")
	if !repoNameRe.MatchString(name) || name == "." || name == ".." {
		return "", fmt.Errorf("repository %q: %q cannot be a folder's name", u, name)
	}
	return name, nil
}

// NetworkRule is a host the bucket may reach with its port: 443 unless it
// names one.
func NetworkRule(host string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(host))
	if !hostRe.MatchString(h) || len(h) > 253 {
		return "", fmt.Errorf("network: %q is not a host such as registry.example.com, *.example.com or git.example.com:8443", host)
	}
	name, port, ok := strings.Cut(h, ":")
	if ownAddress(name) {
		return "", fmt.Errorf("%s is this computer; a bucket in a virtual machine never reaches it", host)
	}
	if !ok {
		return h + ":443", nil
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("network: %q has no port 1 to 65535", host)
	}
	return name + ":" + port, nil
}

var numberRe = regexp.MustCompile(`^(0x[0-9a-f]*|[0-9]+)$`)

// ownAddress reports whether a host names the computer FrIDE runs on: from a
// sandbox that is where the front, the other buckets and everything else you
// run listen.
func ownAddress(name string) bool {
	bare := strings.TrimPrefix(name, "*.")
	for _, own := range []string{"localhost", "docker.internal"} {
		if bare == own || strings.HasSuffix(bare, "."+own) {
			return true
		}
	}
	if bare == "local" || bare == "internal" { // "*.internal" holds host.docker.internal
		return true
	}
	// 127.1, 2130706433 and 127.0x1 are 127.0.0.1 too. A name whose last part
	// is a number is read as an address, so it has to be a whole one.
	if numberRe.MatchString(bare[strings.LastIndexByte(bare, '.')+1:]) {
		ip, err := netip.ParseAddr(bare)
		return err != nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast()
	}
	return false
}

// thisComputer reports whether a host is a name or an address this computer
// has just now, which is not known when settings are written.
func thisComputer(host string) bool {
	name, _, _ := strings.Cut(strings.ToLower(host), ":")
	if own, err := os.Hostname(); err == nil {
		own = strings.ToLower(strings.TrimSuffix(own, "."))
		short, _, _ := strings.Cut(own, ".")
		for _, n := range []string{own, short, short + ".local"} {
			if covers(name, n) {
				return true
			}
		}
	}
	addrs, _ := net.InterfaceAddrs()
	return slices.ContainsFunc(addrs, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.IP.String() == name
	})
}
