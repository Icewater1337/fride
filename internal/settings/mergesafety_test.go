package settings

import "testing"

func TestMergeSafetyOf(t *testing.T) {
	off := false
	if got := (*Settings)(nil).MergeSafetyOf("x"); !got.PinnedMerge || !got.BaseCheck {
		t.Fatalf("defaults must be on: %+v", got)
	}
	s := &Settings{
		MergeSafety: &MergeSafety{PinnedMerge: &off},
		Repos:       map[string]*Repo{"a": {MergeSafety: &MergeSafety{BaseCheck: &off}}},
	}
	if got := s.MergeSafetyOf("b"); got.PinnedMerge || !got.BaseCheck {
		t.Fatalf("top level: %+v", got)
	}
	if got := s.MergeSafetyOf("a"); got.PinnedMerge || got.BaseCheck {
		t.Fatalf("repo adds to top level: %+v", got)
	}
}

func TestMergeSafetyPolicyDefaultsAndOverrides(t *testing.T) {
	d := (*Settings)(nil).MergeSafetyOf("x")
	if !d.AutoMerge || !d.PersonalInfoCheck || d.SpotCheck != 0.2 || len(d.ProtectedPaths) == 0 {
		t.Fatalf("%+v", d)
	}
	for _, p := range d.ProtectedPaths {
		if p == "fride" || p == "**" {
			t.Fatalf("FrIDE's own repo must not be protected by itself: %q", p)
		}
	}
	zero, half, one := 0.0, 0.5, 7.0
	s := &Settings{
		MergeSafety: &MergeSafety{SpotCheck: &half, DenyPatterns: []string{"a"}, ProtectedPaths: []string{"x/**"}},
		Repos:       map[string]*Repo{"r": {MergeSafety: &MergeSafety{SpotCheck: &zero, DenyPatterns: []string{"b"}}}, "q": {MergeSafety: &MergeSafety{SpotCheck: &one}}},
	}
	if got := s.MergeSafetyOf("r"); got.SpotCheck != 0 || len(got.DenyPatterns) != 2 || got.ProtectedPaths[0] != "x/**" {
		t.Fatalf("%+v", got)
	}
	if got := s.MergeSafetyOf("q"); got.SpotCheck != 1 {
		t.Fatalf("clamped to 1: %+v", got)
	}
}

func TestMergeSafetyBrakeDefaultsAndOverride(t *testing.T) {
	d := (*Settings)(nil).MergeSafetyOf("x")
	if !d.StallBrake || d.MaxFailedRuns != 5 {
		t.Fatalf("%+v", d)
	}
	off, ten, zero := false, 10, 0
	s := &Settings{MergeSafety: &MergeSafety{MaxFailedRuns: &ten},
		Repos: map[string]*Repo{"a": {MergeSafety: &MergeSafety{StallBrake: &off, MaxFailedRuns: &zero}}}}
	if got := s.MergeSafetyOf("a"); got.StallBrake || got.MaxFailedRuns != 0 {
		t.Fatalf("%+v", got)
	}
	if got := s.MergeSafetyOf("b"); !got.StallBrake || got.MaxFailedRuns != 10 {
		t.Fatalf("%+v", got)
	}
}
