package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/vault"
)

// openBuckets is the buckets of this FrIDE and their secrets.
func openBuckets(cfg *config.Config) (*bucket.Manager, *vault.Vault, error) {
	keep := openVault(cfg.StateDir)
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	m, err := bucket.Open(cfg.StateDir, map[string]bucket.Place{
		bucket.Here: bucket.HerePlace{},
		bucket.Sbx: &bucket.SbxPlace{
			Bin:    os.Getenv("FRIDE_SBX"),
			Engine: bucket.LinuxFride(cfg.StateDir, version),
			Token:  tokenCommand(exe, cfg.StateDir),
		},
	})
	if err != nil {
		return nil, nil, err
	}
	m.Prepare = func(_ context.Context, b bucket.Bucket, h *bucket.Hello) error {
		h.Tokens = map[string]string{}
		for _, id := range b.Git.Identities {
			tok, err := keep.Get(b.ID, vault.GitToken(id.ID))
			switch {
			case err == nil:
				h.Tokens[id.ID] = string(tok)
			case !errors.Is(err, vault.ErrNone):
				return err
			case id.SignIn != "":
				h.Tokens[id.ID] = "" // its login is kept here, and there is none
			}
		}
		return nil
	}
	return m, keep, nil
}

func openVault(stateDir string) *vault.Vault {
	dir := bucket.Dir(stateDir)
	return vault.Open(dir, vault.DefaultKeys(dir))
}

// tokenCommand is the command that prints a login's token, which a sandbox's
// proxy runs whenever it needs it: `fride bucket token --home <dir> <bucket>
// <login>`. So the token itself is in no file and not in the sandboxes' own
// store, and one that was renewed needs no telling.
func tokenCommand(exe, stateDir string) func(bucketID, login string) string {
	return func(bucketID, login string) string {
		pre := ""
		if f := os.Getenv(vault.KeyFileEnv); f != "" {
			pre = "/usr/bin/env " + vault.KeyFileEnv + "=" + shellQuote(f) + " "
		}
		return pre + shellQuote(exe) + " bucket token --home " + shellQuote(stateDir) + " " + bucketID + " " + login
	}
}

func cmdBucket(cfg *config.Config, args []string) {
	usage := errors.New("usage: fride bucket token --home <dir> <bucket> <login>")
	if len(args) == 0 {
		check(usage)
	}
	switch args[0] {
	case "token": // internal: tokenCommand
		home, rest := flagValue(args[1:], "--home")
		if home == "" || len(rest) != 2 || !bucket.ValidID(rest[0]) || !settings.ValidGitID(rest[1]) {
			check(usage)
		}
		tok, err := openVault(home).Get(rest[0], vault.GitToken(rest[1]))
		check(err)
		fmt.Print(string(tok))
	default:
		check(usage)
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
