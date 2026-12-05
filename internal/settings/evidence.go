package settings

// Evidence configures the evidence check before Done (docs/CONFIG.md,
// evidence). On unless turned off. It is per task, not per repository: the
// points a task was asked to deliver are the task's, whatever repos they touch.
type Evidence struct {
	// Enabled makes an agent's move of a task to Done (through the
	// orchestrator or the companion) wait for evidence of each point of the
	// task's plan. Default true. A move by hand from the board only warns.
	Enabled *bool `json:"enabled,omitempty"`
	// WeakenedTests also holds Done for a change that deletes a test file,
	// skips a test or shrinks one by 5 lines or more. Default true.
	WeakenedTests *bool `json:"weakenedTests,omitempty"`
}

// EvidenceEnabled is evidence.enabled with its default, true, applied.
func (s *Settings) EvidenceEnabled() bool {
	return s == nil || s.Evidence == nil || s.Evidence.Enabled == nil || *s.Evidence.Enabled
}

// EvidenceWeakenedTests is evidence.weakenedTests with its default, true,
// applied; it does nothing while the evidence check is off.
func (s *Settings) EvidenceWeakenedTests() bool {
	return s.EvidenceEnabled() && (s == nil || s.Evidence == nil || s.Evidence.WeakenedTests == nil || *s.Evidence.WeakenedTests)
}
