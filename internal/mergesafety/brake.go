package mergesafety

import (
	"crypto/sha1"
	"encoding/hex"
	"regexp"
	"strings"
)

// Ledger counts one task's failed runs (CI or proof) and spots a loop that is
// not converging. The fix-and-retry loop of an agent is the thing it brakes:
// the same failure twice in a row means another try changes nothing.
type Ledger struct {
	Fails  int    `json:"fails"`
	Last   string `json:"last,omitempty"`
	Streak int    `json:"streak,omitempty"`
}

// Failure records a failed run with the fingerprint of its failure and returns
// why the loop should stop, "" while it may go on. max 0 is no cap.
func (l *Ledger) Failure(fp string, max int) string {
	l.Fails++
	if fp == l.Last {
		l.Streak++
	} else {
		l.Last, l.Streak = fp, 1
	}
	switch {
	case l.Streak >= 2:
		return "the same failure came back twice in a row, so another try would not change it"
	case max > 0 && l.Fails >= max:
		return "this task has had its cap of failed runs"
	}
	return ""
}

// Success clears the ledger: a green run ends the streak and the count.
func (l *Ledger) Success() { *l = Ledger{} }

var noise = regexp.MustCompile(`0x[0-9a-f]+|[0-9a-f]{7,40}|\d+`)

// Fingerprint identifies a failure by what failed, not by when: the failing
// checks' names and the tail of their output, lower-cased, with numbers,
// timings and hashes taken out (a run that fails the same tests in another
// second is the same failure). parts are such name/output strings.
func Fingerprint(parts ...string) string {
	h := sha1.New()
	for _, p := range parts {
		h.Write([]byte(noise.ReplaceAllString(strings.ToLower(strings.TrimSpace(p)), "#")))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}
