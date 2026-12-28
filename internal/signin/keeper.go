package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fride/internal/vault"
)

// Keeper keeps the buckets' logins in the vault and renews those that run
// out. GitLab ends the old login the moment it hands out the next, so exactly
// one keeper may be at work for a FrIDE folder: the front's.
type Keeper struct {
	vault *vault.Vault

	mu    sync.Mutex
	known map[string]*kept
}

// kept is one login as last read or written. It stays in memory so that a
// renewed one is not lost when it cannot be written at once.
type kept struct {
	op     sync.Mutex // one renewal at a time
	mu     sync.Mutex
	login  Login
	have   bool
	loaded bool
	dirty  bool      // not in the vault yet
	tried  time.Time // the last renewal that failed
	note   string    // why
	gone   bool      // the bucket is being deleted: nothing is kept any more
}

// Status is a login without its secrets.
type Status struct {
	Set     bool      `json:"set"`
	OAuth   bool      `json:"oauth,omitempty"`
	Account string    `json:"account,omitempty"`
	Expires time.Time `json:"expires,omitzero"`
	// Renews: FrIDE renews it, so Expires is nothing to worry about.
	Renews  bool   `json:"renews,omitempty"`
	Refused bool   `json:"refused,omitempty"`
	Note    string `json:"note,omitempty"`
}

// NewKeeper keeps logins in v.
func NewKeeper(v *vault.Vault) *Keeper { return &Keeper{vault: v, known: map[string]*kept{}} }

// Vault is where the logins are kept, for what else a bucket has there.
func (k *Keeper) Vault() *vault.Vault { return k.vault }

func (k *Keeper) at(bucket, id string) *kept {
	k.mu.Lock()
	defer k.mu.Unlock()
	key := bucket + "/" + id
	if k.known[key] == nil {
		k.known[key] = &kept{}
	}
	return k.known[key]
}

var errGone = errors.New("the bucket is being deleted")

func (k *Keeper) load(c *kept, bucket, id string) error {
	if c.loaded {
		return nil
	}
	l, err := Read(k.vault, bucket, id)
	if err != nil && !errors.Is(err, vault.ErrNone) {
		return err
	}
	c.login, c.have, c.loaded = l, err == nil, true
	return nil
}

func (k *Keeper) store(c *kept, bucket, id string) error {
	if c.gone {
		return errGone
	}
	b, err := json.Marshal(c.login)
	if err != nil {
		return err
	}
	err = k.vault.Set(bucket, vault.GitToken(id), b)
	c.dirty = err != nil
	return err
}

// Read is a login as the vault holds it, vault.ErrNone when there is none.
func Read(v *vault.Vault, bucket, id string) (Login, error) {
	var l Login
	b, err := v.Get(bucket, vault.GitToken(id))
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(b, &l); err != nil || l.Token == "" {
		return l, fmt.Errorf("the login %s of %s is damaged; sign in again", id, bucket)
	}
	return l, nil
}

// Set keeps a login. An empty one is removed.
func (k *Keeper) Set(bucket, id string, l Login) error {
	c := k.at(bucket, id)
	c.op.Lock()
	defer c.op.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.Token == "" {
		if err := k.vault.Remove(bucket, vault.GitToken(id)); err != nil {
			return err
		}
		c.login, c.have, c.loaded, c.dirty, c.note = Login{}, false, true, false, ""
		return nil
	}
	old, had, loaded := c.login, c.have, c.loaded
	c.login, c.have, c.loaded, c.note, c.tried = l, true, true, "", time.Time{}
	if err := k.store(c, bucket, id); err != nil {
		c.login, c.have, c.loaded, c.dirty = old, had, loaded, false
		return err
	}
	return nil
}

// Take is a bucket's logins of these ids, for a bucket that is about to be
// deleted: they are to be ended at their servers. A renewal that is under way
// is waited for, and nothing is renewed or kept after that, until Forget.
func (k *Keeper) Take(bucket string, ids []string) map[string]Login {
	out := map[string]Login{}
	for _, id := range ids {
		c := k.at(bucket, id)
		c.op.Lock()
		c.mu.Lock()
		if err := k.load(c, bucket, id); err != nil {
			log.Printf("bucket %s: the login %s cannot be read, so it is not ended at its server: %v", bucket, id, err)
		} else if c.have {
			out[id] = c.login
		}
		c.have, c.gone = false, true
		c.mu.Unlock()
		c.op.Unlock()
	}
	return out
}

// Forget drops what is known of a bucket that is deleted.
func (k *Keeper) Forget(bucket string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for key := range k.known {
		if strings.HasPrefix(key, bucket+"/") {
			delete(k.known, key)
		}
	}
}

// Login is a bucket's login, vault.ErrNone when it has none of that name.
func (k *Keeper) Login(bucket, id string) (Login, error) {
	c := k.at(bucket, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := k.load(c, bucket, id); err != nil {
		return Login{}, err
	}
	if !c.have {
		return Login{}, vault.ErrNone
	}
	return c.login, nil
}

// Status says how a login stands. One that cannot be read says why.
func (k *Keeper) Status(bucket, id string) Status {
	c := k.at(bucket, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := k.load(c, bucket, id); err != nil {
		return Status{Note: err.Error()}
	}
	if !c.have {
		return Status{}
	}
	l := c.login
	return Status{Set: true, OAuth: l.OAuth, Account: l.Account, Expires: l.Expires, Renews: l.Refresh != "", Refused: l.Refused, Note: c.note}
}

// due reports whether a login should be renewed: with 20 minutes left, or
// half of its time when that is short.
func (l Login) due() bool {
	if l.Refresh == "" || l.Refused || l.Expires.IsZero() {
		return false
	}
	ahead := 20 * time.Minute
	if !l.Since.IsZero() {
		ahead = min(ahead, l.Expires.Sub(l.Since)/2)
	}
	return time.Until(l.Expires) < ahead
}

// again is how long a renewal that failed waits, for a server that is away.
const again = 30 * time.Second

// Fresh is a login that is good for a while: it is renewed first when it is
// about to run out. renewed says that it is another one than before. A server
// that cannot be reached is no error; the login is then what it was.
func (k *Keeper) Fresh(ctx context.Context, bucket, id string, s Server) (l Login, renewed bool, err error) {
	c := k.at(bucket, id)
	c.op.Lock()
	defer c.op.Unlock()
	if l, err = k.Login(bucket, id); err != nil {
		return l, false, err
	}
	c.mu.Lock()
	if c.dirty {
		if err := k.store(c, bucket, id); err != nil {
			log.Printf("bucket %s: the login %s cannot be kept: %v", bucket, id, err)
		}
	}
	wait := time.Since(c.tried) < again
	c.mu.Unlock()
	if !l.due() || wait {
		return l, false, nil
	}
	// Whoever asked may go away. The server ends the old login all the same,
	// and what it answers is then the only one there is.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	next, err := s.Renew(rctx, l)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case errors.Is(err, ErrRefused):
		c.login.Refused = true
		c.note = "its renewal was refused; sign in again"
		log.Printf("bucket %s: %s refuses to renew the login %s", bucket, s.Host, id)
	case err != nil:
		c.tried, c.note = time.Now(), "it could not be renewed: "+err.Error()
		log.Printf("bucket %s: the login %s could not be renewed: %v", bucket, id, err)
		return l, false, nil
	default:
		c.login, c.note, c.tried = next, "", time.Time{}
		renewed = true
	}
	if err := k.store(c, bucket, id); err != nil {
		log.Printf("bucket %s: the login %s cannot be kept: %v", bucket, id, err)
	}
	return c.login, renewed, nil
}

// Check asks the server whether it still takes a login, and notes the answer.
func (k *Keeper) Check(ctx context.Context, bucket, id string, s Server) (Account, error) {
	l, _, err := k.Fresh(ctx, bucket, id, s)
	if err != nil {
		return Account{}, err
	}
	a, err := s.Who(ctx, l.Token, l.OAuth)
	refused := errors.Is(err, ErrRefused)
	if refused && !l.Refused && l.Refresh != "" && time.Now().After(l.Expires) {
		// It has run out and could not be renewed just now, which is not the
		// server's last word: that one would never be renewed again.
		return a, fmt.Errorf("the login has run out, and %s", k.Status(bucket, id).Note)
	}
	if err != nil && !refused {
		return a, err
	}
	c := k.at(bucket, id)
	c.op.Lock()
	defer c.op.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.have || c.login.Token != l.Token {
		return a, err // renewed or replaced meanwhile
	}
	now := c.login
	now.Refused = refused
	if !refused && !now.OAuth {
		now.Expires, now.Account = a.Expires, a.Login
	}
	if now != c.login {
		c.login = now
		if serr := k.store(c, bucket, id); serr != nil {
			log.Printf("bucket %s: the login %s cannot be kept: %v", bucket, id, serr)
		}
	}
	return a, err
}
