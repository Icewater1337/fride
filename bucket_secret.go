package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Icewater1337/fride/internal/bucket"
)

// `fride bucket secret`: what a bucket's agents need beside its git logins. A
// value is typed, piped in or read from a file, and never an argument: those
// are in the shell's history and in every process list.

const bucketSecretUsage = `usage: fride bucket secret <bucket>                       list them, without their values
       fride bucket secret <bucket> set <kind> [<name>]
         [--repo <repository> | --task <task>] [--user <account>]
         [--only-to <host>]... [--file <path>]
       fride bucket secret <bucket> rm <kind> [<name>] [--repo … | --task …]
kinds:   env <NAME>         an environment variable; with --only-to the bucket never sees it
         file <path>        a file in the workspace, or in the repository of --repo
         claude, codex      an agent's login: a token of 'claude setup-token', an API key, Codex's auth.json
         ssh <server>       a private SSH key (--file)
         registry <server>  a container registry (--user)
         git <server>       a git token for one repository or task; the bucket's own: fride bucket sign-in
The value is asked for without showing it, or read from --file or standard input.`

func bucketSecret(args []string) {
	usage := errors.New(bucketSecretUsage)
	repo, args := flagValue(args, "--repo")
	task, args := flagValue(args, "--task")
	user, args := flagValue(args, "--user")
	hosts, args := flagValues(args, "--only-to")
	file, args := flagValue(args, "--file")
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			check(usage)
		}
	}
	if len(args) == 0 {
		check(usage)
	}
	at := "/api/buckets/" + url.PathEscape(args[0]) + "/secrets"
	var have struct {
		Secrets []struct {
			bucket.SecretInfo
			Label   string `json:"label"`
			Guarded bool   `json:"guarded"`
			Gone    bool   `json:"gone"`
		} `json:"secrets"`
		Problems []string `json:"problems"`
	}
	i := bucket.SecretInfo{Repo: repo, Task: task, User: user, Hosts: hosts}
	what := ""
	if len(args) > 1 {
		what = args[1]
	}
	if len(args) == 3 || len(args) == 4 {
		i.Kind = args[2]
	}
	if len(args) == 4 {
		i.Name = args[3]
	}
	switch {
	case len(args) == 1 || len(args) == 2 && what == "list":
		check(serverCall("GET", at, nil, &have, time.Minute))
		if len(have.Secrets) == 0 {
			fmt.Println("no secrets beside its git logins")
		}
		for _, s := range have.Secrets {
			line := s.Label + ", set " + s.Changed.Local().Format("2006-01-02")
			switch {
			case s.Guarded:
				line += ", stays outside of the bucket"
			case s.Gone:
				line += ", and that task is gone"
			}
			fmt.Println(line)
		}
	case what == "set" && i.Kind != "":
		v := secretValue(i, file)
		check(serverCall("PUT", at, bucket.Secret{SecretInfo: i, Value: v}, &have, 5*time.Minute))
		fmt.Printf("The bucket has %s now. A variable or a login reaches the agents and terminals that start from here on.\n", i.Label())
	case what == "rm" && i.Kind != "":
		q := url.Values{"kind": {i.Kind}, "name": {i.Name}, "repo": {i.Repo}, "task": {i.Task}}
		check(serverCall("DELETE", at+"?"+q.Encode(), nil, &have, 5*time.Minute))
		fmt.Printf("The bucket does not have %s any more. What runs already may still know it.\n", i.Label())
	default:
		check(usage)
	}
	for _, p := range have.Problems {
		fmt.Println("  ! " + p)
	}
}

// secretValue is the value as it was typed or as it is in the file.
func secretValue(i bucket.SecretInfo, file string) string {
	whole := i.Kind == bucket.SecretFile || i.Kind == bucket.SecretSSH
	var b []byte
	var err error
	a := newAsker()
	switch {
	case file != "":
		b, err = os.ReadFile(file)
	case !a.tty:
		b, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	case whole:
		check(fmt.Errorf("%s is more than a line: name it with --file", i.Label()))
	default:
		return a.secret("Value of " + i.Label() + " (not shown)")
	}
	check(err)
	if !utf8.Valid(b) {
		check(fmt.Errorf("%s holds bytes that are no text. A secret is text: keep the file as base64 and turn it back where it is needed", i.Label()))
	}
	if whole {
		return string(b)
	}
	return strings.TrimRight(string(b), "\r\n")
}
