// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package workflow_tests_local

import (
	_ "embed"
	"os"
	"strings"
	"sync"
	"testing"
)

// The unknown-field tests describe behaviour that lands over several changes.
// testdata/unknown_fields_known_gaps.txt lists the tests that still fail: a
// regular run skips them, so the build stays green. `make test-known-gaps` runs
// them with knownGapsVerifyEnv set and fails unless exactly the listed tests
// fail, so a change that fixes a test must also take it off the list, and a
// test off the list must pass.

//go:embed testdata/unknown_fields_known_gaps.txt
var knownGapsFile string

// knownGapsVerifyEnv, when set, runs the listed tests instead of skipping them.
const knownGapsVerifyEnv = "FORMAE_VERIFY_KNOWN_GAPS"

var knownGaps = sync.OnceValue(func() map[string]bool {
	gaps := map[string]bool{}
	for _, line := range strings.Split(knownGapsFile, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			gaps[line] = true
		}
	}
	return gaps
})

// skipKnownGap skips t if it is on the known-gap list, unless the list is
// being verified.
func skipKnownGap(t *testing.T) {
	t.Helper()
	if knownGaps()[t.Name()] && os.Getenv(knownGapsVerifyEnv) == "" {
		t.Skip("known gap: fails until the unknown-fields work lands (testdata/unknown_fields_known_gaps.txt)")
	}
}
