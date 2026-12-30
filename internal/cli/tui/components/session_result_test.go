// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package components

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/cli/tui/theme"
	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
)

var sessionANSI = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func plainText(s string) string { return sessionANSI.ReplaceAllString(s, "") }

func TestSessionStarted_NamesTheCommandAndWhatItDoes(t *testing.T) {
	cmd := &apimodel.Command{ResourceUpdates: []apimodel.ResourceUpdate{
		{Operation: "create", ResourceLabel: "a"}, {Operation: "create", ResourceLabel: "b"}, {Operation: "update", ResourceLabel: "c"},
	}}
	got := plainText(SessionStarted(theme.New("formae"), "3NFabc", cmd))
	assert.Contains(t, got, "Command 3NFabc started on the formae agent.")
	assert.Contains(t, got, "create 2 resource(s)")
	assert.Contains(t, got, "update 1 resource(s)")
}

func TestSessionStarted_WithoutOperationsIsJustTheID(t *testing.T) {
	got := plainText(SessionStarted(theme.New("formae"), "3NFabc", &apimodel.Command{}))
	assert.Equal(t, "Command 3NFabc started on the formae agent.", got)
}

func TestSessionOutcome_Success(t *testing.T) {
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	cmd := &apimodel.Command{State: "Success", StartTs: start, EndTs: start.Add(42 * time.Second),
		ResourceUpdates: []apimodel.ResourceUpdate{{Operation: "create", State: "Success"}}}
	assert.Equal(t, "→ success in 42s", plainText(SessionOutcome(theme.New("formae"), cmd)))
}

func TestSessionOutcome_FailureListsWhatDidNotSucceedWithReasons(t *testing.T) {
	cmd := &apimodel.Command{State: "Failed", ResourceUpdates: []apimodel.ResourceUpdate{
		{Operation: "create", State: "Success", ResourceLabel: "ok"},
		{Operation: "update", State: "Failed", ResourceLabel: "api-role", ResourceType: "AWS::IAM::Role", ErrorMessage: "AccessDenied"},
		{Operation: "create", State: "Canceled", ResourceLabel: "late", ResourceType: "AWS::S3::Bucket", StatusMessage: "canceled by user"},
	}}
	got := plainText(SessionOutcome(theme.New("formae"), cmd))
	lines := strings.Split(got, "\n")
	assert.Equal(t, "→ failed: 2 of 3 resource update(s) did not succeed", lines[0])
	assert.Contains(t, got, "api-role AWS::IAM::Role (update, failed)")
	assert.Contains(t, got, "AccessDenied")
	assert.Contains(t, got, "late AWS::S3::Bucket (create, canceled)")
	assert.Contains(t, got, "canceled by user", "the status message stands in for a missing error message")
	assert.NotContains(t, got, " ok ", "succeeded updates are not listed")
}

func TestSessionOutcome_FlattensControlCharacters(t *testing.T) {
	cmd := &apimodel.Command{State: "Failed", ResourceUpdates: []apimodel.ResourceUpdate{
		{Operation: "create", State: "Failed", ResourceLabel: "bad\x1b[2Jlabel", ErrorMessage: "line1\nline2\x07"},
	}}
	got := SessionOutcome(theme.New("formae"), cmd)
	assert.NotContains(t, got, "\x1b[2J", "a label cannot inject terminal control sequences")
	assert.NotContains(t, got, "\x07")
	assert.NotContains(t, plainText(got), "line1\nline2", "a reason stays on one line")
}

func TestSessionResult_SanitizesEveryAgentProvidedField(t *testing.T) {
	th := theme.New("formae")
	inject := "\x1b]0;pwned\x07"
	started := SessionStarted(th, "id"+inject, &apimodel.Command{})
	outcome := SessionOutcome(th, &apimodel.Command{State: "Failed", ResourceUpdates: []apimodel.ResourceUpdate{
		{Operation: "update" + inject, State: "Failed", ResourceLabel: "first" + inject, ResourceType: "type" + inject, ErrorMessage: "reason" + inject},
		{Operation: "create", State: "Canceled", ResourceLabel: "second", StatusMessage: "status" + inject},
	}})
	statefulOutcome := SessionOutcome(th, &apimodel.Command{State: "Failed" + inject})

	plain := plainText(outcome)
	require.Contains(t, plain, "first", "the failed update is listed, so its fields are rendered")
	require.Contains(t, plain, "reason", "its error message is rendered")
	require.Contains(t, plain, "status", "the status message stands in for a missing error message")
	for _, out := range []string{started, outcome, statefulOutcome} {
		assert.NotContains(t, out, "\x1b]0;", "no agent-provided escape sequence reaches the terminal")
		assert.NotContains(t, out, "\x07")
	}
}
