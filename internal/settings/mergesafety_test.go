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
