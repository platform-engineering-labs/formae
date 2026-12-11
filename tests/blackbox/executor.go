// © 2025 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration || property

package blackbox

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
	"github.com/platform-engineering-labs/formae/tests/testcontrol"
)

const defaultCommandTimeout = 10 * time.Second

// Default property templates for destroy formas (values don't matter, only identifiers).
const (
	defaultDestroyParentProps = `{"Name":"NAME","Value":"v1","SetTags":[],"EntityTags":[],"OrderedItems":[]}`
	defaultDestroyChildProps  = `{"Name":"NAME","ParentId":"PARENT_ID","Value":"v1"}`
)

type drainedCommand struct {
	ac  AcceptedCommand
	cmd *apimodel.Command
}

// testResourceSchema is the schema for Test::Generic::Resource, matching the
// test plugin's SchemaForResourceType. Resources in test formas must include
// this schema so that the agent's property splitting (regular vs read-only)
// works correctly — without it, all fields are classified as read-only and
// array-typed fields are lost during the merge step.
var testResourceSchema = pkgmodel.Schema{
	Identifier: "Name",
	Fields:     []string{"Name", "Value", "SetTags", "EntityTags", "OrderedItems"},
	Hints: map[string]pkgmodel.FieldHint{
		"EntityTags": {
			UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet,
			IndexField:   "Key",
		},
		"OrderedItems": {
			UpdateMethod: pkgmodel.FieldUpdateMethodArray,
		},
	},
}

// testChildResourceSchema is the schema for child/grandchild resources.
var testChildResourceSchema = pkgmodel.Schema{
	Identifier: "Name",
	Fields:     []string{"Name", "ParentId", "Value"},
}

// resetTimeout is the timeout for each phase of ResetAgentState.
const resetTimeout = 30 * time.Second

// maxCleanupAttempts limits how many destroy cycles ResetAgentState will try.
// Multiple attempts are needed because the ResourcePersister processes messages
// asynchronously: a completed Apply command may have outstanding "create"
// messages that arrive AFTER the Destroy command's "delete" messages, causing
// resources to reappear. A second destroy round catches these stragglers.
const maxCleanupAttempts = 3

// ResetAgentState destroys all managed resources across all known stacks,
// ensuring each rapid iteration starts from a clean slate. It first waits
// for any in-flight commands to complete, then destroys resources in a
// retry loop until inventory is empty.
func (h *TestHarness) ResetAgentState(t *testing.T) {
	t.Helper()

	// If the agent was killed and not restarted, restart it before cleanup.
	if h.agentCmd == nil {
		h.RestartAgent(t, 30*time.Second)
	}

	// Clear cloud state mirror — new iteration starts clean.
	h.cloudStateMirror = make(map[string]testcontrol.CloudStateEntry)

	// Clear programmed response queues from the previous iteration.
	// Labels are reused across iterations, so stale unconsumed responses
	// would interfere with the next iteration's failure injection.
	h.ProgramResponses(t, nil)

	// Phase 1: Wait for all in-flight commands to settle.
	h.waitForAllCommandsTerminal(t, resetTimeout)
	// Explicitly remove desired declarations across the entire surviving scope.
	// Failed creates may reference an already-destroyed dependency; withdrawal
	// records cleanup without recreating resources just to delete them.
	h.clearDesiredStateBeforeDestroy(t)

	// Phase 2: Destroy all managed resources in a retry loop.
	// Due to async ResourcePersister message ordering, a single destroy
	// may not clear all resources — late "create" messages from a prior
	// command can re-create resources after they're deleted.
	for attempt := range maxCleanupAttempts {
		forma, err := h.client.ExtractResources("managed:true")
		require.NoError(t, err, "ResetAgentState: read managed inventory")
		if forma == nil || len(forma.Resources) == 0 {
			desired := h.extractRemainingDesiredState(t)
			require.True(t, desired == nil || len(desired.Resources) == 0, "ResetAgentState: desired resources remain with empty inventory (attempt %d)", attempt+1)
			t.Logf("ResetAgentState: inventory and desired state clean (attempt %d)", attempt+1)
			h.resetOutOfBandState(t)
			return
		}

		// Diagnostic: check for duplicate resources in extracted forma
		seen := make(map[string]int)
		seenKsuid := make(map[string]int)
		for _, res := range forma.Resources {
			key := fmt.Sprintf("%s/%s/%s", res.Stack, res.Type, res.Label)
			seen[key]++
			seenKsuid[res.Ksuid]++
		}
		hasDuplicates := false
		for key, count := range seen {
			if count > 1 {
				t.Logf("ResetAgentState: DUPLICATE resource in ExtractResources: %s (count=%d)", key, count)
				hasDuplicates = true
			}
		}
		for ksuid, count := range seenKsuid {
			if count > 1 {
				t.Logf("ResetAgentState: DUPLICATE KSUID in ExtractResources: %s (count=%d)", ksuid, count)
				hasDuplicates = true
			}
		}
		if hasDuplicates {
			h.dumpRawResourceRows(t, forma.Resources, seen)
		}

		resp, err := h.client.DestroyForma(forma, false, "abort", clientID)
		if err != nil {
			t.Logf("ResetAgentState: destroy returned: %v (attempt %d)", err, attempt+1)
			time.Sleep(500 * time.Millisecond)
			continue
		}

		if !resp.Simulation.ChangesRequired {
			t.Logf("ResetAgentState: no changes required (attempt %d)", attempt+1)
			time.Sleep(500 * time.Millisecond)
			continue
		}

		cmd, ok := h.TryWaitForCommandDone(resp.CommandID, resetTimeout)
		if !ok {
			t.Logf("ResetAgentState: cleanup command %s timed out (attempt %d)", resp.CommandID, attempt+1)
			continue
		}
		t.Logf("ResetAgentState: cleanup command %s: %s (destroyed %d, attempt %d)",
			resp.CommandID, cmd.State, len(forma.Resources), attempt+1)

		// Pause to let the ResourcePersister drain outstanding messages.
		// With hierarchical resources the persist queue can be deep, so
		// we allow generous time for the sequential actor to catch up.
		time.Sleep(2 * time.Second)
	}

	// Final check proves both actual and desired emptiness without more recovery.
	forma, err := h.client.ExtractResources("managed:true")
	require.NoError(t, err, "ResetAgentState: final managed inventory read")
	if forma != nil && len(forma.Resources) > 0 {
		for _, res := range forma.Resources {
			t.Logf("  remaining resource: %s (nativeID=%s, stack=%s)", res.Label, res.NativeID, res.Stack)
		}
		require.Fail(t, "ResetAgentState: inventory not empty after %d cleanup attempts", maxCleanupAttempts)
	}

	desired := h.extractRemainingDesiredState(t)
	require.True(t, desired == nil || len(desired.Resources) == 0, "ResetAgentState: desired resources remain after %d cleanup attempts", maxCleanupAttempts)

	// Phase 3: Best-effort cleanup of out-of-band leftovers.
	// Note: stale ResourceUpdaters from a prior rapid iteration may create
	// cloud resources AFTER this cleanup (see checkResourceInvariantsWithRetry).
	h.resetOutOfBandState(t)
}

// clearDesiredStateBeforeDestroy submits a complete empty reconcile across all
// surviving managed stacks. This deletes live resources and withdraws failed
// desired-only creates without requiring their references to be recoverable.
func (h *TestHarness) clearDesiredStateBeforeDestroy(t *testing.T) {
	t.Helper()
	response, err := h.submitEmptyDesiredScope()
	require.NoError(t, err, "ResetAgentState: clear complete desired scope before destroy")
	if response == nil || !response.Simulation.ChangesRequired {
		return
	}
	command := h.WaitForCommandDone(response.CommandID, resetTimeout)
	require.Equal(t, "Success", command.State, "ResetAgentState: desired withdrawal must complete before leftover cleanup")
	t.Log("ResetAgentState: cleared surviving desired resources")
}

func (h *TestHarness) submitEmptyDesiredScope() (*apimodel.SubmitCommandResponse, error) {
	var lastErr error
	for range maxCleanupAttempts {
		stacks, err := h.client.ListStacks()
		if err != nil {
			return nil, err
		}
		empty := &pkgmodel.Forma{}
		for _, stack := range stacks {
			if stack.Label != "$unmanaged" {
				empty.Stacks = append(empty.Stacks, pkgmodel.Stack{Label: stack.Label})
			}
		}
		if len(empty.Stacks) == 0 {
			return nil, nil
		}
		// Force is confined to reset's isolated stacks. Refresh the complete
		// scope if asynchronous retirement invalidates selection or admission.
		response, err := h.client.ApplyForma(empty, pkgmodel.FormaApplyModeReconcile, false, clientID, true)
		if err == nil {
			return response, nil
		}
		var stale *apimodel.ErrorResponse[apimodel.DriftResolutionError]
		var retired *apimodel.ErrorResponse[apimodel.FormaEmptyStackRejectedError]
		retry := errors.As(err, &stale) && stale.Data.Code == "stale-review"
		if errors.As(err, &retired) && len(retired.Data.EmptyStacks) > 0 {
			retry = true
			for _, label := range retired.Data.EmptyStacks {
				selected := false
				for _, stack := range empty.Stacks {
					if stack.Label == label {
						selected = true
						break
					}
				}
				if !selected {
					retry = false
					break
				}
			}
		}
		if !retry {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("reset desired scope did not stabilize after %d attempts: %w", maxCleanupAttempts, lastErr)
}

// extractRemainingDesiredState reads all surviving managed stacks as one scope.
func (h *TestHarness) extractRemainingDesiredState(t *testing.T) *pkgmodel.Forma {
	t.Helper()
	desired, err := h.readRemainingDesiredScope()
	require.NoError(t, err, "ResetAgentState: extract complete surviving desired state")
	return desired
}

func (h *TestHarness) readRemainingDesiredScope() (*pkgmodel.Forma, error) {
	var lastErr error
	for range maxCleanupAttempts {
		stacks, err := h.client.ListStacks()
		if err != nil {
			return nil, err
		}
		var selectors []string
		for _, stack := range stacks {
			if stack.Label != "$unmanaged" {
				selectors = append(selectors, fmt.Sprintf("stack:%q", stack.Label))
			}
		}
		if len(selectors) == 0 {
			return nil, nil
		}
		sort.Strings(selectors)
		desired, err := h.client.ExtractDesiredStacks(strings.Join(selectors, " "))
		if err == nil {
			return desired, nil
		}
		var invalid *apimodel.ErrorResponse[apimodel.InvalidQueryError]
		retry := false
		if errors.As(err, &invalid) {
			for _, stack := range stacks {
				if stack.Label != "$unmanaged" && invalid.Data.Reason == fmt.Sprintf("managed stack %q does not exist", stack.Label) {
					retry = true
					break
				}
			}
		}
		if !retry {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("reset desired extraction scope did not stabilize after %d attempts: %w", maxCleanupAttempts, lastErr)
}

// resetOutOfBandState clears everything a previous iteration's out-of-band
// activity can leave behind, so each iteration starts from a clean slate:
//
//   - cloud entries with no managed inventory row: a partially-failed command
//     can leave resources in the cloud that were never persisted, and an
//     out-of-band create the iteration never discovered stays cloud-only. With
//     discovery live, a leftover would otherwise be ingested next iteration as
//     an unexpected unmanaged resource.
//   - unmanaged inventory rows: discovery ingests out-of-band resources into
//     the $unmanaged stack, and the managed-only destroy above cannot remove
//     them. Their cloud entries were just swept, so a forced sync absorbs the
//     deletions and drops the rows.
func (h *TestHarness) resetOutOfBandState(t *testing.T) {
	t.Helper()
	h.cleanupOrphanedCloudState(t, nil)

	const maxPurgeAttempts = 3
	for attempt := range maxPurgeAttempts {
		_, unmanaged, err := h.extractManagedAndUnmanagedInventory()
		if err != nil {
			t.Logf("resetOutOfBandState: could not read unmanaged inventory: %v", err)
			return
		}
		if len(unmanaged) == 0 {
			return
		}
		baseline := h.SyncCommandBaseline()
		if err := h.client.ForceSync(); err != nil {
			t.Logf("resetOutOfBandState: ForceSync failed: %v", err)
			return
		}
		if _, ok := h.WaitForSyncCommandAfter(baseline, 10*time.Second, 30*time.Second); !ok {
			t.Logf("resetOutOfBandState: no sync command observed (attempt %d)", attempt+1)
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			_, unmanaged, err = h.extractManagedAndUnmanagedInventory()
			if err == nil && len(unmanaged) == 0 {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
	_, unmanaged, _ := h.extractManagedAndUnmanagedInventory()
	for _, res := range unmanaged {
		t.Logf("  remaining unmanaged resource: %s (nativeID=%s)", res.Label, res.NativeID)
	}
	require.Fail(t, "ResetAgentState: unmanaged inventory not empty after purge attempts")
}

// cleanupOrphanedCloudState removes cloud state entries that have no
// corresponding resource in the agent's inventory. Returns the number of
// orphans cleaned up. These orphans can arise when a partially-failed command
// leaves resources in the cloud that were never persisted to inventory (e.g.
// a sibling failed after the plugin created the resource but before the
// ResourcePersister stored it).
//
// spareNativeIDs names cloud entries that are not in inventory by design and
// must survive the sweep: out-of-band unmanaged resources the model tracks
// and expects discovery to ingest later. ResetAgentState passes nil (a new
// iteration starts clean); mid-iteration callers pass the model's tracked
// set, or the sweep would delete resources a later discovery is expected to
// find.
func (h *TestHarness) cleanupOrphanedCloudState(t *testing.T, spareNativeIDs map[string]bool) int {
	t.Helper()

	cloudState, err := h.TryGetCloudStateSnapshot()
	if err != nil || len(cloudState) == 0 {
		return 0
	}

	// Build set of native IDs in inventory
	forma, err := h.client.ExtractResources("managed:true")
	inventoryNativeIDs := make(map[string]bool)
	if err == nil && forma != nil {
		for _, res := range forma.Resources {
			if res.NativeID != "" {
				inventoryNativeIDs[res.NativeID] = true
			}
		}
	}

	// Delete cloud state entries not in inventory
	cleaned := 0
	for nativeID := range cloudState {
		if spareNativeIDs[nativeID] {
			continue
		}
		if !inventoryNativeIDs[nativeID] {
			h.DeleteCloudState(t, nativeID)
			t.Logf("ResetAgentState: cleaned up orphaned cloud resource %s", nativeID)
			cleaned++
		}
	}
	return cleaned
}

// waitForAllCommandsTerminal polls until no command is in a non-terminal
// state. This prevents the next rapid iteration from racing with leftover
// commands from a prior iteration or with background scheduler commands
// (sync, discovery, auto-reconcile, stack expiry).
//
// It reads the agent's datastore rather than the command-status API on
// purpose: the API shows only user-initiated commands, so an API-based check
// would declare quiescence while a scheduler command is still mid-flight —
// exactly the commands that conflict with cleanup.
func (h *TestHarness) waitForAllCommandsTerminal(t *testing.T, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		inFlight, err := h.nonTerminalCommandsFromDB()
		if err == nil && len(inFlight) == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Log which commands are still running for diagnostics.
	inFlight, err := h.nonTerminalCommandsFromDB()
	if err != nil {
		t.Logf("waitForAllCommandsTerminal: could not read in-flight commands: %v", err)
	}
	for _, stuck := range inFlight {
		cmd, err := h.commandFromDB(stuck.CommandID)
		if err != nil || cmd == nil {
			t.Logf("waitForAllCommandsTerminal: stuck command %s state=%s command=%s",
				stuck.CommandID, stuck.State, stuck.Command)
			continue
		}
		t.Logf("waitForAllCommandsTerminal: stuck command %s state=%s command=%s resourceUpdates=%d",
			cmd.CommandID, cmd.State, cmd.Command, len(cmd.ResourceUpdates))
		for _, ru := range cmd.ResourceUpdates {
			t.Logf("  resource %s (%s/%s) operation=%s state=%s",
				ru.ResourceID, ru.StackName, ru.ResourceLabel, ru.Operation, ru.State)
		}
	}
	require.Fail(t, "ResetAgentState: timed out waiting for all commands to reach terminal state")
}

// ExecuteOperation dispatches a single operation via the appropriate channel
// (REST API or Ergo) and updates the state model accordingly.
func (h *TestHarness) ExecuteOperation(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()
	h.reconcileCompletedAcceptedCommands(t, model)
	h.drainExpiredTTLStacks(t, model)

	switch op.Kind {
	case OpApply:
		h.executeApply(t, op, model)
	case OpDestroy:
		h.executeDestroy(t, op, model)
	case OpTriggerSync:
		h.executeTriggerSync(t, model)
	case OpTriggerDiscovery:
		h.executeTriggerDiscovery(t, model)
	case OpVerifyState:
		// Skip invariant check when commands are in flight — cloud state
		// and inventory are transiently inconsistent during execution.
		if len(model.AcceptedCommands) > 0 {
			t.Logf("[op %d] VerifyState skipped (accepted commands in flight)", op.SequenceNum)
		} else {
			h.AssertAllInvariants(t, model)
		}
	case OpCloudModify:
		h.executeCloudModify(t, op, model)
	case OpCloudObserve:
		h.executeManagedCloudObserve(t, op, model)
	case OpCloudDelete:
		h.executeCloudDelete(t, op, model)
	case OpCloudCreate:
		h.executeCloudCreate(t, op, model)
	case OpForceReconcile:
		h.executeForceReconcile(t, op, model)
	case OpSetTTLPolicy:
		h.executeSetTTLPolicy(t, op, model)
	case OpCheckTTL:
		h.executeCheckTTL(t, op, model)
	case OpCancel:
		h.executeCancel(t, op, model)
	case OpCrashAgent:
		h.executeCrashAgent(t, model)
	default:
		t.Fatalf("unknown operation kind: %d", op.Kind)
	}
}

// reconcileCompletedAcceptedCommands folds any already-terminal accepted commands
// into the model before we submit more work. This keeps later snapshots from
// being taken against stale optimistic state from older commands.
func (h *TestHarness) reconcileCompletedAcceptedCommands(t *testing.T, model *StateModel) {
	t.Helper()
	if model == nil || len(model.AcceptedCommands) == 0 {
		return
	}

	// Capture authoritative slots before processing any commands. These were
	// set by TTL destroy or similar operations outside this loop. Commands
	// processed here should not override them (their outcomes are stale for
	// those slots). We capture once so that authoritative flags set by
	// commands WITHIN this loop don't affect later commands in the same loop.
	// Collect completed commands and remaining pending ones.
	type completedCmd struct {
		ac  AcceptedCommand
		cmd apimodel.Command
	}
	var completed []completedCmd
	remaining := make([]AcceptedCommand, 0, len(model.AcceptedCommands))
	for _, ac := range model.AcceptedCommands {
		// Scheduler commands are absent from the user-command API. Use the
		// same persisted outcomes as the final drain for every accepted command.
		cmd, err := h.commandFromDB(ac.CommandID)
		if err != nil || cmd == nil {
			remaining = append(remaining, ac)
			continue
		}

		h.ObserveCommandState(t, cmd.CommandID, cmd.State)
		if cmd.State != "Success" && cmd.State != "Failed" && cmd.State != "Canceled" {
			remaining = append(remaining, ac)
			continue
		}

		completed = append(completed, completedCmd{ac: ac, cmd: *cmd})
	}

	// Process completed commands in REVERSE order (most recent first) so
	// later command outcomes take precedence over earlier ones. This matches
	// DrainPendingCommands' reverse-order processing.
	corrected := make(map[struct{ stackIdx, slotIdx int }]bool)
	for i := len(completed) - 1; i >= 0; i-- {
		cc := completed[i]
		t.Logf("reconcileCompletedAcceptedCommands: command %s completed early (state=%s)", cc.ac.CommandID, cc.cmd.State)
		correctModelFromCommandOutcome(t, &cc.cmd, model, model.Pool, cc.ac.Snapshots, corrected, cc.ac.IsReconcile, cc.ac.SupersededSlots, cc.ac.Rename)
	}

	model.AcceptedCommands = remaining
}

// AssertAllInvariants queries the agent inventory and cloud state, then checks
// all correctness invariants across all managed resources. If a model is
// provided, also verifies that the model's expected resource states match
// the actual inventory.
func (h *TestHarness) AssertAllInvariants(t *testing.T, model ...*StateModel) {
	t.Helper()

	var violations []Violation

	// Phase 1: Wait for all commands to reach a terminal state.
	// This must happen before the resource invariant check because in-flight
	// commands can create resources in the plugin (cloud state) before the
	// command completes and the resource is persisted to inventory.
	cmdViolations := h.waitAndCheckCommandCompleteness(t, 60*time.Second)
	violations = append(violations, cmdViolations...)

	// Phase 2: Wait for ResourcePersister to finish.
	// Commands reach terminal state when the ChangesetExecutor marks them
	// done, but the ResourcePersister processes persist messages from
	// ResourceUpdaters asynchronously. Poll until inventory stabilises.
	h.waitForInventoryStabilization(t, 5*time.Second)
	if len(model) > 0 && model[0] != nil {
		h.waitForUnmanagedInventoryExpectations(t, model[0], 5*time.Second)
	}

	// Build the ignore set from the model's tracked unmanaged resources.
	// These are expected to exist in the cloud but NOT in inventory.
	var ignoreNativeIDs map[string]bool
	if len(model) > 0 && model[0] != nil {
		ignoreNativeIDs = model[0].UnmanagedPresentInCloudNativeIDs()
	}

	// Phase 3: Check resource invariants with retry.
	// Stale ResourceUpdaters from prior iterations can complete after
	// ResetAgentState, creating cloud resources that haven't been persisted
	// to inventory yet. When orphans are found, we clean them up and
	// re-check. If the orphan persists across retries, it's a real bug.
	resourceViolations := h.checkResourceInvariantsWithRetry(t, ignoreNativeIDs, model...)
	violations = append(violations, resourceViolations...)
	if opLog, err := h.TryGetOperationLog(); err == nil {
		violations = append(violations, CheckOperationLogInvariants(opLog)...)
	} else if h.strictMode {
		require.NoError(t, err, "GetOperationLog should succeed in strict mode")
	} else {
		t.Logf("checkOperationLogInvariants: skipping operation log assertions: %v", err)
	}

	// Phase 4: Check model vs inventory consistency.
	if len(model) > 0 && model[0] != nil {
		managedInventory, unmanagedInventory, err := h.extractManagedAndUnmanagedInventory()
		var inventory []pkgmodel.Resource
		if err == nil {
			inventory = managedInventory
		}
		modelViolations := CheckModelVsInventory(model[0], inventory)
		modelViolations = append(modelViolations, CheckUnmanagedModelVsInventory(model[0], unmanagedInventory)...)
		if len(modelViolations) > 0 {
			t.Logf("MODEL MISMATCH DEBUG: inventory has %d resources", len(inventory))
			for _, res := range inventory {
				t.Logf("  inventory: stack=%s label=%s type=%s nativeID=%s", res.Stack, res.Label, res.Type, res.NativeID)
			}
			for _, v := range modelViolations {
				t.Logf("  violation: %s", v.Message)
			}
		}
		violations = append(violations, modelViolations...)
	}

	// Violations detected while correcting the model from command outcomes
	// (identity changes, dropped renames) surface here.
	if len(model) > 0 && model[0] != nil {
		violations = append(violations, model[0].PendingViolations...)
		model[0].PendingViolations = nil
	}

	for _, v := range violations {
		t.Logf("invariant violation: %s", v.Message)
	}
	require.Empty(t, violations, "no invariant violations expected")
}

// checkResourceInvariantsWithRetry checks resource invariants, and on orphan
// violations cleans up the orphans and retries. Stale ResourceUpdaters from
// prior rapid iterations can create cloud resources after ResetAgentState;
// these resolve themselves once the stale operations complete and the cloud
// entries are cleaned. Genuine invariant bugs persist across retries.
func (h *TestHarness) checkResourceInvariantsWithRetry(t *testing.T, ignoreNativeIDs map[string]bool, model ...*StateModel) []Violation {
	t.Helper()

	const maxRetries = 3

	for attempt := range maxRetries {
		managedInventory, unmanagedInventory, err := h.extractManagedAndUnmanagedInventory()
		require.NoError(t, err, "ExtractResources should not error")
		inventory := append(append([]pkgmodel.Resource{}, managedInventory...), unmanagedInventory...)

		cloudState, csErr := h.TryGetCloudStateSnapshot()
		if csErr != nil {
			// Agent's actor system may have crashed (e.g. supervisor restart
			// intensity exceeded). Restart the agent and retry.
			if h.strictMode {
				require.NoError(t, csErr, "cloud state should be available in strict mode")
				return nil
			}
			t.Logf("checkResourceInvariants: cloud state unavailable (%v), restarting agent (attempt %d)", csErr, attempt+1)
			h.KillAgent(t)
			h.RestartAgent(t, 30*time.Second)
			continue
		}
		resourceViolations := CheckInvariants(inventory, cloudState, ignoreNativeIDs)
		// RFC-0041: also assert rename invariants whenever the model has
		// recorded a rename. The check is a no-op when no PreviousLabel is
		// set anywhere; cheap to run unconditionally.
		if len(model) > 0 && model[0] != nil {
			resourceViolations = append(resourceViolations, CheckRenameInvariants(model[0], inventory)...)
		}

		if len(resourceViolations) == 0 {
			return nil
		}

		// Check if all violations are orphaned resources (cloud-only).
		// Orphans from stale operations can be cleaned up and retried.
		// Non-orphan violations (phantom, property mismatch) are real bugs.
		allOrphans := true
		for _, v := range resourceViolations {
			if v.Kind != ViolationOrphanedResource {
				allOrphans = false
				break
			}
		}

		if !allOrphans || attempt == maxRetries-1 || h.strictMode {
			// Either non-orphan violations found or retries exhausted.
			t.Logf("INVARIANT DEBUG: inventory has %d resources, cloud has %d entries (attempt %d)", len(inventory), len(cloudState), attempt+1)
			for _, res := range inventory {
				t.Logf("  inventory: label=%s type=%s nativeID=%s stack=%s", res.Label, res.Type, res.NativeID, res.Stack)
			}
			for nativeID, entry := range cloudState {
				t.Logf("  cloud: nativeID=%s type=%s", nativeID, entry.ResourceType)
			}
			return resourceViolations
		}

		// All violations are orphans — likely stale operations completing.
		// Clean up and wait before retrying.
		t.Logf("checkResourceInvariants: found %d orphans (attempt %d), cleaning up and retrying", len(resourceViolations), attempt+1)
		h.cleanupOrphanedCloudState(t, ignoreNativeIDs)
		time.Sleep(3 * time.Second)
	}

	return nil // unreachable
}

func (h *TestHarness) extractManagedAndUnmanagedInventory() ([]pkgmodel.Resource, []pkgmodel.Resource, error) {
	managedForma, err := h.client.ExtractResources("managed:true")
	if err != nil {
		return nil, nil, err
	}
	unmanagedForma, err := h.client.ExtractResources("managed:false")
	if err != nil {
		return nil, nil, err
	}

	var managed []pkgmodel.Resource
	if managedForma != nil {
		managed = managedForma.Resources
	}
	var unmanaged []pkgmodel.Resource
	if unmanagedForma != nil {
		unmanaged = unmanagedForma.Resources
	}
	return managed, unmanaged, nil
}

// waitAndCheckCommandCompleteness polls until all commands from this client are
// in a terminal state, returning any remaining violations if the deadline expires.
//
// The query is spelled out as `client:me` rather than left empty: this check
// is about the commands this client submitted, and an empty query means
// something else entirely (the agent's whole command history, or a single
// most-recent command, depending on scope). A client that has submitted
// nothing yields an empty result, which is vacuously terminal.
func (h *TestHarness) waitAndCheckCommandCompleteness(t *testing.T, timeout time.Duration) []Violation {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		statusResp, err := h.client.GetFormaCommandsStatus("client:me", clientID, 100, apimodel.CommandScopeAgent)
		if err != nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}

		var commands []CommandState
		for _, cmd := range statusResp.Commands {
			commands = append(commands, CommandState{
				ID:    cmd.CommandID,
				State: cmd.State,
			})
		}

		cmdViolations := CheckCommandCompleteness(commands)
		if len(cmdViolations) == 0 {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Timed out — dump details of stuck commands for diagnosis
	statusResp, err := h.client.GetFormaCommandsStatus("client:me", clientID, 100, apimodel.CommandScopeAgent)
	if err != nil {
		return nil // Can't query commands — assume terminal
	}

	var commands []CommandState
	for _, cmd := range statusResp.Commands {
		commands = append(commands, CommandState{
			ID:    cmd.CommandID,
			State: cmd.State,
		})
		if cmd.State != "Success" && cmd.State != "Failed" && cmd.State != "Canceled" {
			t.Logf("STUCK COMMAND DETAILS: id=%s command=%s state=%s", cmd.CommandID, cmd.Command, cmd.State)
			for _, ru := range cmd.ResourceUpdates {
				t.Logf("  resource_update: label=%s op=%s state=%s stack=%s err=%s",
					ru.ResourceLabel, ru.Operation, ru.State, ru.StackName, ru.ErrorMessage)
			}
			for _, su := range cmd.StackUpdates {
				t.Logf("  stack_update: label=%s op=%s state=%s err=%s",
					su.StackLabel, su.Operation, su.State, su.ErrorMessage)
			}
		}
	}
	return CheckCommandCompleteness(commands)
}

// waitForInventoryStabilization polls the agent's inventory until the resource
// count stops changing, indicating that the ResourcePersister has finished
// processing all async persist messages.
//
// The ResourcePersister processes messages asynchronously after the
// ChangesetExecutor marks the command terminal. There can be a gap between
// "command done" and "persist completed", so we first give it a minimum grace
// period, then require several consecutive stable readings.
func (h *TestHarness) waitForInventoryStabilization(t *testing.T, timeout time.Duration) {
	t.Helper()

	const (
		pollInterval   = 150 * time.Millisecond
		gracePeriod    = 500 * time.Millisecond
		requiredStable = 3
	)

	// Give the ResourcePersister time to start processing before polling.
	time.Sleep(gracePeriod)

	deadline := time.Now().Add(timeout - gracePeriod)
	lastFingerprint := ""
	stableCount := 0

	for time.Now().Before(deadline) {
		managedInventory, unmanagedInventory, err := h.extractManagedAndUnmanagedInventory()
		fingerprint := ""
		if err == nil {
			fingerprint = inventoryFingerprint(managedInventory, unmanagedInventory)
		}

		if fingerprint == lastFingerprint {
			stableCount++
			if stableCount >= requiredStable {
				return
			}
		} else {
			stableCount = 0
		}
		lastFingerprint = fingerprint
		time.Sleep(pollInterval)
	}

	t.Logf("waitForInventoryStabilization: timed out after %v", timeout)
}

// inventoryFingerprint creates a stable string fingerprint of the inventory
// including properties, so stabilization detects property updates (not just
// count changes).
func inventoryFingerprint(managed []pkgmodel.Resource, unmanaged []pkgmodel.Resource) string {
	var b strings.Builder
	for _, r := range managed {
		fmt.Fprintf(&b, "%s/%s:%s:%s|", r.Stack, r.Label, r.NativeID, string(r.Properties))
	}
	b.WriteString("||")
	for _, r := range unmanaged {
		fmt.Fprintf(&b, "%s/%s:%s:%s|", r.Stack, r.Label, r.NativeID, string(r.Properties))
	}
	return b.String()
}

func (h *TestHarness) waitForUnmanagedInventoryExpectations(t *testing.T, model *StateModel, timeout time.Duration) bool {
	t.Helper()
	if model == nil {
		return true
	}

	hasExpected := false
	for _, res := range model.UnmanagedResources {
		if res.PresentInInventory {
			hasExpected = true
			break
		}
	}
	if !hasExpected {
		return true
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, unmanagedInventory, err := h.extractManagedAndUnmanagedInventory()
		if err == nil && len(CheckUnmanagedModelVsInventory(model, unmanagedInventory)) == 0 {
			return true
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Logf("waitForUnmanagedInventoryExpectations: timed out after %v", timeout)
	return false
}

// applyCommandOutcomeToModel uses per-resource-update status from a completed
// command to apply exact state changes to the model.
//
// For each ResourceUpdate in the command:
//   - Success + create → resource exists
//   - Success + delete → resource does not exist
//   - Success + update → resource exists (with updated properties)
//   - Failed/Canceled/Rejected → no change (resource keeps its previous state)
//
// Returns true if all resource updates succeeded, false if any failed.
func applyCommandOutcomeToModel(t *testing.T, cmd *apimodel.Command, model *StateModel, pool *ResourcePool) bool {
	t.Helper()

	allSuccess := true
	resolve := func(ru apimodel.ResourceUpdate) (int, int) { return resolveResourceUpdateSlot(model, pool, ru) }
	for _, ru := range orderedResourceUpdates(cmd.ResourceUpdates, pool, resolve) {
		// Find the stack index by matching StackName to stack labels.
		stackIdx := -1
		for i, s := range model.Stacks {
			if s.Label == ru.StackName {
				stackIdx = i
				break
			}
		}
		if stackIdx == -1 {
			continue // stack not tracked in model
		}

		// Find the slot index by resource label.
		slotIdx := -1
		for idx := range model.Stack(stackIdx).Resources {
			var label string
			if pool != nil {
				label = pool.LabelForStack(model.Stack(stackIdx).Label, idx)
			} else {
				label = resourceLabelForStack(model.Stack(stackIdx).Label, idx)
			}
			if label == ru.ResourceLabel {
				slotIdx = idx
				break
			}
		}
		if slotIdx == -1 {
			continue // resource not tracked in model
		}

		if ru.State != "Success" {
			allSuccess = false
			continue // no state change on failure
		}

		switch ru.Operation {
		case "create":
			props := ""
			if ru.Properties != nil {
				props = model.NormalizePropertiesForResource(stackIdx, slotIdx, string(ru.Properties))
			}
			model.ApplyCreated(stackIdx, []int{slotIdx}, props)
			model.SetNativeID(stackIdx, slotIdx, ru.NativeID)
		case "delete":
			model.ApplyDestroyed(stackIdx, []int{slotIdx})
			model.ClearNativeID(stackIdx, slotIdx)
		case "update":
			// applyCommandOutcomeToModel is used by SetupStacks and
			// ForceCheckTTLAndWait — both use reconcile mode.
			if ru.Properties != nil {
				props := model.NormalizePropertiesForResource(stackIdx, slotIdx, string(ru.Properties))
				model.ApplyCreated(stackIdx, []int{slotIdx}, props)
			}
			model.SetNativeID(stackIdx, slotIdx, ru.NativeID)
		case "read":
			// Sync reads don't change model state.
		}
	}

	return allSuccess
}

func resolveResourceUpdateSlot(model *StateModel, pool *ResourcePool, ru apimodel.ResourceUpdate) (int, int) {
	stackIdx := -1
	for i, s := range model.Stacks {
		if s.Label == ru.StackName {
			stackIdx = i
			break
		}
	}
	if stackIdx == -1 {
		return -1, -1
	}

	// Use LabelForResource so a slot renamed via OpRename matches against the
	// resource update's current label rather than the slot's index-derived
	// default. Without this a post-rename outcome (destroy of renamed-X,
	// update on renamed-X, etc.) never finds its slot and the model fails to
	// transition.
	slotIdx := -1
	for idx := range model.Stack(stackIdx).Resources {
		if model.LabelForResource(stackIdx, idx) == ru.ResourceLabel {
			slotIdx = idx
			break
		}
	}
	return stackIdx, slotIdx
}

func operationLogWindow(entries []testcontrol.OperationLogEntry, start int) []testcontrol.OperationLogEntry {
	if start <= 0 {
		return entries
	}
	if start >= len(entries) {
		return nil
	}
	return entries[start:]
}

func hasOperationLogActivity(entries []testcontrol.OperationLogEntry) bool {
	return len(entries) > 0
}

func (h *TestHarness) currentOperationLogSize(t *testing.T) int {
	t.Helper()
	entries, err := h.TryGetOperationLog()
	if err != nil {
		t.Logf("currentOperationLogSize: proceeding without operation-log checkpoint: %v", err)
		return 0
	}
	return len(entries)
}

// resolveCommandResourceUpdateSlot resolves a resource update of one tracked
// command. The engine reports each update under the label the command
// declared, but a rename accepted after the command can change the slot's
// current label before this outcome is folded. When the current label does
// not match, fall back to the label the command declared for the slot: the
// rename's new label for the slot it renamed, otherwise the label recorded in
// the command's pre-submission snapshot.
func resolveCommandResourceUpdateSlot(model *StateModel, pool *ResourcePool, ru apimodel.ResourceUpdate, snapshots []ResourceSnapshot, rename *PendingRename) (int, int) {
	stackIdx, slotIdx := resolveResourceUpdateSlot(model, pool, ru)
	if stackIdx == -1 || slotIdx != -1 {
		return stackIdx, slotIdx
	}
	if rename != nil && rename.StackIndex == stackIdx && rename.NewLabel == ru.ResourceLabel {
		return stackIdx, rename.SlotIndex
	}
	for _, snap := range snapshots {
		if snap.StackIndex != stackIdx {
			continue
		}
		label := snap.DeclaredLabel
		if label == "" {
			label = snap.CurrentLabel
		}
		if label == "" {
			label = model.DefaultLabelForResource(snap.StackIndex, snap.SlotIndex)
		}
		if label == ru.ResourceLabel {
			return stackIdx, snap.SlotIndex
		}
	}
	// An update for a slot outside the snapshots (an implicit reconcile
	// delete) carries the slot's label at submission. When a later rename
	// moved the slot off that label, match a label it carried before: the old
	// label of a still-tracked rename (one per hop), its previous label, or
	// its default label.
	for _, ac := range model.AcceptedCommands {
		if ac.Rename != nil && ac.Rename.StackIndex == stackIdx && ac.Rename.OldLabel == ru.ResourceLabel {
			return stackIdx, ac.Rename.SlotIndex
		}
	}
	for idx, res := range model.Stack(stackIdx).Resources {
		if res != nil && res.CurrentLabel != "" &&
			(res.PreviousLabel == ru.ResourceLabel || model.DefaultLabelForResource(stackIdx, idx) == ru.ResourceLabel) {
			return stackIdx, idx
		}
	}
	return stackIdx, -1
}

// ownsSlotLabel reports whether the command may roll the slot's labels back
// to its snapshot: only when its own rename targets the slot and the slot
// still carries that rename's label. A label set by a later rename is not
// undone by an older command's failure.
func ownsSlotLabel(rename *PendingRename, res *ExpectedResource, stackIdx, slotIdx int) bool {
	return rename != nil && res != nil && rename.StackIndex == stackIdx && rename.SlotIndex == slotIdx &&
		res.CurrentLabel == rename.NewLabel
}

func orderedResourceUpdates(updates []apimodel.ResourceUpdate, pool *ResourcePool, resolve func(apimodel.ResourceUpdate) (int, int)) []apimodel.ResourceUpdate {
	ordered := append([]apimodel.ResourceUpdate(nil), updates...)
	sort.SliceStable(ordered, func(i, j int) bool {
		stackI, slotI := resolve(ordered[i])
		stackJ, slotJ := resolve(ordered[j])
		if stackI != stackJ {
			return stackI < stackJ
		}

		depthI := 0
		depthJ := 0
		if pool != nil {
			if slotI >= 0 {
				depthI = len(pool.AncestryChain(slotI))
			}
			if slotJ >= 0 {
				depthJ = len(pool.AncestryChain(slotJ))
			}
		}

		deleteI := ordered[i].Operation == "delete"
		deleteJ := ordered[j].Operation == "delete"
		if deleteI != deleteJ {
			return !deleteI
		}
		if depthI != depthJ {
			if deleteI {
				return depthI > depthJ
			}
			return depthI < depthJ
		}
		return false
	})
	return ordered
}

func requestedSlotRefs(stackIdx int, resourceIDs []int) []ResourceSlotRef {
	refs := make([]ResourceSlotRef, 0, len(resourceIDs))
	for _, id := range resourceIDs {
		refs = append(refs, ResourceSlotRef{StackIndex: stackIdx, SlotIndex: id})
	}
	return refs
}

// applyReconcileGuarantee enforces the reconcile invariant: after a successful
// reconcile on a stack, ONLY the resources listed in reconcileIDs should exist.
// Resources not in reconcileIDs are marked as NotExist. This handles the case
// where resources were already destroyed before the reconcile ran, so no delete
// operation appears in the command response.
func applyReconcileGuarantee(model *StateModel, stackIdx int, reconcileIDs []int) {
	inReconcile := make(map[int]bool, len(reconcileIDs))
	for _, id := range reconcileIDs {
		inReconcile[id] = true
	}
	stack := model.Stack(stackIdx)
	for idx := range stack.Resources {
		if !inReconcile[idx] {
			model.ApplyDestroyed(stackIdx, []int{idx})
		}
	}
}

// correctModelFromCommandOutcome corrects optimistic model predictions using
// the actual per-resource-update outcomes from the command API response.
//
// Strategy: revert ALL snapshotted slots to their pre-command state, then
// re-apply only the successful resource updates. This handles cascade
// predictions (where descendants may not appear in the command's resource
// updates at all if the parent failed before they were attempted).
// correctModelFromCommandOutcome adjusts the model based on the actual
// command outcome. Commands are processed in reverse order (most recent
// first) by DrainPendingCommands. The corrected map tracks which resources
// have already been corrected by a later command — earlier commands skip
// those resources so the latest outcome wins.
func correctModelFromCommandOutcome(t *testing.T, cmd *apimodel.Command, model *StateModel, pool *ResourcePool, snapshots []ResourceSnapshot, corrected map[struct{ stackIdx, slotIdx int }]bool, isReconcile bool, superseded map[ResourceSlotRef]bool, rename *PendingRename) {
	t.Helper()

	if cmd == nil {
		return
	}

	type slotKey = struct{ stackIdx, slotIdx int }

	// RFC-0041: a successful command that carried a rename overlay must have
	// performed it as an in-place UPDATE of the existing resource at its new
	// label. A destroy+recreate shows up as a create RU at the new label
	// instead, and a dropped alias makes the engine treat the new label as a
	// brand-new resource (also a create). Identity stability of the update
	// itself (NativeID/KSUID unchanged) is checked in the update case below.
	if rename != nil && cmd.State == "Success" {
		found := false
		for _, ru := range cmd.ResourceUpdates {
			if ru.State == "Success" && ru.Operation == "update" && ru.ResourceLabel == rename.NewLabel {
				found = true
				break
			}
		}
		if !found {
			model.AddPendingViolation(Violation{
				Kind: ViolationRenameRecreatedResource,
				Message: fmt.Sprintf(
					"command %s succeeded but contains no update RU at the renamed label %q (was %q, stack %s) — the rename was dropped or executed as destroy+recreate",
					cmd.CommandID, rename.NewLabel, rename.OldLabel, model.Stack(rename.StackIndex).Label,
				),
			})
		}
	}

	// Log all resource updates for debugging.
	t.Logf("correctModelFromCommandOutcome: cmd=%s state=%s has %d snapshots, %d resource updates",
		cmd.CommandID, cmd.State, len(snapshots), len(cmd.ResourceUpdates))
	resolve := func(ru apimodel.ResourceUpdate) (int, int) {
		return resolveCommandResourceUpdateSlot(model, pool, ru, snapshots, rename)
	}
	ordered := orderedResourceUpdates(cmd.ResourceUpdates, pool, resolve)
	for _, ru := range ordered {
		t.Logf("  ru: label=%s stack=%s op=%s state=%s cascade=%v",
			ru.ResourceLabel, ru.StackName, ru.Operation, ru.State, ru.IsCascade)
	}

	// Build a lookup from (stackIdx, slotIdx) → snapshot for reverting.
	snapBySlot := make(map[slotKey]ResourceSnapshot, len(snapshots))
	for _, snap := range snapshots {
		snapBySlot[slotKey{snap.StackIndex, snap.SlotIndex}] = snap
	}

	// Process each resource update in the command response.
	for _, ru := range ordered {
		stackIdx, slotIdx := resolve(ru)
		if stackIdx == -1 || slotIdx == -1 {
			continue
		}

		key := slotKey{stackIdx, slotIdx}

		// Skip slots whose outcome in this command was superseded by a later
		// event (a TTL destroy observed outside the drain's command list).
		if superseded[ResourceSlotRef{StackIndex: stackIdx, SlotIndex: slotIdx}] {
			t.Logf("correctModelFromCommandOutcome: skipping stack=%s slot=%d (superseded by TTL destroy)",
				model.Stack(stackIdx).Label, slotIdx)
			delete(snapBySlot, key)
			continue
		}

		// Skip if a later command already corrected this resource.
		if corrected[key] {
			t.Logf("correctModelFromCommandOutcome: skipping stack=%s slot=%d (already corrected by later command)",
				model.Stack(stackIdx).Label, slotIdx)
			delete(snapBySlot, key)
			continue
		}

		if ru.State == "Success" {
			switch ru.Operation {
			case "create":
				// A delete can only succeed on an incarnation that already
				// existed, so a create RU carrying the NativeID a folded
				// delete removed predates that delete — regardless of which
				// command completed first. Folding it would resurrect a slot
				// the agent has already destroyed.
				if ru.NativeID != "" && model.DeletedNativeID(stackIdx, slotIdx) == ru.NativeID {
					t.Logf("correctModelFromCommandOutcome: skipping stale create stack=%s slot=%d (incarnation %s already deleted by a previously folded command)",
						model.Stack(stackIdx).Label, slotIdx, ru.NativeID)
					goto markDone
				}
				model.ClearAuthoritativeSlot(stackIdx, slotIdx)
				props := ""
				if ru.Properties != nil {
					props = model.NormalizePropertiesForResource(stackIdx, slotIdx, string(ru.Properties))
				}
				model.ApplyCreated(stackIdx, []int{slotIdx}, props)
				model.SetNativeID(stackIdx, slotIdx, ru.NativeID)
				model.SetKsuid(stackIdx, slotIdx, ru.ResourceID)
			case "delete":
				model.ApplyDestroyed(stackIdx, []int{slotIdx})
				model.MarkAuthoritativeSlot(stackIdx, slotIdx)
				model.SetDeletedNativeID(stackIdx, slotIdx, ru.NativeID)
				model.ClearNativeID(stackIdx, slotIdx)
				model.ClearKsuid(stackIdx, slotIdx)
			case "update":
				// Don't let updates override authoritative slots (e.g. TTL destroy).
				// Only creates can clear authoritative status.
				if model.IsAuthoritativeSlot(stackIdx, slotIdx) {
					goto markDone
				}
				// RFC-0041: an update never changes a resource's identity —
				// that would be replace semantics. Check before adopting the
				// RU's NativeID/KSUID so a rename that swapped the identity is
				// caught rather than absorbed.
				if tracked := model.GetNativeID(stackIdx, slotIdx); tracked != "" && ru.NativeID != "" && tracked != ru.NativeID {
					model.AddPendingViolation(Violation{
						Kind: ViolationRenameIdentityChanged,
						Message: fmt.Sprintf(
							"update RU for stack=%s label=%s changed NativeID %s → %s (cmd=%s)",
							ru.StackName, ru.ResourceLabel, tracked, ru.NativeID, cmd.CommandID,
						),
					})
				}
				if tracked := model.GetKsuid(stackIdx, slotIdx); tracked != "" && ru.ResourceID != "" && tracked != ru.ResourceID {
					model.AddPendingViolation(Violation{
						Kind: ViolationRenameIdentityChanged,
						Message: fmt.Sprintf(
							"update RU for stack=%s label=%s changed KSUID %s → %s (cmd=%s)",
							ru.StackName, ru.ResourceLabel, tracked, ru.ResourceID, cmd.CommandID,
						),
					})
				}
				// A successful update proves existence even if the optimistic
				// model predicted an earlier create would fail. Reverse-order
				// draining will skip that create after folding this update.
				// Authoritative deletions were excluded above.
				if res := model.Resource(stackIdx, slotIdx); res != nil {
					res.State = StateExists
				}
				if ru.Properties != nil {
					props := model.NormalizePropertiesForResource(stackIdx, slotIdx, string(ru.Properties))
					// A patch keeps what it does not declare. While no other
					// command or sync has moved the slot since submission, the
					// model still holds this command's prediction, and the
					// reported properties must keep all of it.
					if !isReconcile {
						if predicted, ok := model.PatchPrediction(cmd.CommandID, stackIdx, slotIdx); ok {
							if res := model.Resource(stackIdx, slotIdx); res != nil && res.Properties == predicted {
								if lost := patchLostData(predicted, props); lost != "" {
									model.AddPendingViolation(Violation{
										Kind: ViolationPatchLostData,
										Message: fmt.Sprintf(
											"patch update for stack=%s label=%s reported properties without %s (cmd=%s)\n  predicted %s\n  reported  %s",
											ru.StackName, ru.ResourceLabel, lost, cmd.CommandID, predicted, props,
										),
									})
								}
							}
						}
					}
					if res := model.Resource(stackIdx, slotIdx); res != nil {
						res.Properties = props
					}
				}
				model.SetNativeID(stackIdx, slotIdx, ru.NativeID)
				model.SetKsuid(stackIdx, slotIdx, ru.ResourceID)
			}
		} else {
			// Failed/Canceled — revert to pre-command snapshot state.
			// Don't revert authoritative slots (set by TTL destroy etc.)
			if model.IsAuthoritativeSlot(stackIdx, slotIdx) {
				t.Logf("correctModelFromCommandOutcome: skipping authoritative stack=%s slot=%d (ru.State=%s, op=%s)",
					model.Stack(stackIdx).Label, slotIdx, ru.State, ru.Operation)
				goto markDone
			}
			// A failed create produces no resource, so its terminal model state
			// is deterministically NotExist — independent of any pre-command
			// snapshot. Reverting to the snapshot here is wrong: in reverse-order
			// draining an older command's stale snapshot (still holding an
			// optimistic Exists) could otherwise overwrite a newer command's
			// correct NotExist and resurrect a resource that was never created.
			if ru.Operation == "create" {
				res := model.Resource(stackIdx, slotIdx)
				if res != nil && res.State != StateNotExist {
					t.Logf("correctModelFromCommandOutcome: forcing failed create stack=%s slot=%d to NotExist (ru.State=%s)",
						model.Stack(stackIdx).Label, slotIdx, ru.State)
					res.State = StateNotExist
					res.Properties = ""
				}
				// The failed create never persisted this command's rename.
				if snap, ok := snapBySlot[key]; ok && ownsSlotLabel(rename, res, stackIdx, slotIdx) {
					res.CurrentLabel = snap.CurrentLabel
					res.PreviousLabel = snap.PreviousLabel
				}
			} else if snap, ok := snapBySlot[key]; ok {
				res := model.Resource(stackIdx, slotIdx)
				ownRename := ownsSlotLabel(rename, res, stackIdx, slotIdx)
				if res != nil && (res.State != snap.State || res.Properties != snap.Properties ||
					(ownRename && (res.CurrentLabel != snap.CurrentLabel || res.PreviousLabel != snap.PreviousLabel))) {
					t.Logf("correctModelFromCommandOutcome: reverting stack=%s slot=%d from %v to %v (ru.State=%s, op=%s)",
						model.Stack(stackIdx).Label, slotIdx, res.State, snap.State, ru.State, ru.Operation)
					res.State = snap.State
					res.Properties = snap.Properties
					if ownRename {
						res.CurrentLabel = snap.CurrentLabel
						res.PreviousLabel = snap.PreviousLabel
					}
				}
			} else {
				// No snapshot — derive from operation semantics.
				res := model.Resource(stackIdx, slotIdx)
				if res == nil {
					goto markDone
				}
				switch ru.Operation {
				case "delete":
					if res.State == StateNotExist {
						t.Logf("correctModelFromCommandOutcome: reverting failed delete stack=%s slot=%d to Exists",
							model.Stack(stackIdx).Label, slotIdx)
						res.State = StateExists
					}
					// An implicit delete can target a resource missing from the
					// optimistic model. Its persisted delete declaration contains
					// the pre-delete properties even when we have no snapshot.
					if res.Properties == "" && len(ru.Properties) > 0 {
						res.Properties = model.NormalizePropertiesForResource(stackIdx, slotIdx, string(ru.Properties))
					}
					if model.GetNativeID(stackIdx, slotIdx) == "" {
						model.SetNativeID(stackIdx, slotIdx, ru.NativeID)
					}
					if model.GetKsuid(stackIdx, slotIdx) == "" {
						model.SetKsuid(stackIdx, slotIdx, ru.ResourceID)
					}
				}
			}
		}
	markDone:
		// Only mark corrected for successful operations. Failed/canceled
		// reverts should NOT prevent earlier successful creates from
		// updating the model (in reverse-order processing, the failed
		// revert is processed first but shouldn't block the success).
		if ru.State == "Success" {
			corrected[key] = true
		}
		delete(snapBySlot, key)
	}

	// Step 2: Handle snapshotted slots not mentioned in the command response.
	// If the command failed/canceled, an unmentioned slot was never touched
	// by the agent, so every optimistic prediction for it (state from
	// implicit reconcile deletes or cascade descendants that never ran, AND
	// properties from a patch/update the agent never reached) must revert to
	// its snapshot. Reverse-order processing makes stacked reverts converge
	// on the oldest unmentioned snapshot, which is the last agent-confirmed
	// state. Skip slots already corrected by a later command.
	//
	if cmd.State != "Success" {
		for key, snap := range snapBySlot {
			if corrected[key] {
				continue
			}
			if superseded[ResourceSlotRef{StackIndex: key.stackIdx, SlotIndex: key.slotIdx}] {
				continue
			}
			if model.IsAuthoritativeSlot(key.stackIdx, key.slotIdx) {
				continue
			}
			res := model.Resource(key.stackIdx, key.slotIdx)
			if res == nil {
				continue
			}
			// A rename recorded optimistically for this command never reached
			// the engine if the slot produced no RU — restore the snapshot's
			// labels regardless of whether State changed, or the model keeps
			// a label the engine never persisted.
			if ownsSlotLabel(rename, res, key.stackIdx, key.slotIdx) && (res.CurrentLabel != snap.CurrentLabel || res.PreviousLabel != snap.PreviousLabel) {
				t.Logf("correctModelFromCommandOutcome: reverting unmentioned slot labels stack=%s slot=%d %q → %q (command state=%s)",
					model.Stack(key.stackIdx).Label, key.slotIdx, res.CurrentLabel, snap.CurrentLabel, cmd.State)
				res.CurrentLabel = snap.CurrentLabel
				res.PreviousLabel = snap.PreviousLabel
			}
			if res.State == snap.State && res.Properties == snap.Properties {
				continue
			}
			t.Logf("correctModelFromCommandOutcome: reverting unmentioned slot stack=%s slot=%d from %v to %v (command state=%s)",
				model.Stack(key.stackIdx).Label, key.slotIdx, res.State, snap.State, cmd.State)
			res.State = snap.State
			res.Properties = snap.Properties
			// NOTE: Do NOT mark as corrected here. Step 2 reverts are "soft"
			// heuristic corrections for unmentioned slots. They must not block
			// explicit RU-based corrections from other commands processed later
			// in the reverse-order loop.
		}
	}

	// Step 3: a rename that never persisted can survive in the snapshots and
	// rename records of still-tracked later commands that renamed the slot
	// again, and in the slot's previous label. Rebase them onto this
	// command's pre-rename labels, so later rollbacks and label matching use
	// labels the engine actually has.
	if cmd.State != "Success" && rename != nil && !renamePersisted(cmd, rename, resolve) {
		if res := model.Resource(rename.StackIndex, rename.SlotIndex); res != nil && res.PreviousLabel == rename.NewLabel {
			res.PreviousLabel = rename.OldLabel
		}
		for _, ac := range model.AcceptedCommands {
			if ac.Rename != nil && ac.Rename.StackIndex == rename.StackIndex && ac.Rename.SlotIndex == rename.SlotIndex && ac.Rename.OldLabel == rename.NewLabel {
				ac.Rename.OldLabel = rename.OldLabel
			}
		}
		for _, snap := range snapshots {
			if snap.StackIndex != rename.StackIndex || snap.SlotIndex != rename.SlotIndex {
				continue
			}
			for i := range model.AcceptedCommands {
				later := model.AcceptedCommands[i].Snapshots
				for j := range later {
					if later[j].StackIndex == rename.StackIndex && later[j].SlotIndex == rename.SlotIndex && later[j].CurrentLabel == rename.NewLabel {
						later[j].CurrentLabel = snap.CurrentLabel
						later[j].PreviousLabel = snap.PreviousLabel
					}
				}
			}
		}
	}
}

// renamePersisted reports whether the engine applied the command's rename: a
// successful resource update resolved to the renamed slot.
func renamePersisted(cmd *apimodel.Command, rename *PendingRename, resolve func(apimodel.ResourceUpdate) (int, int)) bool {
	for _, ru := range cmd.ResourceUpdates {
		if ru.State != "Success" {
			continue
		}
		if stackIdx, slotIdx := resolve(ru); stackIdx == rename.StackIndex && slotIdx == rename.SlotIndex {
			return true
		}
	}
	return false
}

func (h *TestHarness) executeCrashAgent(t *testing.T, model *StateModel) {
	t.Helper()
	t.Logf(">>> OpCrashAgent: killing agent")

	h.KillAgent(t)
	h.RestartAgent(t, 30*time.Second)

	t.Logf(">>> OpCrashAgent: agent restarted, state re-injected")

	// Drain all pending commands immediately after a crash. This ensures
	// that ReRunIncompleteCommands finishes re-running any interrupted
	// commands before new operations (especially Cancel) can interfere.
	// Without this, a cancel could intercept a re-running delete that
	// actually completed before the crash, causing incorrect model reverts.
	//
	// Use a longer timeout than normal: after a crash, the agent may need
	// to re-run commands from multiple previous iterations via
	// ReRunIncompleteCommands, and these compete for rate limiter tokens.
	// Capture the earliest ops log position before draining — DrainPendingCommands
	// clears AcceptedCommands, so we'd lose the position.
	var crashOpsLogStart int
	for _, ac := range model.AcceptedCommands {
		if crashOpsLogStart == 0 || ac.OpLogSize < crashOpsLogStart {
			crashOpsLogStart = ac.OpLogSize
		}
	}

	if len(model.AcceptedCommands) > 0 {
		t.Logf(">>> OpCrashAgent: draining %d pending commands after crash", len(model.AcceptedCommands))
		h.DrainPendingCommands(t, model, 60*time.Second)
	}

	// With StackExpirer disabled, TTL only fires via ForceCheckTTL.
	// After crash, check if any TTL stacks are now expired and process them.
	h.ForceCheckTTLAndWait(t, model)
}

func (h *TestHarness) executeApply(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()

	mode := pkgmodel.FormaApplyModePatch
	if op.ApplyMode == "reconcile" {
		mode = pkgmodel.FormaApplyModeReconcile
	}

	stackLabel := model.Stack(op.StackIndex).Label

	// RFC-0041: optional rename overlay. The generator sets RenameSlotIndex
	// when this apply should also rename one slot. Honoured only if the
	// slot is currently StateExists — for a not-yet-existing slot a rename
	// is meaningless (the apply will create it, no alias needed). When
	// honoured, the rename is folded into the label overrides BEFORE the
	// forma is built, so child `$res` references to the renamed slot carry
	// the new label (the engine resolves intra-forma references against
	// declared labels — a reference to the old label would not resolve).
	// The renamed resource then gets Alias set to its previous label, and
	// everything downstream (RecordRename on acceptance, snapshot revert
	// on failure) flows through the standard apply path so an Update can
	// model label-only, property-only, or both depending on whether the
	// Properties template also changed.
	performRename := false
	var renameOldLabel string
	if op.RenameSlotIndex >= 0 && op.RenameNewLabel != "" {
		if res := model.Resource(op.StackIndex, op.RenameSlotIndex); res != nil && res.State == StateExists {
			renameOldLabel = model.LabelForResource(op.StackIndex, op.RenameSlotIndex)
			performRename = renameOldLabel != "" && renameOldLabel != op.RenameNewLabel
		}
	}

	overrides := model.LabelOverrides(op.StackIndex)
	if performRename {
		if overrides == nil {
			overrides = make(map[int]string)
		}
		overrides[op.RenameSlotIndex] = op.RenameNewLabel
	}

	var forma *pkgmodel.Forma
	if model.Pool != nil {
		forma = FormaFromPoolResources(model.Pool, stackLabel, model.ProviderStackLabel, op.ResourceIDs, op.Properties, op.ChildProperties, overrides, model.LabelOverrides(0))
	} else {
		forma = FormaFromStackResources(stackLabel, op.ResourceIDs, overrides, op.Properties)
	}

	if performRename {
		found := false
		for i := range forma.Resources {
			if forma.Resources[i].Stack == stackLabel && forma.Resources[i].Label == op.RenameNewLabel {
				forma.Resources[i].Alias = renameOldLabel
				found = true
				break
			}
		}
		// A cross-stack slot on the provider stack is skipped by the forma
		// builder; if the renamed slot produced no resource, drop the rename.
		performRename = found
	}

	// Reconcile also deletes resources omitted from the declaration. Those
	// operations have drawn outcomes just like explicitly requested updates.
	var implicitDeletes cascadeDeletePlan
	if op.ApplyMode == "reconcile" {
		implicitDeletes = planDeletes(op, model, omittedResourceIDs(model, op.StackIndex, op.ResourceIDs), false)
	}

	// Program response sequences before submitting the command.
	var programmedSeqs []testcontrol.PluginOpSequence
	if op.DrawnOutcomes != nil {
		programmedSeqs = buildPluginOpSequences(op.DrawnOutcomes, op.StackIndex, stackLabel, op.ResourceIDs, model, false, model.Pool)
		programmedSeqs = append(programmedSeqs, implicitDeletes.sequences(op, model)...)
		if len(programmedSeqs) > 0 {
			h.ProgramResponses(t, programmedSeqs)
		}
	}

	resp, err := h.client.ApplyForma(forma, mode, false, clientID, false)
	if err != nil {
		// Patch may be rejected if resources don't exist, conflicts, etc.
		// This is valid agent behavior, not a test failure.
		// Roll back programmed responses so they don't leak to future commands.
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Apply (%s) stack=%s resources %v → rejected: %v", op.SequenceNum, op.ApplyMode, stackLabel, op.ResourceIDs, err)
		var resolution *apimodel.ErrorResponse[apimodel.DriftResolutionError]
		if errors.As(err, &resolution) {
			t.Logf("[op %d] Drift resolution rejection: %+v", op.SequenceNum, resolution.Data)
		}
		return
	}

	// When the agent determines no changes are needed (e.g. reconcile where
	// desired state already matches), it returns a response with
	// ChangesRequired=false and does NOT persist a command to the datastore.
	// Polling for such a command would time out, so we treat it as a
	// successful no-op. Roll back programmed responses.
	if !resp.Simulation.ChangesRequired {
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Apply (%s) stack=%s resources %v → no changes required", op.SequenceNum, op.ApplyMode, stackLabel, op.ResourceIDs)
		return
	}

	commandID := resp.CommandID
	t.Logf("[op %d] Apply (%s) stack=%s resources %v → command %s", op.SequenceNum, op.ApplyMode, stackLabel, op.ResourceIDs, commandID)

	// Snapshot resources before model update for potential cancel/failure revert.
	// Only snapshot slots whose state will actually change from this command's
	// predictions. For reconcile, this means: (a) slots in the reconcile set
	// (may be created/updated) and (b) slots NOT in the reconcile set that are
	// currently Exists (implicit deletes via reconcile guarantee). Slots NOT in
	// the reconcile set that are already NotExist are excluded — reconcile
	// guarantee can't delete what doesn't exist, and including them causes false
	// reverts when concurrent commands create those slots.
	var snapshotIDs []int
	if op.ApplyMode == "reconcile" {
		reconcileSet := make(map[int]bool, len(op.ResourceIDs))
		for _, id := range op.ResourceIDs {
			reconcileSet[id] = true
		}
		for id, res := range model.Stack(op.StackIndex).Resources {
			if reconcileSet[id] || res.State == StateExists {
				snapshotIDs = append(snapshotIDs, id)
			}
		}
	} else {
		snapshotIDs = op.ResourceIDs
	}
	snapshots := model.SnapshotResources(op.StackIndex, snapshotIDs)

	// Record the rename BEFORE computing property predictions: the template's
	// NAME resolves through LabelForResource, and the engine persists the
	// renamed slot's Name as the new label. The snapshots above captured the
	// pre-rename overlay, so a failed/canceled command reverts cleanly.
	if performRename {
		model.RecordRename(op.StackIndex, op.RenameSlotIndex, op.RenameNewLabel)
	}

	// Immediate model update: predict outcomes at submission time.
	successIDs := successfulResourceIDs(op, op.StackIndex, op.ResourceIDs, model.Pool, false, model)
	if len(successIDs) > 0 {
		// Reconcile declares complete state; patch is a per-field diff whose
		// prediction must apply the agent's field semantics (a no-op patch
		// yields no resource update, so a wrong prediction is never corrected).
		var resolvedProps map[int]string
		if op.ApplyMode == "reconcile" {
			resolvedProps = model.ResolvePropertiesForResources(op.StackIndex, successIDs, op.Properties, op.ChildProperties)
		} else {
			resolvedProps = model.ResolvePatchPropertiesForResources(op.StackIndex, successIDs, op.Properties, op.ChildProperties)
			model.RecordPatchPredictions(commandID, op.StackIndex, resolvedProps, snapshots)
		}
		model.ApplyCreatedResolved(op.StackIndex, resolvedProps)
	}
	if op.ApplyMode == "reconcile" {
		implicitDeletes.apply(model)
		// Save the reconcile state for ForceReconcile prediction.
		resolvedProps := model.ResolvePropertiesForResources(op.StackIndex, op.ResourceIDs, op.Properties, op.ChildProperties)
		model.SaveLastReconcile(op.StackIndex, op.ResourceIDs, resolvedProps)
	}
	model.TrackAcceptedCommand(commandID, snapshots, requestedSlotRefs(op.StackIndex, op.ResourceIDs), h.currentOperationLogSize(t), mode == pkgmodel.FormaApplyModeReconcile)
	if performRename {
		h.RenamesAccepted++
		model.AcceptedCommands[len(model.AcceptedCommands)-1].Rename = &PendingRename{
			StackIndex: op.StackIndex,
			SlotIndex:  op.RenameSlotIndex,
			OldLabel:   renameOldLabel,
			NewLabel:   op.RenameNewLabel,
		}
		t.Logf("[op %d] Apply (%s) stack=%s resources %v → accepted, model updated (success=%v) + rename slot=%d %q → %q",
			op.SequenceNum, op.ApplyMode, stackLabel, op.ResourceIDs, successIDs, op.RenameSlotIndex, renameOldLabel, op.RenameNewLabel)
	} else {
		t.Logf("[op %d] Apply (%s) stack=%s resources %v → accepted, model updated (success=%v)", op.SequenceNum, op.ApplyMode, stackLabel, op.ResourceIDs, successIDs)
	}
}

func (h *TestHarness) executeDestroy(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()

	// Only attempt to destroy resources that exist according to the model.
	// Destroying nonexistent resources can cause the agent to hang.
	existingIDs := filterExistingResources(op.ResourceIDs, op.StackIndex, model)
	if len(existingIDs) == 0 {
		t.Logf("[op %d] Destroy stack=%s resources %v → skipped (none exist)", op.SequenceNum, model.Stack(op.StackIndex).Label, op.ResourceIDs)
		return
	}

	stackLabel := model.Stack(op.StackIndex).Label

	// When OnDependents is set, we're operating with a resource pool hierarchy.
	// "abort" = skip if cascades would be required; "cascade" = destroy dependents too.
	// When empty (flat resources / no pool), keep existing behavior.
	if op.OnDependents == "abort" {
		h.executeDestroyAbort(t, op, model, stackLabel, existingIDs)
		return
	}
	if op.OnDependents == "cascade" {
		h.executeDestroyCascade(t, op, model, stackLabel, existingIDs)
		return
	}

	// Default path: no on-dependents behavior (flat resources).
	h.executeDestroyDefault(t, op, model, stackLabel, existingIDs)
}

// executeDestroyDefault is the original destroy logic for flat resources (no pool hierarchy).
func (h *TestHarness) executeDestroyDefault(t *testing.T, op *Operation, model *StateModel, stackLabel string, existingIDs []int) {
	t.Helper()

	forma := FormaFromStackResources(stackLabel, existingIDs, model.LabelOverrides(op.StackIndex))

	plan := planDeletes(op, model, existingIDs, false)

	// Program response sequences before submitting the command.
	var programmedSeqs []testcontrol.PluginOpSequence
	if op.DrawnOutcomes != nil {
		programmedSeqs = plan.sequences(op, model)
		if len(programmedSeqs) > 0 {
			h.ProgramResponses(t, programmedSeqs)
		}
	}

	resp, err := h.client.DestroyForma(forma, false, "abort", clientID)
	if err != nil {
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Destroy stack=%s resources %v → error: %v", op.SequenceNum, stackLabel, existingIDs, err)
		return
	}

	if !resp.Simulation.ChangesRequired {
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Destroy stack=%s resources %v → no changes required", op.SequenceNum, stackLabel, existingIDs)
		return
	}

	commandID := resp.CommandID
	t.Logf("[op %d] Destroy stack=%s resources %v → command %s", op.SequenceNum, stackLabel, existingIDs, commandID)

	// Snapshot before model update for potential cancel revert.
	snapshots := model.SnapshotResources(op.StackIndex, existingIDs)

	// Immediate model update: predict outcomes at submission time.
	plan.apply(model)
	model.TrackAcceptedCommand(commandID, snapshots, requestedSlotRefs(op.StackIndex, existingIDs), h.currentOperationLogSize(t), false)
	t.Logf("[op %d] Destroy stack=%s resources %v → accepted, model updated (success=%v)", op.SequenceNum, stackLabel, existingIDs, plan.successful)
}

// executeDestroyAbort handles destroy with on-dependents="abort". If any resource
// in the drawn set has existing descendants, we simulate first and check for
// cascade resource updates. If cascades are found, we abort the destroy entirely.
// If no cascades (leaf resources or descendants already gone), we proceed normally.
func (h *TestHarness) executeDestroyAbort(t *testing.T, op *Operation, model *StateModel, stackLabel string, existingIDs []int) {
	t.Helper()

	// Check whether any drawn resource has existing descendants in the model.
	hasDependents := false
	for _, idx := range existingIDs {
		if model.HasExistingDescendants(op.StackIndex, idx) {
			hasDependents = true
			break
		}
	}

	forma := FormaFromPoolResources(model.Pool, stackLabel, model.ProviderStackLabel, existingIDs, defaultDestroyParentProps, defaultDestroyChildProps, model.LabelOverrides(op.StackIndex), model.LabelOverrides(0))

	if hasDependents {
		// Simulate to check whether the agent would create cascade deletes.
		simResp, err := h.client.DestroyForma(forma, true, "abort", clientID)
		if err != nil {
			t.Logf("[op %d] Destroy (abort) stack=%s resources %v → simulate error: %v", op.SequenceNum, stackLabel, existingIDs, err)
			return
		}

		// Check the simulation for cascade resource updates.
		for _, ru := range simResp.Simulation.Command.ResourceUpdates {
			if ru.IsCascade {
				t.Logf("[op %d] Destroy (abort) stack=%s resources %v → skipped (cascade dependents detected in simulation)", op.SequenceNum, stackLabel, existingIDs)
				return
			}
		}

		// No cascades found — model's view was stale or descendants were
		// already removed. Fall through to actually execute the destroy.
	}

	// No dependents (or simulation confirmed no cascades) — proceed with real destroy.
	plan := planDeletes(op, model, existingIDs, false)

	// Program response sequences before submitting the command.
	var programmedSeqs []testcontrol.PluginOpSequence
	if op.DrawnOutcomes != nil {
		programmedSeqs = plan.sequences(op, model)
		if len(programmedSeqs) > 0 {
			h.ProgramResponses(t, programmedSeqs)
		}
	}

	resp, err := h.client.DestroyForma(forma, false, "abort", clientID)
	if err != nil {
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Destroy (abort) stack=%s resources %v → error: %v", op.SequenceNum, stackLabel, existingIDs, err)
		return
	}

	if !resp.Simulation.ChangesRequired {
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Destroy (abort) stack=%s resources %v → no changes required", op.SequenceNum, stackLabel, existingIDs)
		return
	}

	commandID := resp.CommandID
	t.Logf("[op %d] Destroy (abort) stack=%s resources %v → command %s", op.SequenceNum, stackLabel, existingIDs, commandID)

	// Snapshot before model update for potential cancel revert.
	snapshots := model.SnapshotResources(op.StackIndex, existingIDs)

	// Since the abort path only proceeds when simulation confirmed no cascades,
	// only the explicitly drawn resources can be affected — descendants are safe.
	// Immediate model update: predict outcomes at submission time.
	plan.apply(model)
	model.TrackAcceptedCommand(commandID, snapshots, requestedSlotRefs(op.StackIndex, existingIDs), h.currentOperationLogSize(t), false)
	t.Logf("[op %d] Destroy (abort) stack=%s resources %v → accepted, model updated (success=%v)", op.SequenceNum, stackLabel, existingIDs, plan.successful)
}

// executeDestroyCascade handles destroy with on-dependents="cascade". The agent
// will automatically cascade-delete dependents. On success, we mark the drawn
// resources and all their descendants as destroyed in the state model.
func (h *TestHarness) executeDestroyCascade(t *testing.T, op *Operation, model *StateModel, stackLabel string, existingIDs []int) {
	t.Helper()

	forma := FormaFromPoolResources(model.Pool, stackLabel, model.ProviderStackLabel, existingIDs, defaultDestroyParentProps, defaultDestroyChildProps, model.LabelOverrides(op.StackIndex), model.LabelOverrides(0))

	// Plan the complete deletion closure, including implicit cross-stack dependents.
	plan := planCascadeDeletes(op, model, existingIDs)

	// Program only operations the dependency graph can actually execute.
	var programmedSeqs []testcontrol.PluginOpSequence
	if op.DrawnOutcomes != nil {
		programmedSeqs = plan.sequences(op, model)
		if len(programmedSeqs) > 0 {
			h.ProgramResponses(t, programmedSeqs)
		}
	}

	resp, err := h.client.DestroyForma(forma, false, "cascade", clientID)
	if err != nil {
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Destroy (cascade) stack=%s resources %v → error: %v", op.SequenceNum, stackLabel, existingIDs, err)
		return
	}

	if !resp.Simulation.ChangesRequired {
		if len(programmedSeqs) > 0 {
			h.UnprogramResponses(t, programmedSeqs)
		}
		t.Logf("[op %d] Destroy (cascade) stack=%s resources %v → no changes required", op.SequenceNum, stackLabel, existingIDs)
		return
	}

	commandID := resp.CommandID
	t.Logf("[op %d] Destroy (cascade) stack=%s resources %v → command %s", op.SequenceNum, stackLabel, existingIDs, commandID)

	var snapshots []ResourceSnapshot
	for _, ref := range plan.affected {
		snapshots = append(snapshots, model.SnapshotResources(ref.StackIndex, []int{ref.SlotIndex})...)
	}

	// A failed dependent blocks its ancestors, but independent siblings can
	// still be deleted. Preserve failed and blocked slots, including properties.
	plan.apply(model)
	model.TrackAcceptedCommand(commandID, snapshots, requestedSlotRefs(op.StackIndex, existingIDs), h.currentOperationLogSize(t), false)
	t.Logf("[op %d] Destroy (cascade) stack=%s resources %v → accepted, model updated (success=%v)", op.SequenceNum, stackLabel, existingIDs, plan.successful)
}

// allResourceIDs returns all resource indices for a stack.
func allResourceIDs(model *StateModel, stackIndex int) []int {
	ids := make([]int, 0, len(model.Stack(stackIndex).Resources))
	for idx := range model.Stack(stackIndex).Resources {
		ids = append(ids, idx)
	}
	return ids
}

func (h *TestHarness) executeForceReconcile(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()

	stackLabel := model.Stack(op.StackIndex).Label
	stack := model.Stack(op.StackIndex)

	// Check if we have a last reconcile state to predict from.
	if len(stack.LastReconcileIDs) == 0 {
		t.Logf("[op %d] ForceReconcile stack=%s → skipped (no last reconcile state in model)", op.SequenceNum, stackLabel)
		return
	}

	resp, err := h.client.ForceReconcile(stackLabel)
	if err != nil {
		t.Logf("[op %d] ForceReconcile stack=%s → rejected: %v", op.SequenceNum, stackLabel, err)
		return
	}

	if resp.CommandID == "" {
		t.Logf("[op %d] ForceReconcile stack=%s → no drift", op.SequenceNum, stackLabel)
		return
	}

	t.Logf("[op %d] ForceReconcile stack=%s → command %s", op.SequenceNum, stackLabel, resp.CommandID)

	// Snapshot slots whose state will change: slots in the reconcile set +
	// slots NOT in the reconcile set that are currently Exists (implicit deletes).
	reconcileIDs := stack.LastReconcileIDs
	reconcileSet := make(map[int]bool, len(reconcileIDs))
	for _, id := range reconcileIDs {
		reconcileSet[id] = true
	}
	var snapshotIDs []int
	for id, res := range model.Stack(op.StackIndex).Resources {
		if reconcileSet[id] || res.State == StateExists {
			snapshotIDs = append(snapshotIDs, id)
		}
	}
	snapshots := model.SnapshotResources(op.StackIndex, snapshotIDs)

	// Fire-and-forget: predict outcomes at submission time using the tracked
	// last reconcile state. ForceReconcile has no failure injection, so all
	// resources succeed.
	//
	// The agent rebuilds a forma from GetResourcesAtLastReconcile and applies
	// it in reconcile mode. Our model tracks this set via SaveLastReconcile.
	model.ApplyCreatedResolved(op.StackIndex, stack.LastReconcileResourceProperties)
	applyReconcileGuarantee(model, op.StackIndex, reconcileIDs)
	model.TrackAcceptedCommand(resp.CommandID, snapshots, requestedSlotRefs(op.StackIndex, reconcileIDs), h.currentOperationLogSize(t), true)
	t.Logf("[op %d] ForceReconcile stack=%s → accepted, model updated (restore %v)", op.SequenceNum, stackLabel, reconcileIDs)
}

func (h *TestHarness) executeCancel(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()

	if len(model.AcceptedCommands) == 0 {
		t.Logf("[op %d] Cancel → skipped (no pending commands)", op.SequenceNum)
		return
	}

	// Cancel the most recent command (matches API behavior with no query).
	target := model.AcceptedCommands[len(model.AcceptedCommands)-1]

	resp, err := h.client.CancelCommands("", false, clientID)
	if err != nil {
		t.Logf("[op %d] Cancel command %s → error: %v", op.SequenceNum, target.CommandID, err)
		return
	}
	if resp == nil {
		t.Logf("[op %d] Cancel command %s → not found (already completed)", op.SequenceNum, target.CommandID)
		return
	}

	t.Logf("[op %d] Cancel command %s → accepted", op.SequenceNum, target.CommandID)

	// The canceled changeset's resources can stay registered as in-progress
	// with the synchronizer for an unobservable time after the command reaches
	// its terminal state, during which sync skips them. Drift injected on them
	// could then never absorb, so take their stacks out of drift targeting for
	// the rest of the iteration.
	for _, ref := range target.RequestedSlots {
		model.MarkDriftExcludedStack(ref.StackIndex)
	}

	// Wait for the canceled command to reach a terminal state so we can read
	// per-resource-update outcomes. The most recent accepted command may be
	// a stack-expirer destroy tracked by executeCheckTTL, which never
	// appears over the user-only command-status API, so observe it via the
	// datastore instead.
	cmd, ok := h.waitForCommandInDB(target.CommandID, defaultCommandTimeout)
	if !ok {
		t.Logf("[op %d] Cancel command %s → timed out waiting for completion", op.SequenceNum, target.CommandID)
		return
	}

	t.Logf("[op %d] Cancel command %s → completed (state=%s)", op.SequenceNum, target.CommandID, cmd.State)

	// Build label → snapshot lookup for the canceled command's snapshots.
	labelToSnapshot := buildLabelToSnapshotMap(target.Snapshots, model)

	// Process resources in the canceled command: revert Canceled ones to
	// their snapshot state, and apply successful creates/deletes that
	// completed before the cancel fired.
	var reverted int
	for _, ru := range cmd.ResourceUpdates {
		if ru.State == "Canceled" {
			if snap, ok := labelToSnapshot[ru.ResourceLabel]; ok {
				model.RevertResources([]ResourceSnapshot{snap})
				reverted++
			}
		} else if ru.State == "Success" {
			stackIdx, slotIdx := resolveResourceUpdateSlot(model, model.Pool, ru)
			if stackIdx == -1 || slotIdx == -1 {
				continue
			}
			switch ru.Operation {
			case "create":
				props := ""
				if ru.Properties != nil {
					props = model.NormalizePropertiesForResource(stackIdx, slotIdx, string(ru.Properties))
				}
				model.ApplyCreated(stackIdx, []int{slotIdx}, props)
				model.SetNativeID(stackIdx, slotIdx, ru.NativeID)
				model.SetKsuid(stackIdx, slotIdx, ru.ResourceID)
			case "delete":
				model.ApplyDestroyed(stackIdx, []int{slotIdx})
				model.ClearNativeID(stackIdx, slotIdx)
				model.ClearKsuid(stackIdx, slotIdx)
			}
		}
	}

	// Mark the command as resolved but keep it in AcceptedCommands.
	// DrainPendingCommands processes commands in reverse order (most recent
	// first), so keeping this canceled command ensures its outcome takes
	// precedence over older commands that affect the same resources.
	model.AcceptedCommands[len(model.AcceptedCommands)-1].Resolved = true

	t.Logf("[op %d] Cancel command %s → reverted %d canceled resources", op.SequenceNum, target.CommandID, reverted)
}

// buildLabelToSnapshotMap builds a lookup from resource label to ResourceSnapshot
// by converting each snapshot's (stackIndex, slotIndex) to the label that the
// agent uses.
func buildLabelToSnapshotMap(snapshots []ResourceSnapshot, model *StateModel) map[string]ResourceSnapshot {
	m := make(map[string]ResourceSnapshot, len(snapshots))
	for _, snap := range snapshots {
		// Key by the label the agent currently knows the slot by. The model
		// carries the optimistic rename overlay, so a slot renamed by the
		// canceled command itself resolves to the new label the RU reports;
		// the snapshot's own labels are the pre-command state to revert TO,
		// not the lookup key.
		m[model.LabelForResource(snap.StackIndex, snap.SlotIndex)] = snap
	}
	return m
}

// filterExistingResources returns only the resource IDs whose model state
// is StateExists on the given stack.
func filterExistingResources(ids []int, stackIndex int, model *StateModel) []int {
	var existing []int
	for _, id := range ids {
		res := model.Resource(stackIndex, id)
		if res == nil {
			continue
		}
		if res.State == StateExists {
			existing = append(existing, id)
		}
	}
	return existing
}

func (h *TestHarness) executeTriggerSync(t *testing.T, model *StateModel) {
	t.Helper()
	// Sync runs concurrently with user commands. Resources in active
	// changesets are excluded from sync (registered upfront in the
	// ChangesetExecutor), so sync only touches idle resources. Managed drift
	// is always absorbed at the drift operation itself, so for managed
	// resources this sync is a no-op; unmanaged rows absorb their cloud state.
	//
	// An unobserved sync is tolerable here: with no drift pending by
	// construction, the sync's model transition is a no-op either way.
	if h.forceSyncAndAwait(t, model, 2*time.Second) {
		t.Logf("TriggerSync: fired")
	} else {
		t.Logf("TriggerSync: no sync command observed (nothing to synchronize)")
	}
}

// TriggerSyncAndWait fires a sync and waits for it to complete. Used before
// final invariant checks to ensure inventory reflects cloud state after chaos
// operations (cancel, crash, TTL) that can leave stale inventory entries.
// As in executeTriggerSync, an unobserved sync is a model no-op.
func (h *TestHarness) TriggerSyncAndWait(t *testing.T, model *StateModel) {
	t.Helper()
	if !h.forceSyncAndAwait(t, model, 2*time.Second) {
		t.Logf("TriggerSyncAndWait: no sync command observed (nothing to synchronize)")
	}
}

// forceSyncAndAwait triggers a sync and waits for its command to complete.
// When observed, it applies the model's own predicted sync transition for
// unmanaged rows (sync reads every idle inventory row, so out-of-band changes
// to discovered unmanaged resources absorb at each sync) and returns true.
//
// It returns false when no sync command was observed within the appearance
// window. That covers both a sync that never ran (empty inventory, transient
// plugin-availability miss, synchronizer busy) and a no-change sync that
// completed and was deleted between polls — the two are indistinguishable, so
// callers may only treat false as tolerable where a no-op sync and no sync
// are equivalent. The baseline is captured before the trigger so the
// triggered command cannot be mistaken for a pre-existing one.
func (h *TestHarness) forceSyncAndAwait(t *testing.T, model *StateModel, appearance time.Duration) bool {
	t.Helper()
	baseline := h.SyncCommandBaseline()
	require.NoError(t, h.client.ForceSync(), "ForceSync failed")
	_, ok := h.WaitForSyncCommandAfter(baseline, appearance, 30*time.Second)
	if !ok {
		return false
	}
	if model != nil {
		model.ApplySyncToUnmanaged()
	}
	return true
}

func (h *TestHarness) executeTriggerDiscovery(t *testing.T, model *StateModel) {
	t.Helper()
	// The model knows exactly what discovery will ingest: cloud resources it
	// created out-of-band that are not yet in inventory AND that discovery
	// can reach (a child orphaned by a parent rename is not listable — see
	// discoverableUnmanaged). Everything else the plugin lists is either
	// already tracked (known native id) or absent.
	expectIngest := false
	if model != nil {
		discoverable := model.discoverableUnmanaged()
		for nativeID, res := range model.UnmanagedResources {
			if res.PresentInCloud && !res.PresentInInventory && discoverable[nativeID] {
				expectIngest = true
				break
			}
		}
	}

	// Discovery ingests every cloud entry inventory does not know, which
	// includes orphans a failed or canceled command left behind (created in
	// the cloud, never persisted). An ingested orphan is not derivable from
	// generated inputs, so discovery only runs when no commands are in
	// flight, after sweeping every cloud entry that is neither in inventory
	// nor a tracked out-of-band resource. What remains for discovery to find
	// is then exactly the model's tracked set.
	if model != nil && len(model.AcceptedCommands) > 0 {
		t.Logf("TriggerDiscovery: skipped (commands in flight)")
		return
	}
	var spare map[string]bool
	if model != nil {
		spare = model.UnmanagedPresentInCloudNativeIDs()
	}
	h.waitForInventoryStabilization(t, 5*time.Second)
	h.cleanupOrphanedCloudState(t, spare)

	if !expectIngest {
		// Nothing to ingest: discovery completes without a surviving command
		// (a command that absorbs nothing is deleted on completion), and the
		// model transition is a no-op either way.
		baseline := h.SyncCommandBaseline()
		if err := h.client.ForceDiscover(); err != nil {
			t.Logf("TriggerDiscovery error (may be expected): %v", err)
			return
		}
		if _, ok := h.WaitForSyncCommandAfter(baseline, 2*time.Second, 30*time.Second); ok {
			t.Logf("TriggerDiscovery: fired")
		} else {
			t.Logf("TriggerDiscovery: fired (nothing to ingest)")
		}
		return
	}

	// Ingestion is expected and deterministic: discovery lists the cloud,
	// ingests the native ids inventory does not know, and the command that
	// absorbs them survives completion. Discovery pauses while a user
	// changeset runs, so a trigger can be swallowed — retry until inventory
	// converges on the model's expectations.
	model.ApplyDiscoveryToUnmanaged()
	const maxDiscoverAttempts = 3
	for attempt := range maxDiscoverAttempts {
		baseline := h.SyncCommandBaseline()
		require.NoError(t, h.client.ForceDiscover(), "ForceDiscover failed")
		// Command observation is a hint, not the success criterion: the
		// ingestion command can land outside the appearance window, and a
		// follow-up trigger that absorbs nothing is deleted unobservably.
		// Inventory convergence decides — check it regardless.
		if _, ok := h.WaitForSyncCommandAfter(baseline, 10*time.Second, 60*time.Second); !ok {
			t.Logf("TriggerDiscovery: no ingestion command observed (attempt %d)", attempt+1)
		}
		if h.waitForUnmanagedInventoryExpectations(t, model, 10*time.Second) {
			t.Logf("TriggerDiscovery: ingested")
			return
		}
		t.Logf("TriggerDiscovery: inventory not converged (attempt %d)", attempt+1)
	}
	if _, unmanagedInventory, err := h.extractManagedAndUnmanagedInventory(); err == nil {
		for _, v := range CheckUnmanagedModelVsInventory(model, unmanagedInventory) {
			t.Logf("TriggerDiscovery: unconverged: %s", v.Message)
		}
	}
	require.Failf(t, "discovery did not ingest",
		"expected unmanaged resources were not ingested after %d attempts", maxDiscoverAttempts)
}

func (h *TestHarness) executeCloudModify(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()
	if op.CloudTargetManaged {
		h.executeManagedCloudModify(t, op, model)
		return
	}
	res := model.UnmanagedResources[op.NativeID]
	if res == nil || !res.PresentInCloud {
		t.Logf("[op %d] CloudModify: %s → skipped (resource does not exist in cloud)", op.SequenceNum, op.NativeID)
		return
	}
	inInventory := res.PresentInInventory
	h.putCloudStateWithRetry(t, op.NativeID, res.ResourceType, op.Properties)
	model.ApplyUnmanagedCloudModify(op.NativeID, op.Properties)
	// A discovered resource has an inventory row that sync reads, so the
	// change must be absorbed before the next inventory-vs-cloud check.
	if inInventory {
		h.absorbUnmanagedDrift(t, model, op.NativeID, op.Properties, false)
	}
	t.Logf("[op %d] CloudModify: %s", op.SequenceNum, op.NativeID)
}

func (h *TestHarness) executeCloudDelete(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()
	if op.CloudTargetManaged {
		h.executeManagedCloudDelete(t, op, model)
		return
	}
	res := model.UnmanagedResources[op.NativeID]
	inInventory := res != nil && res.PresentInInventory
	h.deleteCloudStateWithRetry(t, op.NativeID)
	model.ApplyUnmanagedCloudDelete(op.NativeID)
	// A discovered resource has an inventory row; sync observes the deletion
	// and drops the row, so absorb it before the next model-vs-inventory check.
	if inInventory {
		h.absorbUnmanagedDrift(t, model, op.NativeID, "", true)
	}
	t.Logf("[op %d] CloudDelete: %s", op.SequenceNum, op.NativeID)
}

// executeManagedCloudModify injects out-of-band drift into a managed
// resource's cloud state and absorbs it immediately: it forces a sync, waits
// for the inventory row to converge on the drifted properties, and records
// that end state in the model. Absorption is deterministic because the target
// is untouched by in-flight commands (FindDriftEligibleResource) and every
// sync is harness-triggered.
func (h *TestHarness) executeManagedCloudModify(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()
	stackIdx, slotIdx, _, resLabel, resType, nativeID, ok := model.FindDriftEligibleResource(op.SequenceNum)
	if !ok {
		t.Logf("[op %d] CloudModify managed → skipped (no eligible resource in model)", op.SequenceNum)
		return
	}
	props := driftPropertiesForSlot(model, stackIdx, slotIdx, op.Properties)
	h.putCloudStateWithRetry(t, nativeID, resType, props)
	model.ApplyManagedCloudModify(stackIdx, slotIdx, props)
	h.absorbManagedDrift(t, model, nativeID, props, false)
	// Inventory now carries the absorbed properties and is the restart
	// re-injection source for this resource; a lingering mirror entry would
	// overwrite later plugin writes with these stale properties after a crash.
	delete(h.cloudStateMirror, nativeID)
	t.Logf("[op %d] CloudModify managed: %s (%s)", op.SequenceNum, resLabel, nativeID)
}

// executeManagedCloudObserve changes only a provider-owned field. It leaves
// the writable model untouched and uses the public inventory plus a subsequent
// provider Read as freshness evidence. History evidence is sampled without
// draining unrelated work; any retained successful sync must therefore be
// justified by an actual physical version elsewhere in that coherent window.
func (h *TestHarness) executeManagedCloudObserve(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()
	_, _, _, resLabel, resType, nativeID, ok := model.FindDriftEligibleResource(op.SequenceNum)
	if !ok {
		t.Logf("[op %d] CloudObserve managed → skipped (no eligible resource in model)", op.SequenceNum)
		return
	}
	h.observeManagedCloudResource(t, model, nativeID, resType, op.ObservedRevision)
	h.ObservationsExecuted++
	t.Logf("[op %d] CloudObserve managed: %s (%s) revision=%s",
		op.SequenceNum, resLabel, nativeID, op.ObservedRevision)
}

// executeManagedCloudDelete injects an out-of-band delete of a managed
// resource's cloud state and absorbs it immediately: the sync observes the
// deletion and drops the resource from inventory, which the model records as
// the end state.
func (h *TestHarness) executeManagedCloudDelete(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()
	stackIdx, slotIdx, _, resLabel, _, nativeID, ok := model.FindDriftEligibleResource(op.SequenceNum)
	if !ok {
		t.Logf("[op %d] CloudDelete managed → skipped (no eligible resource in model)", op.SequenceNum)
		return
	}
	h.deleteCloudStateWithRetry(t, nativeID)
	model.ApplyManagedCloudDelete(stackIdx, slotIdx)
	h.absorbManagedDrift(t, model, nativeID, "", true)
	t.Logf("[op %d] CloudDelete managed: %s (%s)", op.SequenceNum, resLabel, nativeID)
}

// driftPropertiesForSlot shapes drawn out-of-band properties to the slot's
// schema so sync absorption converges the inventory row onto exactly these
// values. Keys outside the slot's schema would split into ReadOnlyProperties
// and diverge inventory from cloud state, so child/grandchild/cross-stack
// slots get the child shape with ParentId pointing at the current parent
// identifier.
func driftPropertiesForSlot(model *StateModel, stackIdx, slotIdx int, drawnProps string) string {
	if model.Pool == nil || model.Pool.IsParent(slotIdx) {
		return drawnProps
	}
	var drawn map[string]any
	if err := json.Unmarshal([]byte(drawnProps), &drawn); err != nil {
		return drawnProps
	}
	props := map[string]any{
		"Name":     drawn["Name"],
		"ParentId": model.parentIdentifierForResource(stackIdx, slotIdx),
		"Value":    drawn["Value"],
	}
	b, err := json.Marshal(props)
	if err != nil {
		return drawnProps
	}
	return string(b)
}

// absorbManagedDrift forces syncs until the inventory row for nativeID reaches
// the absorbed end state: gone when deleted, or property-converged when
// modified. A single sync can miss the target when its read consumes a stale
// programmed response left by an earlier canceled or failed command, so the
// sync is retried; the retry's read then gets the plugin's default behavior.
func (h *TestHarness) absorbManagedDrift(t *testing.T, model *StateModel, nativeID, expectedProps string, deleted bool) {
	t.Helper()
	const maxSyncAttempts = 3
	for attempt := range maxSyncAttempts {
		if !h.forceSyncAndAwait(t, model, 10*time.Second) {
			// A completed no-op sync can disappear between polls. Its command
			// is only a hint; inventory convergence remains the success criterion.
			t.Logf("absorbManagedDrift: no sync command observed (attempt %d)", attempt+1)
		}
		if h.waitForAbsorbedInventory(t, "managed:true", nativeID, expectedProps, deleted, 10*time.Second) {
			return
		}
		t.Logf("absorbManagedDrift: %s not absorbed after sync (attempt %d)", nativeID, attempt+1)
	}
	require.Failf(t, "managed drift not absorbed",
		"resource %s did not reach its absorbed state (deleted=%v) after %d syncs", nativeID, deleted, maxSyncAttempts)
}

// absorbUnmanagedDrift forces syncs until the unmanaged inventory row for
// nativeID reaches its absorbed end state, mirroring absorbManagedDrift.
func (h *TestHarness) absorbUnmanagedDrift(t *testing.T, model *StateModel, nativeID, expectedProps string, deleted bool) {
	t.Helper()
	const maxSyncAttempts = 3
	for attempt := range maxSyncAttempts {
		if !h.forceSyncAndAwait(t, model, 10*time.Second) {
			// Check inventory even when the sync left no surviving command.
			t.Logf("absorbUnmanagedDrift: no sync command observed (attempt %d)", attempt+1)
		}
		if h.waitForAbsorbedInventory(t, "managed:false", nativeID, expectedProps, deleted, 10*time.Second) {
			// Convergence proves this row's predicted transition even if its
			// sync receipt was missed. Do not advance other unobserved rows.
			if model != nil {
				if resource := model.UnmanagedResources[nativeID]; resource != nil {
					resource.PresentInInventory = !deleted
					resource.InventoryProperties = expectedProps
				}
			}
			return
		}
		t.Logf("absorbUnmanagedDrift: %s not absorbed after sync (attempt %d)", nativeID, attempt+1)
	}
	require.Failf(t, "unmanaged drift not absorbed",
		"unmanaged resource %s did not reach its absorbed state (deleted=%v) after %d syncs", nativeID, deleted, maxSyncAttempts)
}

// waitForAbsorbedInventory polls the inventory selected by query until the row
// for nativeID is gone (deleted=true) or its properties json-equal
// expectedProps.
func (h *TestHarness) waitForAbsorbedInventory(t *testing.T, query, nativeID, expectedProps string, deleted bool, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		forma, err := h.client.ExtractResources(query)
		if err == nil {
			var row *pkgmodel.Resource
			if forma != nil {
				for i := range forma.Resources {
					if forma.Resources[i].NativeID == nativeID {
						row = &forma.Resources[i]
						break
					}
				}
			}
			if deleted && row == nil {
				return true
			}
			if !deleted && row != nil && jsonEqual(string(row.Properties), expectedProps) {
				return true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func (h *TestHarness) executeCloudCreate(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()
	// The generator draws native ids from a small pool, so an id can repeat
	// within a sequence. Re-creating an entry the model already tracks as
	// present is an out-of-band MODIFY of that resource, not a create:
	// discovery only ingests unknown native ids, so it can never converge
	// the model's fresh CloudProperties with the already-ingested row (that
	// is sync absorption, which OpCloudModify exercises). Skip the op.
	if res := model.UnmanagedResources[op.NativeID]; res != nil && (res.PresentInCloud || res.PresentInInventory) {
		t.Logf("[op %d] CloudCreate: %s → skipped (already present out-of-band)", op.SequenceNum, op.NativeID)
		return
	}
	h.putCloudStateWithRetry(t, op.NativeID, op.ResourceType, op.Properties)
	model.ApplyUnmanagedCloudCreate(op.NativeID, op.ResourceType, op.Properties)
	t.Logf("[op %d] CloudCreate: %s (%s)", op.SequenceNum, op.NativeID, op.ResourceType)

	for _, child := range op.CloudChildren {
		h.putCloudStateWithRetry(t, child.NativeID, child.ResourceType, child.Properties)
		model.ApplyUnmanagedCloudCreate(child.NativeID, child.ResourceType, child.Properties)
		t.Logf("[op %d] CloudCreate child: %s (%s)", op.SequenceNum, child.NativeID, child.ResourceType)
	}
}

func (h *TestHarness) putCloudStateWithRetry(t *testing.T, nativeID, resourceType, properties string) {
	t.Helper()
	if err := h.TryPutCloudState(nativeID, resourceType, properties); err == nil {
		return
	}
	h.RestartAgent(t, 30*time.Second)
	require.NoError(t, h.TryPutCloudState(nativeID, resourceType, properties), "PutCloudState failed")
}

func (h *TestHarness) deleteCloudStateWithRetry(t *testing.T, nativeID string) {
	t.Helper()
	if err := h.TryDeleteCloudState(nativeID); err == nil {
		return
	}
	h.RestartAgent(t, 30*time.Second)
	require.NoError(t, h.TryDeleteCloudState(nativeID), "DeleteCloudState failed")
}

// verifyPostApplyProperties checks resource properties after a successful
// blocking apply. For reconcile: exact match. For patch: superset.
//
// The inventory may not reflect the latest command's changes immediately
// because the ResourcePersister processes updates asynchronously after the
// command reaches "Success". We poll briefly to account for this lag.
func (h *TestHarness) verifyPostApplyProperties(t *testing.T, op *Operation, mode pkgmodel.FormaApplyMode, stackLabel string, model *StateModel) {
	t.Helper()

	// Build the expected properties per resource label
	desiredProps := make(map[string]string)
	labels := make([]string, len(op.ResourceIDs))
	if model != nil && model.Pool != nil {
		pool := model.Pool
		for i, id := range op.ResourceIDs {
			label := pool.LabelForStack(stackLabel, id)
			labels[i] = label
			if pool.IsParent(id) {
				desiredProps[label] = strings.Replace(op.Properties, `"NAME"`, `"`+label+`"`, 1)
			} else {
				parentLabel := pool.ParentLabelForStack(stackLabel, id)
				props := strings.Replace(op.ChildProperties, `"NAME"`, `"`+label+`"`, 1)
				props = strings.Replace(props, `"PARENT_ID"`, `"`+parentLabel+`"`, 1)
				desiredProps[label] = props
			}
		}
	} else {
		for i, id := range op.ResourceIDs {
			label := resourceLabelForStack(stackLabel, id)
			labels[i] = label
			desiredProps[label] = strings.Replace(op.Properties, `"NAME"`, `"`+label+`"`, 1)
		}
	}

	// Poll inventory until properties match or timeout.
	// The ResourcePersister processes updates asynchronously after the changeset
	// completes. With resolvable references ($res), the resolution step adds
	// extra processing time, so we allow a generous timeout.
	deadline := time.Now().Add(10 * time.Second)
	var lastViolations []Violation
	for time.Now().Before(deadline) {
		forma, err := h.client.ExtractResources("managed:true")
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}

		var inventory []pkgmodel.Resource
		if forma != nil {
			inventory = forma.Resources
		}

		if mode == pkgmodel.FormaApplyModeReconcile {
			lastViolations = CheckReconcileProperties(inventory, labels, desiredProps)
		} else {
			lastViolations = CheckPatchProperties(inventory, labels, desiredProps)
		}

		// Add resolvable reference checks for hierarchical resources
		if len(lastViolations) == 0 && model != nil && model.Pool != nil {
			// Build provider inventory by filtering resources on the provider stack.
			var providerInventory []pkgmodel.Resource
			if model.ProviderStackLabel != "" {
				for _, res := range inventory {
					if res.Stack == model.ProviderStackLabel {
						providerInventory = append(providerInventory, res)
					}
				}
			}
			lastViolations = CheckResolvableProperties(inventory, model.Pool, stackLabel, op.ResourceIDs,
				providerInventory, model.ProviderStackLabel)
		}

		if len(lastViolations) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}

	for _, v := range lastViolations {
		t.Logf("post-apply property violation: %s", v.Message)
	}
	require.Empty(t, lastViolations, "post-apply property violations")
}

// successfulResourceIDs returns the subset of resource IDs whose DrawnOutcomes
// indicate success (or all IDs if DrawnOutcomes is nil).
//
// The success check is context-sensitive:
//   - For resources that don't yet exist (creates): only CRUDSteps matter.
//     The plugin doesn't do a Read before Create, so ReadSteps failures are irrelevant.
//   - For existing resources (updates/deletes): both ReadSteps and CRUDSteps matter.
//     The ResourceUpdater does a Read before Update/Delete.
//
// When pool is non-nil and isDestroy is false (i.e. an apply/create operation),
// a resource is also considered failed if any of its ancestors in the operation
// set has a failure outcome. This mirrors the agent's behavior: the changeset
// executor processes resources in dependency order, and when a parent create
// fails, all dependents are marked as failed too.
func successfulResourceIDs(op *Operation, stackIdx int, ids []int, pool *ResourcePool, isDestroy bool, model *StateModel) []int {
	if op.DrawnOutcomes == nil {
		return ids // No failure injection — all succeed
	}

	// Build a set of IDs in this operation for fast lookup.
	idSet := make(map[int]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}

	// isOwnOutcomeSuccess checks whether this resource's own drawn outcome
	// indicates success (or has no outcome at all).
	isOwnOutcomeSuccess := func(id int) bool {
		key := outcomeKey(stackIdx, id)
		outcome, exists := op.DrawnOutcomes[key]
		if !exists {
			return true
		}
		res := model.Resource(stackIdx, id)
		resourceExists := res != nil && res.State == StateExists
		if resourceExists {
			// Existing resource being Updated or Deleted → Read+CRUD chain.
			// Both ReadSteps and CRUDSteps must succeed.
			return willOperationSucceed(outcome.ReadSteps) && willOperationSucceed(outcome.CRUDSteps)
		}
		// New resource → Create only. ReadSteps are irrelevant.
		return willOperationSucceed(outcome.CRUDSteps)
	}

	var success []int
	for _, id := range ids {
		ownSuccess := isOwnOutcomeSuccess(id)

		if !ownSuccess {
			continue
		}

		// For creates: check two failure conditions up the ancestor chain:
		// 1. An ancestor in the operation set has a failure outcome → cascade failure
		// 2. An ancestor NOT in the operation set doesn't exist → parent missing
		if pool != nil && !isDestroy {
			ancestorFailed := false
			cur := id
			for {
				parentIdx := pool.Slots[cur].ParentIndex
				if parentIdx == -1 {
					break
				}
				if idSet[parentIdx] {
					// Ancestor is in the operation set: check its drawn outcome.
					if !isOwnOutcomeSuccess(parentIdx) {
						ancestorFailed = true
						break
					}
				} else {
					// Ancestor is NOT in the operation set: it must already exist.
					// If it doesn't, the agent can't create this child.
					parentRes := model.Resource(stackIdx, parentIdx)
					if parentRes == nil || parentRes.State != StateExists {
						ancestorFailed = true
						break
					}
				}
				cur = parentIdx
			}
			if ancestorFailed {
				continue
			}
		}

		success = append(success, id)
	}
	return success
}

// DrainPendingCommands waits for all accepted commands to reach a terminal
// state, then corrects the model in reverse order (most recent command first)
// so that when concurrent commands affect the same resource, the latest
// command's outcome takes precedence.
func (h *TestHarness) DrainPendingCommands(t *testing.T, model *StateModel, timeout time.Duration) {
	t.Helper()

	// Step 1: Collect all command outcomes. Commands marked Resolved were
	// already handled by the cancel handler but are kept in AcceptedCommands
	// so their corrections take precedence during reverse-order processing.
	// AcceptedCommands can include a stack-expirer destroy tracked by
	// executeCheckTTL alongside user commands, and that command never
	// appears over the user-only command-status API, so observe every
	// accepted command via the datastore instead.
	var drained []drainedCommand
	for _, ac := range model.AcceptedCommands {
		cmd, ok := h.waitForCommandInDB(ac.CommandID, timeout)
		if !ok {
			t.Logf("DrainPendingCommands: command %s timed out", ac.CommandID)
			drained = append(drained, drainedCommand{ac: ac, cmd: nil})
		} else {
			t.Logf("DrainPendingCommands: command %s completed (state=%s, resolved=%v)", ac.CommandID, cmd.State, ac.Resolved)
			drained = append(drained, drainedCommand{ac: ac, cmd: cmd})
		}
	}

	// Step 2: Process corrections in reverse order (most recent first).
	// Track which resources have been corrected so earlier commands don't
	// override later ones. This handles concurrent commands on the same
	// resource: the latest command's outcome wins.
	//
	corrected := make(map[struct{ stackIdx, slotIdx int }]bool)
	for i := len(drained) - 1; i >= 0; i-- {
		dc := drained[i]
		if dc.cmd != nil {
			correctModelFromCommandOutcome(t, dc.cmd, model, model.Pool, dc.ac.Snapshots, corrected, dc.ac.IsReconcile, dc.ac.SupersededSlots, dc.ac.Rename)
		}
	}
	h.reconcileAmbiguousFailedCommands(t, model, drained)
	model.AcceptedCommands = nil

	// If any stack has an expired TTL, the background StackExpirer will
	// eventually destroy it. We need to ensure that destruction completes
	// before reconciling the model. Poll until ForceCheckTTL processes the
	// expired stack or inventory confirms the resources are gone.
	h.drainExpiredTTLStacks(t, model)

	// After all commands are drained, any TTL that was blocked by active
	// commands is now unblocked. Do one final check to catch it.
	h.ForceCheckTTLAndWait(t, model)
}

func (h *TestHarness) reconcileAmbiguousFailedCommands(t *testing.T, model *StateModel, drained []drainedCommand) {
	t.Helper()
	opLog, err := h.TryGetOperationLog()
	if err != nil {
		t.Logf("reconcileAmbiguousFailedCommands: skipping operation-log inspection: %v", err)
		return
	}
	activitySeen := false
	for _, dc := range drained {
		if dc.cmd == nil || dc.cmd.State == "Success" {
			continue
		}
		if hasOperationLogActivity(operationLogWindow(opLog, dc.ac.OpLogSize)) {
			activitySeen = true
			break
		}
	}
	if activitySeen {
		t.Logf("reconcileAmbiguousFailedCommands: observed plugin activity for ambiguous failed commands; relying on command-response reconciliation for non-cross-stack resources")
	}
}

// --- Stack setup and policy helpers ---

// setupTest lets setup failures belong to the current rapid property case, as
// well as supporting ordinary testing.T callers.
type setupTest interface {
	require.TestingT
	Helper()
	Logf(string, ...any)
}

// SetupStacks requires a successful initial apply on every stack, then verifies
// the modeled resources are persisted before chaos begins. These required
// commands witness effective work even when later random operations all reject.
func (h *TestHarness) SetupStacks(t setupTest, model *StateModel, config PropertyTestConfig) {
	t.Helper()

	// TTL destroy can mark slots authoritative in a previous iteration.
	model.AuthoritativeSlots = make(map[string]bool)
	model.DeletedNativeIDs = make(map[string]string)

	for stackIdx := range model.Stacks {
		stackLabel := model.Stack(stackIdx).Label
		ids := []int{0}
		forma := FormaFromStackResources(stackLabel, ids, nil)
		resp, err := h.client.ApplyForma(forma, pkgmodel.FormaApplyModeReconcile, false, clientID, false)
		require.NoError(t, err, "SetupStacks: stack %s apply rejected", stackLabel)
		require.NotNil(t, resp, "SetupStacks: stack %s apply returned no response", stackLabel)
		require.True(t, resp.Simulation.ChangesRequired, "SetupStacks: stack %s initial apply must require changes", stackLabel)
		cmd, ok := h.waitForCommand(resp.CommandID, defaultCommandTimeout)
		require.True(t, ok, "SetupStacks: stack %s command %s timed out", stackLabel, resp.CommandID)
		require.Equal(t, "Success", cmd.State, "SetupStacks: stack %s command %s failed", stackLabel, resp.CommandID)
		props := resourceProperties(stackLabel, ids)
		model.ApplyCreated(stackIdx, ids, props)
		model.SaveLastReconcile(stackIdx, ids, model.CurrentProperties(stackIdx, ids))
		t.Logf("SetupStacks: stack %s created with %d resources", stackLabel, len(ids))
	}

	// ResourcePersister can lag behind terminal command status. Wait for the
	// actual inventory to match the initial model, without changing the model
	// to accommodate resources that were never created.
	var inventoryErr error
	var violations []Violation
	deadline := time.Now().Add(5 * time.Second)
	for {
		forma, err := h.client.ExtractResources("managed:true")
		inventoryErr = err
		var inventory []pkgmodel.Resource
		if forma != nil {
			inventory = forma.Resources
		}
		violations = CheckModelVsInventory(model, inventory)
		if err == nil && len(violations) == 0 {
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(t, inventoryErr, "SetupStacks: initial inventory unavailable")
	require.Empty(t, violations, "SetupStacks: initial inventory must match the model")
}

// ForceCheckTTLAndWait triggers a TTL check. If stacks have expired, the agent
// destroys them and we wait for the commands to complete.
func (h *TestHarness) ForceCheckTTLAndWait(t *testing.T, model *StateModel) {
	t.Helper()

	resp, err := h.client.ForceCheckTTL()
	if err != nil {
		t.Logf("ForceCheckTTLAndWait: error: %v", err)
		return
	}

	if len(resp.ExpiredStacks) == 0 {
		t.Logf("ForceCheckTTLAndWait: no expired stacks")
		return
	}

	t.Logf("ForceCheckTTLAndWait: expired stacks: %v", resp.ExpiredStacks)

	for i, expiredLabel := range resp.ExpiredStacks {
		if i >= len(resp.CommandIDs) {
			break
		}
		commandID := resp.CommandIDs[i]

		// Find the stack index for this label.
		stackIdx := -1
		for s := range model.Stacks {
			if model.Stacks[s].Label == expiredLabel {
				stackIdx = s
				break
			}
		}
		if stackIdx == -1 {
			continue
		}

		// Wait for the destroy command and apply outcomes to the model. This
		// command is stack-expirer sourced, so it never appears over the
		// user-only command-status API; observe it via the datastore instead.
		cmd, ok := h.waitForCommandInDB(commandID, defaultCommandTimeout)
		if !ok {
			t.Logf("ForceCheckTTLAndWait: command %s timed out", commandID)
			continue
		}
		applyCommandOutcomeToModel(t, cmd, model, model.Pool)
		if cmd.State == "Success" {
			// Mark ALL resources deleted by the TTL command as authoritative,
			// including cascade deletes on other stacks. This prevents stale
			// commands (processed later via reconcileCompletedAcceptedCommands)
			// from re-creating resources that the TTL destroyed.
			for _, ru := range cmd.ResourceUpdates {
				if ru.Operation == "delete" && ru.State == "Success" {
					si, sli := resolveResourceUpdateSlot(model, model.Pool, ru)
					if si >= 0 && sli >= 0 {
						model.MarkAuthoritativeSlot(si, sli)
					}
					// Also clean up cloud state so CheckInvariants doesn't
					// see a phantom (inventory removed, cloud state stale).
					if ru.NativeID != "" {
						h.TryDeleteCloudState(ru.NativeID)
					}
				}
			}
			// TTL expiry is modeled as whole-stack deletion. The returned command
			// response is not guaranteed to enumerate every slot the model tracks,
			// so we normalize the full stack to NotExist once the TTL command
			// succeeds. ApplyDestroyed is idempotent, so this is safe even when
			// the command response already covered some or all of these resources.
			for slotIdx := range model.Stack(stackIdx).Resources {
				if model.Stack(stackIdx).Resources[slotIdx] != nil {
					model.ApplyDestroyed(stackIdx, []int{slotIdx})
					model.MarkAuthoritativeSlot(stackIdx, slotIdx)
				}
			}

			// The TTL policy uses OnDependents:"cascade", so cross-stack
			// children on OTHER stacks that reference the expired stack's
			// resources are also destroyed by the agent. Mark them in the model.
			if model.Pool != nil && expiredLabel == model.ProviderStackLabel {
				for otherStackIdx := range model.Stacks {
					if otherStackIdx == stackIdx {
						continue
					}
					for slotIdx := range model.Stack(otherStackIdx).Resources {
						if model.Pool.IsCrossStack(slotIdx) && model.Stack(otherStackIdx).Resources[slotIdx] != nil {
							// Clean up cloud state before clearing NativeID
							if nid := model.GetNativeID(otherStackIdx, slotIdx); nid != "" {
								h.TryDeleteCloudState(nid)
							}
							model.ApplyDestroyed(otherStackIdx, []int{slotIdx})
							model.MarkAuthoritativeSlot(otherStackIdx, slotIdx)
							model.ClearNativeID(otherStackIdx, slotIdx)
							t.Logf("ForceCheckTTLAndWait: cascade-destroyed cross-stack slot stack=%s slot=%d (provider %s expired)",
								model.Stack(otherStackIdx).Label, slotIdx, expiredLabel)
						}
					}
				}
			}

			// Every command still in AcceptedCommands was accepted before this
			// destroy was observed, so its outcomes for the destroyed slots are
			// stale. The drain's per-pass corrected map cannot express that (the
			// TTL command is folded in here, not drained), and the authoritative
			// mark alone does not survive a stale create-Success RU — the
			// correction path lets creates clear authoritative status. Mark the
			// destroyed slots superseded on the surviving commands so their
			// corrections skip them.
			var destroyedRefs []ResourceSlotRef
			for slotIdx := range model.Stack(stackIdx).Resources {
				destroyedRefs = append(destroyedRefs, ResourceSlotRef{StackIndex: stackIdx, SlotIndex: slotIdx})
			}
			if model.Pool != nil && expiredLabel == model.ProviderStackLabel {
				for otherStackIdx := range model.Stacks {
					if otherStackIdx == stackIdx {
						continue
					}
					for slotIdx := range model.Stack(otherStackIdx).Resources {
						if model.Pool.IsCrossStack(slotIdx) {
							destroyedRefs = append(destroyedRefs, ResourceSlotRef{StackIndex: otherStackIdx, SlotIndex: slotIdx})
						}
					}
				}
			}
			model.SupersedeSlots(destroyedRefs)
		}
		model.Stacks[stackIdx].TTLExpired = false
		t.Logf("ForceCheckTTLAndWait: stack %s command %s completed: %s", expiredLabel, commandID, cmd.State)

		if cmd.State == "Success" {
			// Purge accepted commands whose requested slots all fall within
			// the destroyed stack. Their outcomes are stale — the TTL destroy
			// is the ground truth. Without this, reconcileCompletedAcceptedCommands
			// or DrainPendingCommands would process the stale command response
			// (e.g. op=create from a SetTTLPolicy reconcile-apply) and override
			// the model state set by the TTL destroy.
			filtered := model.AcceptedCommands[:0]
			for _, ac := range model.AcceptedCommands {
				superseded := len(ac.RequestedSlots) > 0
				for _, ref := range ac.RequestedSlots {
					if ref.StackIndex != stackIdx {
						superseded = false
						break
					}
				}
				if superseded {
					t.Logf("ForceCheckTTLAndWait: purging superseded command %s (all slots in destroyed stack %s)",
						ac.CommandID, expiredLabel)
				} else {
					filtered = append(filtered, ac)
				}
			}
			model.AcceptedCommands = filtered
		}
	}
}

// drainExpiredTTLStacks ensures that any stacks with expired TTL policies are
// fully destroyed before returning. Polls ForceCheckTTL until the expired
// stacks are processed via command responses, which update the model through
// ForceCheckTTLAndWait → applyCommandOutcomeToModel.
func (h *TestHarness) drainExpiredTTLStacks(t *testing.T, model *StateModel) {
	t.Helper()

	hasExpired := false
	for _, stack := range model.Stacks {
		if stack.TTLExpired {
			hasExpired = true
			break
		}
	}
	if !hasExpired {
		return
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		h.ForceCheckTTLAndWait(t, model)

		stillExpired := false
		for _, stack := range model.Stacks {
			if stack.TTLExpired {
				stillExpired = true
				break
			}
		}
		if !stillExpired {
			return
		}

		// ForceCheckTTL returned "no expired stacks" but model still has
		// TTLExpired=true. Active commands are blocking expiry. Keep polling.
		time.Sleep(250 * time.Millisecond)
	}

	// Polling exhausted but stacks are still marked expired. The StackExpirer
	// is blocked by active commands on the stack (GetExpiredStacks excludes
	// stacks with in-progress commands). The resources are still alive.
	// Clear TTLExpired so the model doesn't loop. The TTL will fire when
	// the blocking commands complete — the next iteration's DrainPendingCommands
	// and ForceCheckTTLAndWait will handle it.
	for i, stack := range model.Stacks {
		if stack.TTLExpired {
			t.Logf("drainExpiredTTLStacks: stack %s TTL blocked by active commands, deferring", stack.Label)
			model.Stacks[i].TTLExpired = false
		}
	}
}

// dumpRawResourceRows queries the raw SQLite database to show all rows for
// duplicate resources. This reveals whether duplicates have different KSUIDs
// (pointing to a TOCTOU race in conflict detection) or different versions
// (pointing to a version deduplication issue).
func (h *TestHarness) dumpRawResourceRows(t *testing.T, resources []pkgmodel.Resource, seen map[string]int) {
	t.Helper()

	dbPath := h.dbPath
	if dbPath == "" || dbPath == ":memory:" {
		t.Logf("dumpRawResourceRows: cannot query in-memory DB directly")
		return
	}

	db, err := sql.Open("sqlite3", dbPath+"?mode=ro")
	if err != nil {
		t.Logf("dumpRawResourceRows: failed to open DB: %v", err)
		return
	}
	defer db.Close()

	// Collect the duplicate keys
	for key, count := range seen {
		if count <= 1 {
			continue
		}
		parts := strings.SplitN(key, "/", 3)
		if len(parts) != 3 {
			continue
		}
		stack, resType, label := parts[0], parts[1], parts[2]

		rows, err := db.Query(`
			SELECT uri, ksuid, version, native_id, operation, command_id, managed
			FROM resources
			WHERE stack = ? AND type = ? AND label = ?
			ORDER BY version DESC`,
			stack, resType, label)
		if err != nil {
			t.Logf("dumpRawResourceRows: query failed for %s: %v", key, err)
			continue
		}

		t.Logf("--- RAW DB ROWS for %s (ExtractResources returned %d) ---", key, count)
		rowCount := 0
		for rows.Next() {
			var uri, ksuid, version, nativeID, operation, commandID string
			var managed int
			if err := rows.Scan(&uri, &ksuid, &version, &nativeID, &operation, &commandID, &managed); err != nil {
				t.Logf("  scan error: %v", err)
				continue
			}
			t.Logf("  row: uri=%s ksuid=%s version=%s native_id=%s op=%s cmd=%s managed=%d",
				uri, ksuid, version, nativeID, operation, commandID, managed)
			rowCount++
		}
		rows.Close()
		t.Logf("--- END (%d rows) ---", rowCount)
	}
}

// --- Forma builders ---

// FormaFromResourceIDs builds a forma containing the resources at the given
// pool indices on the default stack. Used by smoke tests and ResetAgentState.
func FormaFromResourceIDs(ids []int) *pkgmodel.Forma {
	return FormaFromStackResources("default", ids, nil)
}

// FormaFromStackResources builds a forma containing the resources at the given
// pool indices on the specified stack, using the given properties template.
// The "NAME" placeholder in propsTemplate is replaced with each resource's label.
// FormaFromStackResources builds a forma containing the resources at the given
// slot indices. labelOverrides, if non-nil, maps slot index -> custom label;
// for slots present in the map, the override is used instead of the default
// index-derived label. Used to support OpRename: after a rename, the slot's
// label override flows into subsequent applies so the renamed resource is
// addressed by its new label.
func FormaFromStackResources(stackLabel string, ids []int, labelOverrides map[int]string, propsTemplate ...string) *pkgmodel.Forma {
	template := `{"Name":"NAME","Value":"v1","SetTags":[],"EntityTags":[],"OrderedItems":[]}`
	if len(propsTemplate) > 0 && propsTemplate[0] != "" {
		template = propsTemplate[0]
	}

	resources := make([]pkgmodel.Resource, len(ids))
	for i, id := range ids {
		name := resourceLabelForStack(stackLabel, id)
		if override, ok := labelOverrides[id]; ok && override != "" {
			name = override
		}
		props := strings.Replace(template, `"NAME"`, `"`+name+`"`, 1)
		resources[i] = pkgmodel.Resource{
			Label:      name,
			Type:       "Test::Generic::Resource",
			Stack:      stackLabel,
			Target:     "test-target",
			Properties: json.RawMessage(props),
			Schema:     testResourceSchema,
			Managed:    true,
		}
	}

	return &pkgmodel.Forma{
		Stacks: []pkgmodel.Stack{
			{Label: stackLabel},
		},
		Resources: resources,
		Targets: []pkgmodel.Target{
			{
				Label:        "test-target",
				Namespace:    "Test",
				Discoverable: true,
			},
		},
	}
}

// FormaFromPoolResources builds a forma using the resource pool, with correct
// types, schemas, and resolvable ParentId references for child/grandchild slots.
// parentProps is the properties template for Test::Generic::Resource (with "NAME" placeholder).
// childProps is the properties template for child/grandchild types (with "NAME" and "PARENT_ID" placeholders).
// labelOverrides, if non-nil, maps slot index -> custom label for slots on
// this stack and takes priority over the pool's default LabelForStack
// derivation. It applies both to a resource's own label and to the parent
// labels in child `$res` references, so a renamed parent stays referenced
// by its current label. providerLabelOverrides is the same map for the
// provider stack (stack 0), consulted for cross-stack parent references.
func FormaFromPoolResources(pool *ResourcePool, stackLabel string, providerStackLabel string, ids []int,
	parentProps string, childProps string, labelOverrides map[int]string, providerLabelOverrides map[int]string) *pkgmodel.Forma {

	resources := make([]pkgmodel.Resource, 0, len(ids))

	for _, idx := range ids {
		slot := pool.Slots[idx]
		label := pool.LabelForStack(stackLabel, idx)
		if override, ok := labelOverrides[idx]; ok && override != "" {
			label = override
		}

		switch {
		case pool.IsParent(idx):
			// Parent resource — use parent properties template
			props := strings.Replace(parentProps, `"NAME"`, `"`+label+`"`, 1)
			resources = append(resources, pkgmodel.Resource{
				Label:      label,
				Type:       slot.Type,
				Stack:      stackLabel,
				Target:     "test-target",
				Properties: json.RawMessage(props),
				Schema:     testResourceSchema,
				Managed:    true,
			})

		case pool.IsCrossStack(idx):
			// Cross-stack slots only exist on consumer stacks (stacks 1+).
			// Provider stack (stack 0) skips them.
			if stackLabel == providerStackLabel {
				continue
			}
			props := strings.Replace(childProps, `"NAME"`, `"`+label+`"`, 1)
			parentLabel := pool.CrossStackParentLabelForStack(providerStackLabel, idx)
			if override, ok := providerLabelOverrides[pool.Slots[idx].CrossStackParentSlot]; ok && override != "" {
				parentLabel = override
			}
			parentType := pool.CrossStackParentType(idx)
			resObj, _ := json.Marshal(map[string]any{
				"$res":      true,
				"$label":    parentLabel,
				"$type":     parentType,
				"$stack":    providerStackLabel,
				"$property": "Name",
			})
			props = strings.Replace(props, `"PARENT_ID"`, string(resObj), 1)
			resources = append(resources, pkgmodel.Resource{
				Label:      label,
				Type:       slot.Type,
				Stack:      stackLabel,
				Target:     "test-target",
				Properties: json.RawMessage(props),
				Schema:     testChildResourceSchema,
				Managed:    true,
			})

		default:
			// Child or grandchild — use child properties template with resolvable ParentId
			props := strings.Replace(childProps, `"NAME"`, `"`+label+`"`, 1)

			// Build the resolvable $res object for ParentId.
			// The metastructure expects {"$res":true, "$label":"...", "$type":"...",
			// "$stack":"...", "$property":"..."} — NOT raw {"$ref":"formae://..."}.
			parentLabel := pool.ParentLabelForStack(stackLabel, idx)
			if override, ok := labelOverrides[pool.Slots[idx].ParentIndex]; ok && override != "" {
				parentLabel = override
			}
			parentType := pool.ParentType(idx)
			resObj, _ := json.Marshal(map[string]any{
				"$res":      true,
				"$label":    parentLabel,
				"$type":     parentType,
				"$stack":    stackLabel,
				"$property": "Name",
			})
			props = strings.Replace(props, `"PARENT_ID"`, string(resObj), 1)

			resources = append(resources, pkgmodel.Resource{
				Label:      label,
				Type:       slot.Type,
				Stack:      stackLabel,
				Target:     "test-target",
				Properties: json.RawMessage(props),
				Schema:     testChildResourceSchema,
				Managed:    true,
			})
		}
	}

	return &pkgmodel.Forma{
		Stacks: []pkgmodel.Stack{
			{Label: stackLabel},
		},
		Resources: resources,
		Targets: []pkgmodel.Target{
			{
				Label:        "test-target",
				Namespace:    "Test",
				Discoverable: true,
			},
		},
	}
}

// resourceLabelForStack returns the label for a resource on a specific stack.
func resourceLabelForStack(stackLabel string, idx int) string {
	return fmt.Sprintf("res-%s-%s", stackLabel, string(rune('a'+idx)))
}

// resourceProperties returns the properties JSON for the given resource IDs on a stack,
// based on a properties template. If no template is provided, uses a default.
func resourceProperties(stackLabel string, ids []int, propsTemplate ...string) string {
	if len(ids) == 0 {
		return ""
	}
	template := `{"Name":"NAME","Value":"v1","SetTags":[],"EntityTags":[],"OrderedItems":[]}`
	if len(propsTemplate) > 0 && propsTemplate[0] != "" {
		template = propsTemplate[0]
	}
	name := resourceLabelForStack(stackLabel, ids[0])
	return strings.Replace(template, `"NAME"`, `"`+name+`"`, 1)
}

func containsInt(slice []int, val int) bool {
	for _, v := range slice {
		if v == val {
			return true
		}
	}
	return false
}

// --- Response queue programming helpers ---

// buildPluginOpSequences converts DrawnOutcomes to PluginOpSequences that can
// be programmed into the test plugin's response queue.
//
// For each resource slot in the operation:
//   - If the resource doesn't exist -> it will be a Create: program Create steps with Name as match key
//   - If the resource exists -> it will be a Read+Update or Read+Delete: program Read and CRUD steps with NativeID as match key
func buildPluginOpSequences(
	drawnOutcomes map[string]DrawnOutcome,
	stackIndex int,
	stackLabel string,
	resourceIDs []int,
	model *StateModel,
	isDestroy bool,
	pool *ResourcePool,
) []testcontrol.PluginOpSequence {
	if drawnOutcomes == nil {
		return nil
	}

	// Build a set of IDs in this operation for ancestor lookups.
	idSet := make(map[int]bool, len(resourceIDs))
	for _, id := range resourceIDs {
		idSet[id] = true
	}

	// isOwnOutcomeSuccess checks whether a resource's own drawn outcome
	// indicates success (matching the logic in successfulResourceIDs).
	isOwnOutcomeSuccess := func(id int) bool {
		key := outcomeKey(stackIndex, id)
		outcome, exists := drawnOutcomes[key]
		if !exists {
			return true
		}
		res := model.Resource(stackIndex, id)
		resourceExists := res != nil && res.State == StateExists
		if resourceExists {
			// Existing resource being Updated or Deleted → Read+CRUD chain.
			return willOperationSucceed(outcome.ReadSteps) && willOperationSucceed(outcome.CRUDSteps)
		}
		// New resource → Create, but a slot with resolvables first goes through a
		// ResolveCache read of the referenced resource. Drawn ReadSteps model that
		// phase explicitly.
		if hasResolveReadPhase(pool, id) {
			return willOperationSucceed(outcome.ReadSteps) && willOperationSucceed(outcome.CRUDSteps)
		}
		return willOperationSucceed(outcome.CRUDSteps)
	}

	// isCascadeFailed checks whether this resource will fail due to ancestry:
	// either an ancestor in the operation set has a failure outcome (cascade),
	// or an ancestor NOT in the operation set doesn't exist (missing parent).
	// In both cases the agent never attempts the child operation, so we must
	// not program responses for it.
	isCascadeFailed := func(id int) bool {
		if pool == nil || isDestroy {
			return false
		}
		cur := id
		for {
			parentIdx := pool.Slots[cur].ParentIndex
			if parentIdx == -1 {
				return false
			}
			if idSet[parentIdx] {
				if !isOwnOutcomeSuccess(parentIdx) {
					return true
				}
			} else {
				parentRes := model.Resource(stackIndex, parentIdx)
				if parentRes == nil || parentRes.State != StateExists {
					return true
				}
			}
			cur = parentIdx
		}
	}

	var sequences []testcontrol.PluginOpSequence

	for _, slotIdx := range resourceIDs {
		// Skip cascade-failed resources: their operations will never reach
		// the plugin, so programming responses would leave stale entries
		// in the queue that poison future commands.
		if isCascadeFailed(slotIdx) {
			continue
		}

		key := outcomeKey(stackIndex, slotIdx)
		outcome, ok := drawnOutcomes[key]
		if !ok {
			continue // no drawn outcome for this slot — will succeed by default
		}

		// The label the forma carries for this slot — rename-overlay aware,
		// so failure injection keeps working after a slot has been renamed.
		label := model.LabelForResource(stackIndex, slotIdx)

		res := model.Stack(stackIndex).Resources[slotIdx]
		exists := res != nil && res.State == StateExists

		if exists {
			// Resource exists -> will be Read+Update or Read+Delete
			nativeID := model.GetNativeID(stackIndex, slotIdx)
			if nativeID == "" {
				continue // can't program without NativeID
			}

			crudOp := "Update"
			if isDestroy {
				crudOp = "Delete"
			}

			// Program Read steps, then CRUD steps only if Read will succeed.
			if len(outcome.ReadSteps) > 0 {
				sequences = append(sequences, testcontrol.PluginOpSequence{
					MatchKey:  nativeID,
					Operation: "Read",
					Steps:     outcome.ReadSteps,
				})
			}
			readWillSucceed := len(outcome.ReadSteps) == 0 || willOperationSucceed(outcome.ReadSteps)
			if readWillSucceed && len(outcome.CRUDSteps) > 0 {
				sequences = append(sequences, testcontrol.PluginOpSequence{
					MatchKey:  nativeID,
					Operation: crudOp,
					Steps:     outcome.CRUDSteps,
				})
			}
		} else {
			// Resource doesn't exist -> will be a Create
			// If the resource has resolvables, program the ResolveCache read of the
			// referenced resource first. Only program Create if that read succeeds.
			if resolveTarget, ok := resolveReadMatchKey(pool, model, stackIndex, slotIdx); ok && len(outcome.ReadSteps) > 0 {
				sequences = append(sequences, testcontrol.PluginOpSequence{
					MatchKey:  resolveTarget,
					Operation: "Read",
					Steps:     outcome.ReadSteps,
				})
			}
			if len(outcome.CRUDSteps) > 0 {
				readWillSucceed := len(outcome.ReadSteps) == 0 || willOperationSucceed(outcome.ReadSteps)
				if !hasResolveReadPhase(pool, slotIdx) || readWillSucceed {
					sequences = append(sequences, testcontrol.PluginOpSequence{
						MatchKey:  label,
						Operation: "Create",
						Steps:     outcome.CRUDSteps,
					})
				}
			}
		}
	}

	return sequences
}

func hasResolveReadPhase(pool *ResourcePool, slotIdx int) bool {
	if pool == nil || slotIdx < 0 || slotIdx >= len(pool.Slots) {
		return false
	}
	return pool.Slots[slotIdx].ParentIndex >= 0 || pool.IsCrossStack(slotIdx)
}

func resolveReadMatchKey(pool *ResourcePool, model *StateModel, stackIdx int, slotIdx int) (string, bool) {
	if pool == nil {
		return "", false
	}
	if pool.IsCrossStack(slotIdx) {
		// Cross-stack parents live on the provider stack (stack 0).
		nativeID := model.GetNativeID(0, pool.Slots[slotIdx].CrossStackParentSlot)
		return nativeID, nativeID != ""
	}
	parentIdx := pool.Slots[slotIdx].ParentIndex
	if parentIdx < 0 {
		return "", false
	}
	nativeID := model.GetNativeID(stackIdx, parentIdx)
	return nativeID, nativeID != ""
}

// willOperationSucceed returns true if the given response steps will result
// in a successful operation given the agent's retry behaviour.
// Any irrecoverable error causes immediate failure. Recoverable errors
// (Throttling) are survived if there are at most maxSurvivableErrors of them
// because the agent makes enough retry attempts for the queue to drain,
// and the next attempt gets default success.
func willOperationSucceed(steps []testcontrol.ResponseStep) bool {
	recoverable := 0
	for _, s := range steps {
		if s.ErrorCode == "" {
			continue
		}
		if s.ErrorCode == "Throttling" {
			recoverable++
		} else {
			return false // irrecoverable error → immediate failure
		}
	}
	return recoverable <= maxSurvivableErrors
}

// --- Operation to testcontrol message converters ---

// executeSetTTLPolicy applies a forma with the stack's existing resources plus
// a TTL policy. This is always blocking — we need the policy in place before
// CheckTTL can use it.
func (h *TestHarness) executeSetTTLPolicy(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()

	stackLabel := model.Stack(op.StackIndex).Label

	ttlSeconds := 86400
	if op.TTLExpired {
		ttlSeconds = 1
	}

	existingIDs := filterExistingResources(allResourceIDs(model, op.StackIndex), op.StackIndex, model)
	if len(existingIDs) == 0 {
		t.Logf("[op %d] SetTTLPolicy stack=%s → skipped (no existing resources)", op.SequenceNum, stackLabel)
		return
	}

	policy := json.RawMessage(fmt.Sprintf(`{"Type":"ttl","TTLSeconds":%d,"OnDependents":"cascade"}`, ttlSeconds))

	var forma *pkgmodel.Forma
	overrides := model.LabelOverrides(model.StackIndexByLabel(stackLabel))
	if model.Pool != nil {
		forma = FormaFromPoolResources(model.Pool, stackLabel, model.ProviderStackLabel, existingIDs,
			defaultDestroyParentProps, defaultDestroyChildProps, overrides, model.LabelOverrides(0))
	} else {
		forma = FormaFromStackResources(stackLabel, existingIDs, overrides)
	}
	// Setting a policy must not rewrite resource names, values or collections.
	// Keep each slot's predicted properties; the builders supply the reference
	// envelopes that the normalized model intentionally stores as plain values.
	for i := range forma.Resources {
		res := &forma.Resources[i]
		si, slot, found := model.findResourceSlot(res.Stack, res.Label)
		require.True(t, found, "policy resource must have a model slot")
		var props map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(model.Resource(si, slot).Properties), &props))
		if model.Pool != nil && !model.Pool.IsParent(slot) {
			var declared map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(res.Properties, &declared))
			props["ParentId"] = declared["ParentId"]
		}
		var err error
		res.Properties, err = json.Marshal(props)
		require.NoError(t, err)
	}
	for i := range forma.Stacks {
		if forma.Stacks[i].Label == stackLabel {
			forma.Stacks[i].Policies = []json.RawMessage{policy}
		}
	}

	resp, err := h.client.ApplyForma(forma, pkgmodel.FormaApplyModeReconcile, false, clientID, false)
	if err != nil {
		t.Logf("[op %d] SetTTLPolicy stack=%s → rejected: %v", op.SequenceNum, stackLabel, err)
		return
	}

	if !resp.Simulation.ChangesRequired {
		t.Logf("[op %d] SetTTLPolicy stack=%s ttlExpired=%v → no changes required", op.SequenceNum, stackLabel, op.TTLExpired)
		model.Stacks[op.StackIndex].TTLExpired = op.TTLExpired
		return
	}

	commandID := resp.CommandID
	t.Logf("[op %d] SetTTLPolicy stack=%s ttlExpired=%v → command %s", op.SequenceNum, stackLabel, op.TTLExpired, commandID)

	// Snapshot slots whose state will change: slots in the reconcile set +
	// slots NOT in the reconcile set that are currently Exists (implicit deletes).
	reconcileSet := make(map[int]bool, len(existingIDs))
	for _, id := range existingIDs {
		reconcileSet[id] = true
	}
	var snapshotIDs []int
	for id, res := range model.Stack(op.StackIndex).Resources {
		if reconcileSet[id] || res.State == StateExists {
			snapshotIDs = append(snapshotIDs, id)
		}
	}
	snapshots := model.SnapshotResources(op.StackIndex, snapshotIDs)

	// Immediate model update: SetTTLPolicy is a reconcile apply over the current
	// stack contents, so resource properties remain unchanged.
	// Reconcile guarantee: resources NOT in the forma are deleted by the
	// agent. Implicit deletes have no failure injection programmed, so
	// they always succeed. Apply the guarantee regardless of DrawnOutcomes.
	applyReconcileGuarantee(model, op.StackIndex, existingIDs)
	// SetTTLPolicy is a reconcile apply — save for ForceReconcile prediction.
	model.SaveLastReconcile(op.StackIndex, existingIDs, model.CurrentProperties(op.StackIndex, existingIDs))
	model.Stacks[op.StackIndex].TTLExpired = op.TTLExpired
	model.Stacks[op.StackIndex].TTL = true
	model.TrackAcceptedCommand(commandID, snapshots, requestedSlotRefs(op.StackIndex, existingIDs), h.currentOperationLogSize(t), true)
	t.Logf("[op %d] SetTTLPolicy stack=%s ttlExpired=%v → accepted, model updated", op.SequenceNum, stackLabel, op.TTLExpired)
}

// executeCheckTTL triggers a TTL check and processes any expired stacks.
func (h *TestHarness) executeCheckTTL(t *testing.T, op *Operation, model *StateModel) {
	t.Helper()

	resp, err := h.client.ForceCheckTTL()
	if err != nil {
		t.Logf("[op %d] CheckTTL → error: %v", op.SequenceNum, err)
		return
	}

	if len(resp.ExpiredStacks) == 0 {
		t.Logf("[op %d] CheckTTL → no expired stacks", op.SequenceNum)
		return
	}

	t.Logf("[op %d] CheckTTL → expired stacks: %v, command IDs: %v", op.SequenceNum, resp.ExpiredStacks, resp.CommandIDs)

	for i, expiredLabel := range resp.ExpiredStacks {
		if i >= len(resp.CommandIDs) {
			break
		}
		commandID := resp.CommandIDs[i]

		// Find the stack index for this label
		stackIdx := -1
		for s := range model.Stacks {
			if model.Stacks[s].Label == expiredLabel {
				stackIdx = s
				break
			}
		}
		if stackIdx == -1 {
			continue
		}

		// TTL cascades can delete dependents on other stacks. Snapshot the
		// complete closure before prediction clears any properties, so failed
		// deletes can restore their original state on every affected stack.
		resourceIDs := filterExistingResources(allResourceIDs(model, stackIdx), stackIdx, model)
		plan := planCascadeDeletes(&Operation{StackIndex: stackIdx}, model, resourceIDs)
		var snapshots []ResourceSnapshot
		for _, ref := range plan.affected {
			snapshots = append(snapshots, model.SnapshotResources(ref.StackIndex, []int{ref.SlotIndex})...)
		}
		plan.apply(model)
		model.Stacks[stackIdx].TTLExpired = false
		model.TrackAcceptedCommand(commandID, snapshots, requestedSlotRefs(stackIdx, resourceIDs), h.currentOperationLogSize(t), false)
		t.Logf("[op %d] CheckTTL stack=%s command %s → accepted, model updated (destroyed all)", op.SequenceNum, expiredLabel, commandID)
	}
}
