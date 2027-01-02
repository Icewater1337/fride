package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/config"
	"github.com/Icewater1337/fride/internal/settings"
	"github.com/Icewater1337/fride/internal/signin"
	"github.com/Icewater1337/fride/internal/vault"
)

// openBuckets is the buckets of this FrIDE and their logins.
func openBuckets(cfg *config.Config) (*bucket.Manager, *signin.Keeper, error) {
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
	return m, signin.NewKeeper(openVault(cfg.StateDir)), nil
}

func openVault(stateDir string) *vault.Vault {
	dir := bucket.Dir(stateDir)
	return vault.Open(dir, vault.DefaultKeys(dir))
}

// tokenCommand is the command that prints a login's token, which a sandbox's
// proxy runs whenever it needs it: `fride bucket token --home <dir> <bucket>
// <login> <machine>`. So the token itself is in no file and not in the sandboxes'
// own store, and one that was renewed needs no telling. A guarded secret is
// asked for the same way, by its bucket.SecretInfo.TokenID.
func tokenCommand(exe, stateDir string) func(bucketID, login, machine string) string {
	return func(bucketID, login, machine string) string {
		pre := ""
		if f := os.Getenv(vault.KeyFileEnv); f != "" {
			pre = "/usr/bin/env " + vault.KeyFileEnv + "=" + shellQuote(f) + " "
		}
		return pre + shellQuote(exe) + " bucket token --home " + shellQuote(stateDir) + " " + bucketID + " " + shellQuote(login) + " " + machine
	}
}

func cmdBucket(cfg *config.Config, args []string) {
	usage := errors.New("usage: fride bucket list | new | start <bucket> | stop <bucket> | sign-in <bucket> [<login> | --add] | secret <bucket> … | companion <bucket> on|off | delete <bucket> | restore <deleted>")
	if len(args) == 0 {
		args = []string{"list"}
	}
	one := func(rest []string) string {
		if len(rest) != 1 || strings.HasPrefix(rest[0], "-") {
			check(usage)
		}
		return rest[0]
	}
	switch args[0] {
	case "list", "ls":
		bucketLs(os.Stdout)
	case "new":
		bucketNew(args[1:])
	case "start", "stop":
		id := one(args[1:])
		var b bucketInfo
		check(serverCall("POST", "/api/buckets/"+url.PathEscape(id)+"/"+args[0], nil, &b, 10*time.Minute))
		fmt.Printf("%s is %s\n", b.Label, b.State)
	case "sign-in":
		add, rest := flagBool(args[1:], "--add")
		login := ""
		if len(rest) == 2 && !add {
			rest, login = rest[:1], rest[1]
		}
		bucketSignIn(one(rest), login, add)
	case "secret", "secrets":
		bucketSecret(args[1:])
	case "companion": // may it hand work to this bucket?
		if len(args) != 3 || args[2] != "on" && args[2] != "off" {
			check(usage)
		}
		var b bucketInfo
		check(serverCall("PATCH", "/api/buckets/"+url.PathEscape(one(args[1:2])), map[string]bool{"companion": args[2] == "on"}, &b, 3*time.Minute))
		if args[2] == "on" {
			fmt.Printf("The companion may hand work to %s, and follows what it started there\n", b.Label)
		} else {
			fmt.Printf("%s is closed to the companion\n", b.Label)
		}
	case "delete", "rm":
		confirm, rest := flagValue(args[1:], "--confirm")
		bucketRm(one(rest), confirm)
	case "restore":
		var b bucketInfo
		check(serverCall("POST", "/api/deleted-buckets/"+url.PathEscape(one(args[1:]))+"/restore", nil, &b, time.Minute))
		fmt.Printf("%s is back, asleep. Its logins and secrets are not kept: fride bucket sign-in %s\n", b.Label, b.ID)
	case "token": // internal: tokenCommand
		home, rest := flagValue(args[1:], "--home")
		if home == "" || len(rest) != 3 || !bucket.ValidID(rest[0]) {
			check(usage)
		}
		check(bucket.HasMachine(home, rest[0], rest[2]))
		if key, ok := strings.CutPrefix(rest[1], vault.Secret("")); ok {
			v, err := openVault(home).Get(rest[0], vault.Secret(key))
			check(err)
			_, err = os.Stdout.Write(v)
			check(err)
			return
		}
		if !settings.ValidGitID(rest[1]) {
			check(usage)
		}
		l, err := signin.Read(openVault(home), rest[0], rest[1])
		check(err)
		fmt.Print(l.Token)
	default:
		check(usage)
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
