package orchestrator

import (
	"strings"
	"unicode/utf8"
)

// Questions to the owner are short.
//
// The owner reads them on a phone, between other things. A question that
// opens with the task's brief and a page of report buries the one line that
// needs an answer (#377). So a question is its text, one or two short
// sentences, with the answers it offers as options and everything else in
// details, which every reader shows collapsed. The limit is enforced here,
// whatever the brain or an agent wrote: what does not fit moves to details.

// QuestionMax is the longest a question's text may be, in bytes.
const QuestionMax = 280

// optionsMax and optionMax bound the quick answers a question offers.
const (
	optionsMax = 6
	optionMax  = 80
	detailsMax = 16 << 10
)

// splitQuestion is text cut to a question that fits QuestionMax, and the
// rest. A long text usually ends on its question after the report that led
// to it, so the last sentence asking something is the question when it fits;
// otherwise the text is cut at a word and the whole of it kept as the rest.
func splitQuestion(text string) (q, rest string) {
	text = strings.TrimSpace(text)
	if len(text) <= QuestionMax {
		return text, ""
	}
	end := len(text) - 1
	for end >= 0 && !(text[end] == '?' && sentenceEnd(text, end)) {
		end--
	}
	if end >= 0 {
		start := end - 1
		end = closed(text, end) - 1 // "**Merge it?**" is shown whole
		for start >= 0 && !(text[start] == '\n' || strings.IndexByte(".!?", text[start]) >= 0 && sentenceEnd(text, start)) {
			start--
		}
		if start < 0 || text[start] == '\n' {
			start++
		} else {
			start = closed(text, start) // past the previous sentence's own closers
		}
		if s := strings.TrimSpace(text[start : end+1]); len(s) <= QuestionMax {
			return s, strings.TrimSpace(text[:start] + text[end+1:])
		}
	}
	cut := QuestionMax - len("…")
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	if sp := strings.LastIndexAny(text[:cut], " \n"); sp > QuestionMax/2 {
		cut = sp
	}
	return strings.TrimSpace(text[:cut]) + "…", text
}

// sentenceEnd reports whether the mark at text[i] ends a sentence: whitespace
// or the end of the text follows it and any closing characters after it, so
// a dot in a version, a file name or a URL does not, but "it?**" does.
func sentenceEnd(text string, i int) bool {
	j := closed(text, i)
	return j == len(text) || strings.IndexByte(" \t\r\n", text[j]) >= 0
}

// closed is the index just past the mark at text[i] and the closing
// characters (quotes, brackets, emphasis) that follow it.
func closed(text string, i int) int {
	i++
	for i < len(text) && strings.IndexByte(")]\"'*_`", text[i]) >= 0 {
		i++
	}
	return i
}

// cleanOptions drops empty and repeated options and bounds the rest.
func cleanOptions(opts []string) []string {
	var out []string
	for _, op := range opts {
		op = clipKeep(strings.Join(strings.Fields(op), " "), optionMax)
		if op != "" && len(out) < optionsMax && !containsFold(out, op) {
			out = append(out, op)
		}
	}
	return out
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// askable makes a question one that can be put to someone (#340, #381): with
// an empty say it asks its details, and with neither nobody is asked, so
// nothing waits on them. The top-level reply and every report share it.
func askable(needsUser *bool, say, details *string) {
	if *needsUser && strings.TrimSpace(*say) == "" {
		*say, *details = *details, ""
		*needsUser = strings.TrimSpace(*say) != ""
	}
}

// addQuestion appends what the orchestrator asks the owner: the text cut to
// a question, its options, and the rest in details. Called with the lock
// held.
func (o *Orchestrator) addQuestion(task, text string, options []string, details string, threads ...int) {
	q, rest := splitQuestion(text)
	n := len(o.st.Messages)
	o.addTo(RoleOrchestrator, task, q, threads...)
	if len(o.st.Messages) == n {
		return
	}
	m := &o.st.Messages[n]
	m.Options = cleanOptions(options)
	parts := []string{}
	for _, p := range []string{rest, details} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	m.Details = clipKeep(strings.Join(parts, "\n\n"), detailsMax)
}
