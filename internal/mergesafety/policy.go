package mergesafety

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Icewater1337/fride/internal/settings"
)

// Change is what an agent's merge would land, as the policy reads it.
type Change struct {
	Paths []string
	// Added are the added lines of the diff, Messages the commit messages and
	// Body the pull request description: all of it is searched for personal
	// data, since all of it becomes public.
	Added, Messages, Body string
}

// Decision is whether an agent may merge a change on its own.
type Decision struct {
	Auto bool
	// Reasons say why it must go to the owner.
	Reasons []string
}

// Decide applies the repo's policy. rnd is the random source of the spot-check
// (a value in [0,1)); it is only drawn when nothing else escalates.
func Decide(p settings.MergeSafetyFor, c Change, rnd func() float64) Decision {
	var why []string
	if !p.AutoMerge {
		why = append(why, "auto-merge is off for this repo (mergeSafety.autoMerge)")
	}
	for _, path := range c.Paths {
		for _, g := range p.ProtectedPaths {
			if globMatch(g, path) {
				why = append(why, fmt.Sprintf("%s is a protected path (%s)", path, g))
				break
			}
		}
	}
	if p.PersonalInfoCheck {
		for _, f := range PersonalInfo(p.DenyPatterns, c.Added, c.Messages, c.Body) {
			why = append(why, "personal info: "+f)
		}
	}
	if len(why) == 0 && p.SpotCheck > 0 && rnd != nil && rnd() < p.SpotCheck {
		why = append(why, fmt.Sprintf("random spot-check (%.0f%% of auto-merges)", p.SpotCheck*100))
	}
	return Decision{Auto: len(why) == 0, Reasons: why}
}

// globMatch matches a repo-relative path: ** crosses folders, * and ? do not.
// A glob matches the path or anything below it ("a/**" and "a" both cover a/b).
func globMatch(glob, path string) bool {
	var b strings.Builder
	for i := 0; i < len(glob); i++ {
		switch {
		case strings.HasPrefix(glob[i:], "**/"):
			b.WriteString(`(?:.*/)?`)
			i += 2
		case strings.HasPrefix(glob[i:], "**"):
			b.WriteString(`.*`)
			i++
		case glob[i] == '*':
			b.WriteString(`[^/]*`)
		case glob[i] == '?':
			b.WriteString(`[^/]`)
		default:
			b.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		}
	}
	re, err := regexp.Compile(`(?i)^` + b.String() + `(?:/.*)?$`)
	return err == nil && re.MatchString(path)
}

var personalPatterns = []struct {
	what string
	re   *regexp.Regexp
}{
	{"an email address", regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)},
	{"a WhatsApp id", regexp.MustCompile(`\d{6,}(?::\d+)?@(?:s\.whatsapp\.net|g\.us|lid)`)},
	{"a phone number", regexp.MustCompile(`(?:^|[^\w.])\+\d{1,3}[ -]?\(?\d{2,4}\)?(?:[ -]?\d{2,4}){2,4}\b`)},
	{"an absolute home path", regexp.MustCompile(`/(?:Users|home)/[A-Za-z][\w.-]*`)},
	{"a private or tailnet address", regexp.MustCompile(`\b(?:10(?:\.\d{1,3}){3}|192\.168(?:\.\d{1,3}){2}|172\.(?:1[6-9]|2\d|3[01])(?:\.\d{1,3}){2}|100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7])(?:\.\d{1,3}){2})\b`)},
	{"a token or key", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\w{20,}|sk-[A-Za-z0-9_-]{20,}|xox[abp]-[\w-]{10,}|AKIA[0-9A-Z]{16}|-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
}

// Home folders and mail that are placeholders, never a person.
var harmless = regexp.MustCompile(`(?i)^/(?:Users|home)/(?:user|you|username|name|example|runner|me)$|` +
	`^(?:no-?reply|noreply)[^@]*@|@(?:[\w.-]*\.)?(?:example\.(?:com|org|net)|users\.noreply\.github\.com|anthropic\.com)$|` +
	`^(?:git|ssh)@`)

// PersonalInfo lists what in the texts looks like personal data, one line per
// kind of finding with the first example (cut short). It errs towards a
// finding: a false alarm costs the owner a look, a miss publishes the data.
// deny are the repo's own patterns (names, hostnames); a pattern that does not
// compile is itself a finding, never skipped.
func PersonalInfo(deny []string, texts ...string) []string {
	all := strings.Join(texts, "\n")
	var out []string
	for _, p := range personalPatterns {
		for _, m := range p.re.FindAllString(all, -1) {
			if !harmless.MatchString(strings.TrimSpace(m)) {
				out = append(out, p.what+" ("+clip(m)+")")
				break
			}
		}
	}
	for _, d := range deny {
		re, err := regexp.Compile("(?i)" + d)
		switch {
		case err != nil:
			out = append(out, fmt.Sprintf("mergeSafety.denyPatterns entry %q is not a valid pattern", d))
		case re.MatchString(all):
			out = append(out, fmt.Sprintf("matches denyPatterns entry %q", d))
		}
	}
	return out
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 24 {
		return s[:24] + "…"
	}
	return s
}
