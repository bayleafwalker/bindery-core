package main

import (
	"path/filepath"
	"testing"
)

func TestOnlyOneControlPlaneMayUseAStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first, claim, err := claimState(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := claimState(path); err == nil {
		t.Fatal("a second control plane was allowed on the same state")
	}
	claim.Close() // what the end of a process does
	again, claim, err := claimState(path)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close()
	if again != first {
		t.Fatalf("identity changed over a restart: %s, then %s", first, again)
	}
}
