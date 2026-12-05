package settings

import (
	"encoding/json"
	"testing"
)

func TestRepoProofDefaultsToLocalAndAgentMergeToOff(t *testing.T) {
	var s Settings
	if err := json.Unmarshal([]byte(`{"repos":{"fridolin":{"proof":"ci","agentMerge":true},"api":{}}}`), &s); err != nil {
		t.Fatal(err)
	}
	if r := s.Repo("fridolin"); !r.CIProof() || !r.AgentMerge {
		t.Errorf("fridolin should be CI-proof with agent merge: %+v", r)
	}
	for _, name := range []string{"api", "unlisted"} {
		if r := s.Repo(name); r.CIProof() || r.AgentMerge {
			t.Errorf("%s must keep the local proof and no agent merge: %+v", name, r)
		}
	}
}

func TestCheckRejectsAnUnknownProof(t *testing.T) {
	s := fixture(t)
	s.Repos = map[string]*Repo{"backend": {Proof: "ci"}, "frontend": {Proof: "local"}}
	if errs := errorsOf(s.Check()); len(errs) > 0 {
		t.Fatalf("ci and local are valid: %v", errs)
	}
	s.Repos["backend"].Proof = "ci-ish"
	wantError(t, s, "repos.backend.proof")
}
