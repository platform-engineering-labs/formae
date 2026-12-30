// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build property

package blackbox

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/metastructure/testutil"
)

// TestPatchKeepsUndeclared_Deterministic replays the TestProperty_FullChaos
// failure seen on PR #814 without chance: a patch apply that declares only part
// of a keyed list and an empty set must keep the members it does not declare.
// The test plugin writes the update's DesiredProperties as the whole document,
// as the plugin contract allows.
func TestPatchKeepsUndeclared_Deterministic(t *testing.T) {
	testutil.RunTestFromProjectRoot(t, func(t *testing.T) {
		h := NewTestHarness(t, 10*time.Second)
		defer h.Cleanup()
		h.ResetAgentState(t)
		config := PropertyTestConfig{ResourceCount: 10, StackCount: 1}
		model := NewStateModel(config.StackCount, config.ResourceCount)
		h.SetupStacks(t, model, config)

		created := `{"Name":"NAME","Value":"v1","SetTags":["alpha"],"EntityTags":[{"Key":"env","Value":"a"},{"Key":"team","Value":"c"}],"OrderedItems":[]}`
		create := Operation{Kind: OpApply, ApplyMode: "reconcile", StackIndex: 0,
			ResourceIDs: []int{0}, Properties: created, ChildProperties: defaultDestroyChildProps, RenameSlotIndex: -1}
		h.ExecuteOperation(t, &create, model)
		h.DrainPendingCommands(t, model, 30*time.Second)
		require.Equal(t, StateExists, model.Resource(0, 0).State, "the create lands before the patch")

		patched := `{"Name":"NAME","Value":"v2","SetTags":[],"EntityTags":[{"Key":"team","Value":"d"}],"OrderedItems":[]}`
		patch := Operation{Kind: OpApply, ApplyMode: "patch", StackIndex: 0,
			ResourceIDs: []int{0}, Properties: patched, ChildProperties: defaultDestroyChildProps, RenameSlotIndex: -1}
		h.ExecuteOperation(t, &patch, model)
		h.DrainPendingCommands(t, model, 30*time.Second)

		t.Logf("model expects: %s", model.Resource(0, 0).Properties)
		managed, _, err := h.extractManagedAndUnmanagedInventory()
		require.NoError(t, err)
		var props string
		for _, r := range managed {
			if r.Stack == "stack-0" && r.Label == "res-stack-0-a" {
				props = string(r.Properties)
			}
		}
		require.NotEmpty(t, props, "the patched resource is in inventory")
		t.Logf("inventory after the patch: %s", props)
		assert.Contains(t, props, `"Value":"v2"`, "the declared change lands")
		assert.Contains(t, props, `"d"`, "the declared member change lands")
		assert.Contains(t, props, `"env"`, "a patch keeps the keyed member it does not declare")
		assert.Contains(t, props, `"alpha"`, "a patch does not empty a set it declares empty")
	})
}
