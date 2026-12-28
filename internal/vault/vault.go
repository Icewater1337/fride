// Package vault keeps the buckets' secrets on this computer: tokens, keys and
// whatever else a bucket's agents need (docs/BUCKETS.md, "Secrets").
//
// Each value is encrypted on its own and lies in its bucket's folder, outside
// of the place the bucket runs in. The one key for all of them is in the
// computer's keychain, or where there is none in a file only you can read. A
// value is bound to its bucket and its name, so moving one in the files to
// another bucket gives nothing but an error.
package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Icewater1337/fride/internal/atomicfile"
	"golang.org/x/sys/unix"
)

// ErrNone says that there is no value of that name.
var ErrNone = errors.New("no such secret")

// Vault is the secrets of the buckets of one FrIDE folder.
type Vault struct {
	dir  string // the folder of the buckets
	keys KeyStore

	mu  sync.Mutex
	key []byte
}

// Open is the vault of the buckets in dir. Nothing is read yet.
func Open(dir string, keys KeyStore) *Vault { return &Vault{dir: dir, keys: keys} }

// file is what a bucket's vault.json holds.
type file struct {
	Items map[string]item `json:"items"`
}

type item struct {
	Changed time.Time `json:"changed"`
	// Note is what may be shown of the value without the key: what it is and
	// for whom. It is bound to the value, so it cannot be changed alone.
	Note json.RawMessage `json:"note,omitempty"`
	// Sealed is the nonce and the encrypted value.
	Sealed []byte `json:"sealed"`
}

func (v *Vault) path(bucket string) string { return filepath.Join(v.dir, bucket, "vault.json") }

func (v *Vault) load(bucket string) (file, error) {
	f := file{Items: map[string]item{}}
	b, err := os.ReadFile(v.path(bucket))
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s: %w", v.path(bucket), err)
	}
	if f.Items == nil {
		f.Items = map[string]item{}
	}
	return f, nil
}

// lock keeps this process and every other from changing the vaults, or making
// their key, until unlock.
func (v *Vault) lock() (unlock func(), err error) {
	v.mu.Lock()
	f, err := os.OpenFile(filepath.Join(v.dir, ".vault.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		if err = unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
			f.Close()
		}
	}
	if err != nil {
		v.mu.Unlock()
		return nil, err
	}
	return func() { f.Close(); v.mu.Unlock() }, nil // closing ends the lock
}

// Set keeps value under name.
func (v *Vault) Set(bucket, name string, value []byte) error { return v.Put(bucket, name, value, nil) }

// Put keeps value under name, with a note that is readable without the key.
func (v *Vault) Put(bucket, name string, value []byte, note any) error {
	var plain json.RawMessage
	if note != nil {
		b, err := json.Marshal(note)
		if err != nil {
			return err
		}
		plain = b
	}
	unlock, err := v.lock()
	if err != nil {
		return err
	}
	defer unlock()
	// Never the first thing in a bucket's folder: what comes late for one that
	// was deleted would leave something that is no bucket and blocks its name.
	if _, err := os.Stat(filepath.Dir(v.path(bucket))); err != nil {
		return fmt.Errorf("there is no bucket %q to keep a secret for: %w", bucket, err)
	}
	f, err := v.load(bucket)
	if err != nil {
		return err
	}
	box, err := v.box(true)
	if err != nil {
		return err
	}
	nonce := make([]byte, box.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	f.Items[name] = item{Changed: time.Now().UTC().Truncate(time.Second), Note: plain,
		Sealed: box.Seal(nonce, nonce, value, bound(bucket, name, plain))}
	return atomicfile.WriteJSON(v.path(bucket), f, 0o600)
}

// Get is the value kept under name, ErrNone when there is none.
func (v *Vault) Get(bucket, name string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f, err := v.load(bucket)
	if err != nil {
		return nil, err
	}
	it, ok := f.Items[name]
	if !ok {
		return nil, ErrNone
	}
	box, err := v.box(false)
	if err != nil {
		return nil, err
	}
	n := box.NonceSize()
	if len(it.Sealed) < n {
		return nil, fmt.Errorf("the secret %s of %s is damaged; enter it again", name, bucket)
	}
	value, err := box.Open(nil, it.Sealed[:n], it.Sealed[n:], bound(bucket, name, it.Note))
	if err != nil {
		return nil, fmt.Errorf("the secret %s of %s cannot be decrypted; enter it again", name, bucket)
	}
	return value, nil
}

// Remove forgets the value under name. One that is not there is fine.
func (v *Vault) Remove(bucket, name string) error {
	unlock, err := v.lock()
	if err != nil {
		return err
	}
	defer unlock()
	f, err := v.load(bucket)
	if err != nil {
		return err
	}
	if _, ok := f.Items[name]; !ok {
		return nil
	}
	delete(f.Items, name)
	return atomicfile.WriteJSON(v.path(bucket), f, 0o600)
}

// List is the names of a bucket's secrets and when each was last changed. It
// needs no key.
func (v *Vault) List(bucket string) (map[string]time.Time, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f, err := v.load(bucket)
	if err != nil {
		return nil, err
	}
	out := make(map[string]time.Time, len(f.Items))
	for n, it := range f.Items {
		out[n] = it.Changed
	}
	return out, nil
}

// Notes are the notes of a bucket's values, by name. Like List it needs no key.
func (v *Vault) Notes(bucket string) (map[string]json.RawMessage, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f, err := v.load(bucket)
	if err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{}
	for n, it := range f.Items {
		if len(it.Note) > 0 {
			out[n] = it.Note
		}
	}
	return out, nil
}

// bound is what a value is sealed to. The note counts by its content: the file
// is indented, and with it the note.
func bound(bucket, name string, note json.RawMessage) []byte {
	out := []byte("fride\x00" + bucket + "\x00" + name)
	if len(note) > 0 {
		var b bytes.Buffer
		if json.Compact(&b, note) != nil {
			return nil
		}
		out = append(append(out, 0), b.Bytes()...)
	}
	return out
}

// mark is the file that says which key the vaults were written with. Without
// it a key that went missing would be made anew, silently, and nothing kept
// under the old one could ever be read again.
func (v *Vault) mark() string { return filepath.Join(v.dir, ".key-id") }

func idOf(key []byte) string {
	sum := sha256.Sum256(append([]byte("fride key id\x00"), key...))
	return hex.EncodeToString(sum[:8])
}

// box is the cipher with the key of these buckets, which is made with the
// first secret.
func (v *Vault) box(create bool) (cipher.AEAD, error) {
	if v.key == nil {
		b, err := os.ReadFile(v.mark())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		want := string(b)
		key, err := v.keys.Load(want)
		switch {
		case errors.Is(err, ErrNone) && want == "" && create:
			key = make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				return nil, err
			}
			if err := v.keys.Store(idOf(key), key); err != nil {
				return nil, fmt.Errorf("keeping the key for the buckets' secrets: %w", err)
			}
		case errors.Is(err, ErrNone) && want == "":
			return nil, fmt.Errorf("%s is missing, which says what key the buckets' secrets were written with. "+
				"Bring it back, or enter the secrets again", v.mark())
		case errors.Is(err, ErrNone):
			return nil, fmt.Errorf("the key for the buckets' secrets is gone from %s. Without it they cannot be read: "+
				"bring it back, or remove %s and enter the secrets again", v.keys.Where(want), v.mark())
		case err != nil:
			return nil, fmt.Errorf("the key for the buckets' secrets: %w", err)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("what %s holds is not the key for the buckets' secrets", v.keys.Where(want))
		}
		switch id := idOf(key); {
		case want == "":
			if err := atomicfile.Write(v.mark(), []byte(id), 0o600); err != nil {
				return nil, err
			}
		case want != id:
			return nil, fmt.Errorf("the key in %s is not the one the buckets' secrets were written with", v.keys.Where(want))
		}
		v.key = key
	}
	block, err := aes.NewCipher(v.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Secret is the name a secret is kept under, by its key.
func Secret(key string) string { return "secret/" + key }

// GitToken is the name a git login's token is kept under.
func GitToken(login string) string { return "git/" + login }
