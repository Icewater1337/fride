package settings

import "testing"

func TestEvidenceDefaultsAndSwitches(t *testing.T) {
	var s *Settings
	if !s.EvidenceEnabled() || !s.EvidenceWeakenedTests() {
		t.Fatal("both on by default")
	}
	off := false
	s = &Settings{Evidence: &Evidence{WeakenedTests: &off}}
	if !s.EvidenceEnabled() || s.EvidenceWeakenedTests() {
		t.Fatal("weakenedTests off alone")
	}
	s = &Settings{Evidence: &Evidence{Enabled: &off}}
	if s.EvidenceEnabled() || s.EvidenceWeakenedTests() {
		t.Fatal("enabled=false turns both off")
	}
}
