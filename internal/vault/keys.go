package vault

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// KeyStore is where the key of a vault is kept. id is the key's (idOf), "" while
// the vault has none: it names the entry, so that a FrIDE folder that is moved
// finds its key again.
type KeyStore interface {
	// Load is the key, ErrNone when there is none yet.
	Load(id string) ([]byte, error)
	// Store keeps a new key. It never replaces another.
	Store(id string, key []byte) error
	// Where names the place in a message.
	Where(id string) string
}

// KeyFileEnv names a file to keep the key in instead of the keychain.
const KeyFileEnv = "FRIDE_KEY_FILE"

// DefaultKeys is where this computer keeps the key for the buckets in dir: the
// file FRIDE_KEY_FILE names, else on a Mac the login keychain, else a file
// beside the buckets.
func DefaultKeys(dir string) KeyStore {
	if f := os.Getenv(KeyFileEnv); f != "" {
		return KeyFile(f)
	}
	if runtime.GOOS == "darwin" {
		return Keychain{}
	}
	return KeyFile(filepath.Join(dir, ".key"))
}

// KeyFile keeps the key in a file that only its owner can read. It protects
// from other users and from a copy of single buckets' folders, not from
// whoever can read all your files.
type KeyFile string

// Load reads the file.
func (f KeyFile) Load(string) ([]byte, error) {
	b, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNone
	}
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(strings.TrimSpace(string(b)))
}

// Store writes the file, whole or not at all.
func (f KeyFile) Store(_ string, key []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(string(f)), ".key-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(hex.EncodeToString(key) + "\n")
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	// Unlike a rename this fails when another process was quicker, whose key
	// may be in use already.
	return os.Link(tmp.Name(), string(f))
}

// Where is the file's path.
func (f KeyFile) Where(string) string { return string(f) }

// Keychain keeps the key in the Mac's login keychain.
type Keychain struct {
	// File is another keychain, "" for the login one.
	File string
}

const keychainService = "fride.buckets"

// Where names the entry.
func (k Keychain) Where(id string) string {
	return fmt.Sprintf("the keychain (%s, account %s)", keychainService, id)
}

func (k Keychain) args(verb, id string, more ...string) []string {
	a := append([]string{verb, "-s", keychainService, "-a", id}, more...)
	if k.File != "" {
		a = append(a, k.File)
	}
	return a
}

// errSecItemNotFound is security's exit status for an entry that is not there.
const errSecItemNotFound = 44

// Load reads the entry.
func (k Keychain) Load(id string) ([]byte, error) {
	if id == "" {
		return nil, ErrNone
	}
	out, err := security(nil, k.args("find-generic-password", id, "-w")...)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == errSecItemNotFound {
		return nil, ErrNone
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", k.Where(id), err)
	}
	return hex.DecodeString(strings.TrimSpace(string(out)))
}

// Store adds the entry. The command goes in on standard input, since what is
// on a command line can be seen by everybody who lists processes.
func (k Keychain) Store(id string, key []byte) error {
	args := k.args("add-generic-password", id, "-l", "FrIDE buckets", "-w", hex.EncodeToString(key))
	for i, a := range args {
		if strings.ContainsAny(a, "\"\\\n") {
			return fmt.Errorf("%q cannot name a keychain entry", a)
		}
		args[i] = `"` + a + `"`
	}
	if _, err := security(strings.NewReader(strings.Join(args, " ")+"\n"), "-i"); err != nil {
		return fmt.Errorf("writing %s: %w", k.Where(id), err)
	}
	// security -i reports success for a command that failed.
	got, err := k.Load(id)
	if err == nil && !bytes.Equal(got, key) {
		err = errors.New("another entry is there")
	}
	return err
}

func security(stdin *strings.Reader, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	return cmd.Output()
}
