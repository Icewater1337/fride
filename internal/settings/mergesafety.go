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
}

// MergeSafetyFor is the effective switches of one repo.
type MergeSafetyFor struct {
	PinnedMerge, BaseCheck bool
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
	return MergeSafetyFor{
		PinnedMerge: pick(func(m *MergeSafety) *bool { return m.PinnedMerge }),
		BaseCheck:   pick(func(m *MergeSafety) *bool { return m.BaseCheck }),
	}
}
