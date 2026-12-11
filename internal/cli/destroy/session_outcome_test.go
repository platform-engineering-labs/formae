// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package destroy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/cli/app"
	"github.com/platform-engineering-labs/formae/internal/cli/printer"
	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
)

// Tests in this package that watch a command never reach a real agent for its
// final status. Every test file in the package carries the same unit build
// tag, so this default applies to all of them; a test that needs another
// outcome sets finalCommand itself and restores it.
func init() {
	finalCommand = func(_ *app.App, commandID string) (*apimodel.Command, error) {
		return &apimodel.Command{CommandID: commandID, State: "Success"}, nil
	}
}

// requireSessionOrder checks that the start summary was printed before the
// watch view and the outcome after it.
func requireSessionOrder(t *testing.T, out, commandID, outcome string) {
	t.Helper()
	start := strings.Index(out, "Command "+commandID+" started on the formae agent.")
	watch := strings.Index(out, "<<watch view>>")
	end := strings.Index(out, outcome)
	require.GreaterOrEqual(t, start, 0, "the start summary is printed: %q", out)
	require.GreaterOrEqual(t, watch, 0, "the watch view ran: %q", out)
	require.GreaterOrEqual(t, end, 0, "the outcome is printed: %q", out)
	assert.Less(t, start, watch, "the start summary comes before the watch view, so it stays on the normal screen")
	assert.Less(t, watch, end, "the outcome comes after the watch view closed")
}

func runDestroyWatched(t *testing.T, finished bool, final func(*app.App, string) (*apimodel.Command, error)) string {
	t.Helper()
	origDestroyFn, origIsInteractive, origLaunchWatch, origFinal := destroyFn, isInteractive, launchWatch, finalCommand
	t.Cleanup(func() {
		destroyFn, isInteractive, launchWatch, finalCommand = origDestroyFn, origIsInteractive, origLaunchWatch, origFinal
	})
	destroyFn = func(a *app.App, opts *DestroyOptions, simulate bool) (*apimodel.SubmitCommandResponse, []string, error) {
		sim := apimodel.Simulation{ChangesRequired: true, Command: apimodel.Command{ResourceUpdates: []apimodel.ResourceUpdate{{Operation: "delete", ResourceLabel: "old"}}}}
		if simulate {
			return &apimodel.SubmitCommandResponse{Simulation: sim}, nil, nil
		}
		return &apimodel.SubmitCommandResponse{CommandID: "real-destroy", Simulation: sim}, nil, nil
	}
	isInteractive = func() bool { return true }
	launchWatch = func(_ *app.App, _ string) (bool, error) {
		fmt.Println("<<watch view>>")
		return finished, nil
	}
	if final != nil {
		finalCommand = final
	}
	return captureStdout(t, func() {
		require.NoError(t, runDestroyLegacy(newDestroyTestApp(), &DestroyOptions{
			OutputConsumer: printer.ConsumerHuman, FormaFile: "forma.pkl",
			Yes: true, OnDependents: OnDependentsAbort,
		}))
	})
}

func TestDestroySession_SummaryBeforeOutcomeAfter(t *testing.T) {
	out := runDestroyWatched(t, true, nil)
	requireSessionOrder(t, out, "real-destroy", "→ success")
	assert.Contains(t, out, "delete 1 resource(s)")
}

func TestDestroySession_DetachedPrintsTheAsyncNoticeNotAnOutcome(t *testing.T) {
	out := runDestroyWatched(t, false, nil)
	assert.Contains(t, out, "Command real-destroy started on the formae agent.")
	assert.Contains(t, out, "Still running asynchronously")
	assert.Contains(t, out, "formae command status real-destroy")
	assert.NotContains(t, out, "→ ")
}

func TestDestroySession_LookupFailurePointsToCommandStatus(t *testing.T) {
	out := runDestroyWatched(t, true, func(_ *app.App, _ string) (*apimodel.Command, error) {
		return nil, assert.AnError
	})
	assert.Contains(t, out, "formae command status real-destroy")
	assert.NotContains(t, out, "→ ")
}
