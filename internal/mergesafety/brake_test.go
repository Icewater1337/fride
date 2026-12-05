package mergesafety

import "testing"

func TestFingerprintIgnoresNumbersAndHashes(t *testing.T) {
	a := Fingerprint("test", "--- FAIL: TestX (0.31s)\nfoo_test.go:12: got 5 at deadbeef12")
	b := Fingerprint("test", "--- FAIL: TestX (2.90s)\nfoo_test.go:99: got 7 at 0badc0ffee")
	c := Fingerprint("test", "--- FAIL: TestY (0.31s)\nfoo_test.go:12: got 5 at deadbeef12")
	if a != b || a == c {
		t.Fatalf("%s %s %s", a, b, c)
	}
}

func TestSameFailureTwiceStops(t *testing.T) {
	var l Ledger
	if l.Failure("a", 5) != "" || l.Failure("b", 5) != "" || l.Failure("a", 5) != "" {
		t.Fatal("different failures in between are progress")
	}
	if l.Failure("a", 5) == "" {
		t.Fatal("a then a must stop")
	}
}

func TestCapStopsAndSuccessResets(t *testing.T) {
	var l Ledger
	for i, fp := range []string{"a", "b", "c", "d"} {
		if l.Failure(fp, 5) != "" {
			t.Fatalf("stopped early at %d", i)
		}
	}
	if l.Failure("e", 5) == "" {
		t.Fatal("fifth failed run must stop")
	}
	l.Success()
	if l.Failure("a", 5) != "" {
		t.Fatal("success clears the count")
	}
	if l.Failure("b", 0) != "" || l.Failure("c", 0) != "" {
		t.Fatal("0 is no cap")
	}
}
