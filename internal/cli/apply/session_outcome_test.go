// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package apply

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/cli/app"
	"github.com/platform-engineering-labs/formae/internal/cli/printer"
	"github.com/platform-engineering-labs/formae/internal/cli/tui/simview"
	"github.com/platform-engineering-labs/formae/internal/cli/tui/theme"
	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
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

func runApplyWatched(t *testing.T, finished bool, final func(*app.App, string) (*apimodel.Command, error)) string {
	t.Helper()
	stubDescriptionSeams(t)
	origFinal := finalCommand
	t.Cleanup(func() { finalCommand = origFinal })
	sim := applySimulationWithChanges()
	applyFn = func(a *app.App, opts *ApplyOptions, simulate bool) (*apimodel.SubmitCommandResponse, []string, error) {
		if simulate {
			return sim, nil, nil
		}
		return &apimodel.SubmitCommandResponse{CommandID: "real-cmd", Simulation: sim.Simulation}, nil, nil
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
		require.NoError(t, runApplyLegacy(newTestApp(), &ApplyOptions{
			OutputConsumer: printer.ConsumerHuman, FormaFile: "forma.pkl",
			Mode: pkgmodel.FormaApplyModeReconcile, Yes: true,
		}))
	})
}

func TestApplySession_SummaryBeforeOutcomeAfter(t *testing.T) {
	out := runApplyWatched(t, true, func(_ *app.App, id string) (*apimodel.Command, error) {
		return &apimodel.Command{CommandID: id, State: "Failed", ResourceUpdates: []apimodel.ResourceUpdate{
			{Operation: "update", State: "Failed", ResourceLabel: "api-role", ErrorMessage: "AccessDenied"},
		}}, nil
	})
	requireSessionOrder(t, out, "real-cmd", "→ failed")
	assert.Contains(t, out, "create 1 resource(s)", "the start summary names what the command does")
	assert.Contains(t, out, "AccessDenied")
}

func TestApplySession_DetachedPrintsTheAsyncNoticeNotAnOutcome(t *testing.T) {
	out := runApplyWatched(t, false, nil)
	assert.Contains(t, out, "Command real-cmd started on the formae agent.")
	assert.Contains(t, out, "Still running asynchronously")
	assert.Contains(t, out, "formae command status real-cmd")
	assert.NotContains(t, out, "→ ")
}

func TestApplySession_LookupFailurePointsToCommandStatus(t *testing.T) {
	out := runApplyWatched(t, true, func(_ *app.App, _ string) (*apimodel.Command, error) {
		return nil, assert.AnError
	})
	assert.Contains(t, out, "formae command status real-cmd")
}

// The interactive path (simulation, then y) prints the same start summary and
// outcome around its watch view.
func TestApplySession_InteractiveConfirmPath(t *testing.T) {
	origApplyFn, origIsTerminal, origLaunchSimView, origLaunchWatch, origFinal := applyFn, isTerminal, launchSimView, launchWatch, finalCommand
	t.Cleanup(func() {
		applyFn, isTerminal, launchSimView, launchWatch, finalCommand = origApplyFn, origIsTerminal, origLaunchSimView, origLaunchWatch, origFinal
	})
	sim := applySimulationWithChanges()
	applyFn = func(a *app.App, opts *ApplyOptions, simulate bool) (*apimodel.SubmitCommandResponse, []string, error) {
		if simulate {
			return sim, nil, nil
		}
		return &apimodel.SubmitCommandResponse{CommandID: "tty-cmd", Simulation: sim.Simulation}, nil, nil
	}
	isTerminal = func(_ io.Writer) bool { return true }
	launchSimView = func(_ *theme.Theme, _ *apimodel.Simulation, _ simview.Options) (simview.Decision, error) {
		return simview.DecisionConfirmed, nil
	}
	launchWatch = func(_ *app.App, _ string) (bool, error) {
		fmt.Println("<<watch view>>")
		return true, nil
	}
	out := captureStdout(t, func() {
		require.NoError(t, runApplyForHumans(newTestApp(), &ApplyOptions{
			OutputConsumer: printer.ConsumerHuman, FormaFile: "forma.pkl", Mode: pkgmodel.FormaApplyModeReconcile,
		}))
	})
	requireSessionOrder(t, out, "tty-cmd", "→ success")
}

func TestApplySession_CommandIDIsSanitizedInEveryNotice(t *testing.T) {
	inject := "\x1b]0;pwned\x07"
	for _, out := range []string{
		captureStdout(t, func() { printAsyncNotice("id" + inject) }),
		captureStdout(t, func() {
			orig := finalCommand
			defer func() { finalCommand = orig }()
			finalCommand = func(_ *app.App, _ string) (*apimodel.Command, error) { return nil, assert.AnError }
			printSessionOutcome(nil, "id"+inject)
		}),
	} {
		assert.NotContains(t, out, "\x1b]0;", "an agent-provided command ID cannot inject terminal control sequences")
		assert.NotContains(t, out, "\x07")
	}
}
