package main

import (
	"os"
	"regexp"
	"testing"

	goversion "go/version"
)

// minGo is the oldest Go whose security fixes releases must carry: CI and
// release.yml build with go.mod's go directive (go-version-file).
const minGo = "1.27.5" // #363: net/http, mime/multipart, encoding/json fixes

func TestGoDirectiveHasSecurityFixes(t *testing.T) {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^go (\S+)$`).FindSubmatch(b)
	if m == nil {
		t.Fatal("go.mod has no go directive")
	}
	if goversion.Compare("go"+string(m[1]), "go"+minGo) < 0 {
		t.Fatalf("go.mod says go %s; releases need at least %s", m[1], minGo)
	}
}
