package vault

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func newVault(t *testing.T) (*Vault, string) {
	t.Helper()
	dir := t.TempDir()
	for _, b := range []string{"work", "private"} {
		if err := os.Mkdir(filepath.Join(dir, b), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return Open(dir, KeyFile(filepath.Join(dir, ".key"))), dir
}

func TestSecretsAreKeptEncrypted(t *testing.T) {
	v, dir := newVault(t)
	const secret = "not-a-real-token-0123456789"
	if _, err := v.Get("work", "git/hub"); !errors.Is(err, ErrNone) {
		t.Errorf("before: %v", err)
	}
	if err := v.Set("work", "git/hub", []byte(secret)); err != nil {
		t.Fatal(err)
	}
	again := Open(dir, KeyFile(filepath.Join(dir, ".key")))
	if got, err := again.Get("work", "git/hub"); err != nil || string(got) != secret {
		t.Errorf("read back %q, %v", got, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "work", "vault.json"))
	if err != nil || bytes.Contains(b, []byte(secret)) {
		t.Errorf("vault.json: %v %s", err, b)
	}
	for _, f := range []string{"work/vault.json", ".key", ".key-id"} {
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, fi, err)
		}
	}
	if l, err := again.List("work"); err != nil || len(l) != 1 || l["git/hub"].IsZero() {
		t.Errorf("list: %v %v", l, err)
	}

	// Put into another bucket's folder, or under another name, it is nothing.
	if err := os.WriteFile(filepath.Join(dir, "private", "vault.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := again.Get("private", "git/hub"); err == nil {
		t.Errorf("private reads work's secret: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "work", "vault.json"), bytes.Replace(b, []byte("git/hub"), []byte("env/HUB"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := again.Get("work", "env/HUB"); err == nil {
		t.Errorf("renamed, it is read as %q", got)
	}
	if err := v.Remove("work", "env/HUB"); err != nil {
		t.Fatal(err)
	}
	if l, _ := v.List("work"); len(l) != 0 {
		t.Errorf("after removing: %v", l)
	}
}

// A key that went missing is said. A new one in its place would make all that
// is kept unreadable for good.
func TestAMissingKeyIsNotReplaced(t *testing.T) {
	v, dir := newVault(t)
	if err := v.Set("work", "a", []byte("x")); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, ".key")
	old, _ := os.ReadFile(key)
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	again := Open(dir, KeyFile(key))
	if err := again.Set("work", "b", []byte("y")); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("set without the key: %v", err)
	}
	if _, err := os.Stat(key); err == nil {
		t.Error("a new key was made")
	}
	if err := os.WriteFile(key, bytes.Repeat([]byte("ab"), 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, KeyFile(key)).Get("work", "a"); err == nil || !strings.Contains(err.Error(), "not the one") {
		t.Errorf("with another key: %v", err)
	}
	if err := os.WriteFile(key, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Open(dir, KeyFile(key)).Get("work", "a"); err != nil || string(got) != "x" {
		t.Errorf("with the key back: %q %v", got, err)
	}
}

// The real tool with a keychain made for the test. The login keychain is not
// touched.
func TestKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("a Mac's")
	}
	file := filepath.Join(t.TempDir(), "test.keychain-db")
	if out, err := exec.Command("/usr/bin/security", "create-keychain", "-p", "test", file).CombinedOutput(); err != nil {
		t.Skipf("no keychain can be made here: %v %s", err, out)
	}
	defer func() { _ = exec.Command("/usr/bin/security", "delete-keychain", file).Run() }()
	k := Keychain{Account: "test", File: file}
	if _, err := k.Load(); !errors.Is(err, ErrNone) {
		t.Fatalf("empty: %v", err)
	}
	key := bytes.Repeat([]byte{7, 0xf0}, 16)
	if err := k.Store(key); err != nil {
		t.Fatal(err)
	}
	if got, err := k.Load(); err != nil || !bytes.Equal(got, key) {
		t.Errorf("read back %x, %v", got, err)
	}
	if err := k.Store(bytes.Repeat([]byte{1}, 32)); err == nil {
		t.Error("another key took the first one's place")
	}
}
