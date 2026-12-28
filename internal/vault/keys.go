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

	"github.com/Icewater1337/fride/internal/atomicfile"
)

// KeyStore is where the key of a vault is kept.
type KeyStore interface {
	// Load is the key, ErrNone when there is none yet.
	Load() ([]byte, error)
	Store(key []byte) error
	// Where names the place in a message.
	Where() string
}

// KeyFileEnv names a file to keep the key in instead of the keychain.
const KeyFileEnv = "FRIDE_KEY_FILE"

// DefaultKeys is where this computer keeps the key for the buckets in dir: the
// file FRIDE_KEY_FILE names, else on a Mac the login keychain, else a file
// beside the buckets. id tells one FrIDE folder's key from another's.
func DefaultKeys(dir, id string) KeyStore {
	if f := os.Getenv(KeyFileEnv); f != "" {
		return KeyFile(f)
	}
	if runtime.GOOS == "darwin" {
		return Keychain{Account: id}
	}
	return KeyFile(filepath.Join(dir, ".key"))
}

// KeyFile keeps the key in a file that only its owner can read. It protects
// from other users and from a copy of single buckets' folders, not from
// whoever can read all your files.
type KeyFile string

// Load reads the file.
func (f KeyFile) Load() ([]byte, error) {
	b, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNone
	}
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(strings.TrimSpace(string(b)))
}

// Store writes the file.
func (f KeyFile) Store(key []byte) error {
	return atomicfile.Write(string(f), []byte(hex.EncodeToString(key)+"\n"), 0o600)
}

// Where is the file's path.
func (f KeyFile) Where() string { return string(f) }

// Keychain keeps the key in the Mac's login keychain.
type Keychain struct {
	Account string
	// File is another keychain, "" for the login one.
	File string
}

const keychainService = "fride.buckets"

// Where names the entry.
func (k Keychain) Where() string {
	return fmt.Sprintf("the keychain (%s, account %s)", keychainService, k.Account)
}

func (k Keychain) args(verb string, more ...string) []string {
	a := append([]string{verb, "-s", keychainService, "-a", k.Account}, more...)
	if k.File != "" {
		a = append(a, k.File)
	}
	return a
}

// errSecItemNotFound is security's exit status for an entry that is not there.
const errSecItemNotFound = 44

// Load reads the entry.
func (k Keychain) Load() ([]byte, error) {
	out, err := security(nil, k.args("find-generic-password", "-w")...)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == errSecItemNotFound {
		return nil, ErrNone
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", k.Where(), err)
	}
	return hex.DecodeString(strings.TrimSpace(string(out)))
}

// Store adds the entry. The command goes in on standard input, since what is
// on a command line can be seen by everybody who lists processes.
func (k Keychain) Store(key []byte) error {
	args := k.args("add-generic-password", "-l", "FrIDE buckets", "-w", hex.EncodeToString(key))
	for i, a := range args {
		if strings.ContainsAny(a, "\"\\\n") {
			return fmt.Errorf("%q cannot name a keychain entry", a)
		}
		args[i] = `"` + a + `"`
	}
	if _, err := security(strings.NewReader(strings.Join(args, " ")+"\n"), "-i"); err != nil {
		return fmt.Errorf("writing %s: %w", k.Where(), err)
	}
	// security -i reports success for a command that failed.
	got, err := k.Load()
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
