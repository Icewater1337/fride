package settings

// MergeSafety is the brakes on merging by an agent (CONFIG.md, mergeSafety),
// at the top of config.json and per repo (repos.<name>.mergeSafety). Every
// switch is on unless turned off, and a repo's value wins over the top level:
// someone who also drives FrIDE by hand can watch them first, and a hand-run
// task is never blocked by one, at most warned.
type MergeSafety struct {
	// PinnedMerge merges only the commit that was checked: `fride merge`
	// passes its head to gh / glab, which refuse when the branch moved.
	// Default true.
	PinnedMerge *bool `json:"pinnedMerge,omitempty"`
	// BaseCheck updates a branch whose base moved and waits for green CI
	// again before merging it. Default true.
	BaseCheck *bool `json:"baseCheck,omitempty"`
	// AutoMerge lets an agent merge on its own (`fride merge --auto`) a change
	// that is neither protected nor drawn for a spot-check. false: an agent
	// always escalates to the owner. Default true.
	AutoMerge *bool `json:"autoMerge,omitempty"`
	// ProtectedPaths are globs ("**" crosses folders) whose change an agent
	// never merges on its own. Default DefaultProtectedPaths; a list given
	// here replaces it.
	ProtectedPaths []string `json:"protectedPaths,omitempty"`
	// SpotCheck is the share (0 to 1) of otherwise auto-merging changes that
	// go to the owner anyway. Default 0.2; 0 turns it off.
	SpotCheck *float64 `json:"spotCheck,omitempty"`
	// PersonalInfoCheck blocks an agent's merge when the diff, commit
	// messages or pull request body hold personal data (emails, phone numbers,
	// home paths, private addresses, tokens, DenyPatterns). Default true.
	PersonalInfoCheck *bool `json:"personalInfoCheck,omitempty"`
	// StallBrake stops, and tells the owner "not converging", when the same
	// failure repeats twice in a row (same failing checks and output, by
	// fingerprint) or MaxFailedRuns is reached, instead of looping. It only
	// ever stops automation: a task driven by hand is warned, never blocked.
	// Default true.
	StallBrake *bool `json:"stallBrake,omitempty"`
	// MaxFailedRuns caps the failed CI or proof runs of one task. Default 5;
	// 0 is no cap. Review rounds have their own cap, review.maxRounds (3).
	MaxFailedRuns *int `json:"maxFailedRuns,omitempty"`
	// DenyPatterns are extra case-insensitive regular expressions the
	// personal-info check looks for: people's names, the owner's hostnames.
	// Kept in config.json so no name is ever in FrIDE's code.
	DenyPatterns []string `json:"denyPatterns,omitempty"`
}

// DefaultProtectedPaths always go to the owner: CI/CD, sandbox profiles,
// anything with secrets, credentials or auth, and migrations.
var DefaultProtectedPaths = []string{
	".github/**", "**/*sandbox*", "**/*.sb",
	"**/*secret*", "**/*credential*", "**/*auth*", "**/.env*",
	"**/migrations/**", "**/migrate/**",
}

// DefaultMaxFailedRuns is the failed-run cap when config.json does not say.
const DefaultMaxFailedRuns = 5

// DefaultSpotCheck is the share of auto-merging changes the owner sees anyway.
const DefaultSpotCheck = 0.2

// MergeSafetyFor is the effective switches of one repo.
type MergeSafetyFor struct {
	PinnedMerge, BaseCheck       bool
	AutoMerge, PersonalInfoCheck bool
	StallBrake                   bool
	MaxFailedRuns                int
	ProtectedPaths               []string
	SpotCheck                    float64
	DenyPatterns                 []string
}

// MergeSafetyOf resolves the switches of repo: its own, else the top level's,
// else the default. A nil Settings is the defaults.
func (s *Settings) MergeSafetyOf(repo string) MergeSafetyFor {
	var layers []*MergeSafety
	if s != nil {
		if r, ok := s.Repos[repo]; ok && r != nil {
			layers = append(layers, r.MergeSafety)
		}
		layers = append(layers, s.MergeSafety)
	}
	pick := func(get func(*MergeSafety) *bool) bool {
		for _, l := range layers {
			if l != nil && get(l) != nil {
				return *get(l)
			}
		}
		return true
	}
	r := MergeSafetyFor{
		PinnedMerge:       pick(func(m *MergeSafety) *bool { return m.PinnedMerge }),
		BaseCheck:         pick(func(m *MergeSafety) *bool { return m.BaseCheck }),
		AutoMerge:         pick(func(m *MergeSafety) *bool { return m.AutoMerge }),
		PersonalInfoCheck: pick(func(m *MergeSafety) *bool { return m.PersonalInfoCheck }),
		StallBrake:        pick(func(m *MergeSafety) *bool { return m.StallBrake }),
		MaxFailedRuns:     DefaultMaxFailedRuns,
		ProtectedPaths:    DefaultProtectedPaths,
		SpotCheck:         DefaultSpotCheck,
	}
	spotSet, pathsSet, failsSet := false, false, false
	for _, l := range layers { // the repo's layer comes first and wins
		if l == nil {
			continue
		}
		if l.SpotCheck != nil && !spotSet {
			spotSet = true
			r.SpotCheck = min(max(*l.SpotCheck, 0), 1)
		}
		if l.MaxFailedRuns != nil && !failsSet {
			failsSet = true
			r.MaxFailedRuns = max(0, *l.MaxFailedRuns)
		}
		if l.ProtectedPaths != nil && !pathsSet {
			pathsSet = true
			r.ProtectedPaths = l.ProtectedPaths
		}
		r.DenyPatterns = append(r.DenyPatterns, l.DenyPatterns...)
	}
	return r
}
