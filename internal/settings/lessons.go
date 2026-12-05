package settings

import "fmt"

// Lessons configures the learning loop (docs/CONFIG.md, lessons): what a task
// that had problems taught, kept in $FRIDE_HOME/lessons and given to new
// agents. On unless turned off; the owner reads and edits the files by hand.
type Lessons struct {
	// Enabled turns the whole loop on or off: the retro after a task, and the
	// lessons in a new agent's brief. Default true. A pointer, because only an
	// explicit false turns it off.
	Enabled *bool `json:"enabled,omitempty"`
	// BriefCap is the most lessons one agent's brief carries, most-repeated
	// first. Default 12.
	BriefCap int `json:"briefCap,omitempty"`
}

// DefaultLessonsBriefCap is the brief's cap when config.json does not say: a
// brief past a dozen rules is one nobody reads.
const (
	DefaultLessonsBriefCap = 12
	maxLessonsBriefCap     = 50
)

// LessonsEnabled is lessons.enabled with its default, true, applied.
func (s *Settings) LessonsEnabled() bool {
	return s == nil || s.Lessons == nil || s.Lessons.Enabled == nil || *s.Lessons.Enabled
}

// LessonsBriefCap is lessons.briefCap with its default applied.
func (s *Settings) LessonsBriefCap() int {
	if s == nil || s.Lessons == nil || s.Lessons.BriefCap <= 0 {
		return DefaultLessonsBriefCap
	}
	return min(s.Lessons.BriefCap, maxLessonsBriefCap)
}

func (l *Lessons) check() []Problem {
	if l.BriefCap < 0 || l.BriefCap > maxLessonsBriefCap {
		return []Problem{{Error: true, Where: "lessons.briefCap", Msg: fmt.Sprintf("between 1 and %d", maxLessonsBriefCap)}}
	}
	return nil
}
