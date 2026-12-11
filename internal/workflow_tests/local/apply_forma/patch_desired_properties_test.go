// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package workflow_tests_local

import (
	"encoding/json"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/testplugin/fakeaws"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// The plugin contract (pkg/plugin/resource UpdateRequest) and the agent's own
// design (internal/metastructure/patch/desired_projection.go) promise that an
// update hands the plugin two equivalent descriptions: DesiredProperties is
// PriorProperties with PatchDocument applied, so a plugin writing the whole
// DesiredProperties and a plugin applying the patch end in the same state.
// These tests check that promise for a patch-mode apply that declares only
// part of a keyed list and of a map.

const patchDesiredCreate = `{
  "Name":"evo",
  "Mode":"a",
  "Config":{"Mode":"m","Size":1},
  "Rules":[{"Id":"r1","Action":"allow"}],
  "Steps":[{"Name":"s1"}],
  "Members":[{"Key":"k1","Value":"v1"},{"Key":"k2","Value":"v2"}],
  "Spec":{"A":"x"},
  "Tags":{"env":"dev","team":"core"},
  "Policy":{"Statement":"s"},
  "Node":{"Name":"n1","Child":{"Name":"c1"}},
  "Routes":{"r1":{"Target":"t1"}}
}`

// The patch changes one member and one tag and declares nothing else.
const patchDesiredPatch = `{
  "Name":"evo",
  "Members":[{"Key":"k2","Value":"v2b"}],
  "Tags":{"team":"platform"}
}`

// canonical sorts keyed members so documents compare by content.
func canonical(t *testing.T, doc string) string {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(doc), &m))
	if members, ok := m["Members"].([]any); ok {
		sort.Slice(members, func(i, j int) bool {
			return members[i].(map[string]any)["Key"].(string) < members[j].(map[string]any)["Key"].(string)
		})
	}
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return string(out)
}

func patchDesiredRequest(t *testing.T) (desired, priorWithPatch, cloud string) {
	t.Helper()
	e := newEvoEnvWith(t, evoOpts{declared: patchDesiredCreate})
	before := len(e.cloud.updateRequests())
	err, ok := e.applyMode(patchDesiredPatch, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
	require.NoError(t, err)
	require.True(t, ok, "the patch apply succeeds")
	reqs := e.cloud.updateRequests()
	require.Greater(t, len(reqs), before, "the patch apply sends an update")
	last := reqs[len(reqs)-1]
	applied, err := applyPatch(string(last.PriorProperties), last.PatchDocument)
	require.NoError(t, err)
	return string(last.DesiredProperties), applied, e.cloud.get()
}

// The patch itself keeps what it does not declare: a plugin applying it (the
// fake cloud here) keeps member k1, tag env and every undeclared field.
func TestPatchDesired_PatchDocumentKeepsUndeclared(t *testing.T) {
	_, priorWithPatch, cloud := patchDesiredRequest(t)
	for _, doc := range []string{priorWithPatch, cloud} {
		assert.Contains(t, doc, `"k1"`, "member k1 is kept")
		assert.Contains(t, doc, `"v2b"`, "member k2 is changed")
		assert.Contains(t, doc, `"env"`, "tag env is kept")
		assert.Contains(t, doc, `"platform"`, "tag team is changed")
		assert.Contains(t, doc, `"Policy"`, "an undeclared field is kept")
	}
}

// DesiredProperties must describe the same result as the patch.
func TestPatchDesired_DesiredPropertiesEqualsPriorWithPatchApplied(t *testing.T) {
	desired, priorWithPatch, _ := patchDesiredRequest(t)
	t.Logf("DesiredProperties sent to the plugin: %s", desired)
	t.Logf("PriorProperties + PatchDocument:      %s", priorWithPatch)
	assert.JSONEq(t, canonical(t, priorWithPatch), canonical(t, desired),
		"a plugin writing DesiredProperties must end where a plugin applying the patch ends")
}
