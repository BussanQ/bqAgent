package main

import (
	"testing"

	"bqagent/internal/evalharness"
)

func TestEvalSelectionRejectsEmptyOrUnknownRuns(t *testing.T) {
	m := evalharness.Manifest{Tasks: []evalharness.Task{{Suite: "smoke"}}}
	for _, mode := range []string{"live", "replay"} {
		if validateSelection(m, "all", mode) != nil || validateSelection(m, "smoke", mode) != nil || validateSelection(m, "typo", mode) == nil || validateSelection(evalharness.Manifest{}, "all", mode) == nil {
			t.Fatal(mode)
		}
	}
	if validateSelection(m, "all", "unknown") == nil {
		t.Fatal("accepted unknown mode")
	}
}
