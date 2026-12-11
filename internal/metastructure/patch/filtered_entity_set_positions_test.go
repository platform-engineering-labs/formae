// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package patch

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/platform-engineering-labs/jsonpatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/platform-engineering-labs/formae/internal/metastructure/resolver"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// A provider-default entity set is diffed after dropping the live members the
// declaration does not name. The ops must still address the real list, which
// both the plugin (Cloud Control applies the patch to the live resource) and
// the stored prior hold; otherwise a change lands on the wrong member.

func providerDefaultRulesSchema() pkgmodel.Schema {
	return pkgmodel.Schema{Fields: []string{"Name", "Rules"}, Hints: map[string]pkgmodel.FieldHint{
		"Rules": {UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet, IndexField: "Id", HasProviderDefault: true},
	}}
}

func applyToPrior(t *testing.T, prior, patchDoc []byte) string {
	t.Helper()
	var doc any
	require.NoError(t, json.Unmarshal(prior, &doc))
	out, err := ApplyJSONPatch(doc, patchDoc)
	require.NoError(t, err, "patch %s", patchDoc)
	b, _ := json.Marshal(out)
	return string(b)
}

func TestProviderDefaultEntitySet_PatchAddressesTheRealMember(t *testing.T) {
	prior := []byte(`{"Name":"n","Rules":[{"Id":"a","Port":"80"},{"Id":"b","Port":"81"}]}`)
	declared := []byte(`{"Name":"n","Rules":[{"Id":"b","Port":"443"}]}`)
	for _, mode := range []pkgmodel.FormaApplyMode{pkgmodel.FormaApplyModePatch, pkgmodel.FormaApplyModeReconcile} {
		patchDoc, _, _, err := GeneratePatch(prior, declared, prior, declared, resolver.NewResolvableProperties(), providerDefaultRulesSchema(), nil, mode)
		require.NoError(t, err)
		assert.JSONEq(t, `{"Name":"n","Rules":[{"Id":"a","Port":"80"},{"Id":"b","Port":"443"}]}`, applyToPrior(t, prior, patchDoc),
			"%s: member b changes, member a stays (patch %s)", mode, patchDoc)
	}
}

func TestProviderDefaultEntitySet_NewMemberIsAddedAfterTheRealEnd(t *testing.T) {
	prior := []byte(`{"Name":"n","Rules":[{"Id":"a","Port":"80"},{"Id":"b","Port":"81"},{"Id":"c","Port":"82"}]}`)
	declared := []byte(`{"Name":"n","Rules":[{"Id":"b","Port":"81"},{"Id":"d","Port":"83"},{"Id":"e","Port":"84"}]}`)
	patchDoc, _, _, err := GeneratePatch(prior, declared, prior, declared, resolver.NewResolvableProperties(), providerDefaultRulesSchema(), nil, pkgmodel.FormaApplyModePatch)
	require.NoError(t, err)
	got := applyToPrior(t, prior, patchDoc)
	assert.JSONEq(t, `{"Name":"n","Rules":[{"Id":"a","Port":"80"},{"Id":"b","Port":"81"},{"Id":"c","Port":"82"},{"Id":"d","Port":"83"},{"Id":"e","Port":"84"}]}`, got, "patch %s", patchDoc)
}

func TestReaddressFilteredEntitySetOps_ReplaysShifts(t *testing.T) {
	// Real list [x a y b z]; the filter kept a (1) and b (3).
	positions := map[string]filteredPositions{"Rules": {kept: []int{1, 3}, originalLen: 5}}
	ops := []jsonpatch.JsonPatchOperation{
		{Operation: "remove", Path: "/Rules/0"},       // a, real 1; b moves to 2
		{Operation: "replace", Path: "/Rules/0/Port"}, // b, real 2
		{Operation: "add", Path: "/Rules/1"},          // after b: real end 4
		{Operation: "add", Path: "/Rules/0"},          // before b: real 2
		{Operation: "replace", Path: "/Rules/1/Port"}, // b again, now real 3
		{Operation: "replace", Path: "/Other/0"},      // another field is untouched
	}
	out, err := readdressFilteredEntitySetOps(ops, positions)
	require.NoError(t, err)
	var paths []string
	for _, op := range out {
		paths = append(paths, op.Path)
	}
	assert.Equal(t, []string{"/Rules/1", "/Rules/2/Port", "/Rules/4", "/Rules/2", "/Rules/3/Port", "/Other/0"}, paths)
}

// Randomised: for any live entity set and declaration, the patch applied to
// the real prior changes exactly the declared members, keeps every other
// member and its position, and adds missing ones.
func TestProviderDefaultEntitySet_RandomPatchesKeepMembersApart(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keys := []string{"a", "b", "c", "d", "e"}
		var priorRules, declaredRules []any
		for _, k := range keys {
			if rapid.Bool().Draw(t, "prior-"+k) {
				priorRules = append(priorRules, map[string]any{"Id": k, "Port": rapid.SampledFrom([]string{"1", "2"}).Draw(t, "prior-port-"+k)})
			}
		}
		perm := rapid.Permutation(keys).Draw(t, "declared-order")
		for _, k := range perm {
			if rapid.Bool().Draw(t, "declared-"+k) {
				declaredRules = append(declaredRules, map[string]any{"Id": k, "Port": rapid.SampledFrom([]string{"1", "2", "3"}).Draw(t, "declared-port-"+k)})
			}
		}
		if len(declaredRules) == 0 {
			return
		}
		prior, _ := json.Marshal(map[string]any{"Name": "n", "Rules": orEmptyList(priorRules)})
		declared, _ := json.Marshal(map[string]any{"Name": "n", "Rules": declaredRules})
		mode := rapid.SampledFrom([]pkgmodel.FormaApplyMode{pkgmodel.FormaApplyModePatch, pkgmodel.FormaApplyModeReconcile}).Draw(t, "mode")
		patchDoc, _, _, err := GeneratePatch(prior, declared, prior, declared, resolver.NewResolvableProperties(), providerDefaultRulesSchema(), nil, mode)
		if err != nil {
			t.Fatalf("GeneratePatch: %v", err)
		}
		var doc any
		_ = json.Unmarshal(prior, &doc)
		applied, err := ApplyJSONPatch(doc, patchDoc)
		if err != nil {
			t.Fatalf("the patch does not apply to the real prior: %v\nprior %s\ndeclared %s\npatch %s", err, prior, declared, patchDoc)
		}
		got := map[string]string{}
		var order []string
		for _, r := range applied.(map[string]any)["Rules"].([]any) {
			m := r.(map[string]any)
			got[m["Id"].(string)] = m["Port"].(string)
			order = append(order, m["Id"].(string))
		}
		fail := func(msg string) {
			t.Fatalf("%s\nmode %s\nprior %s\ndeclared %s\npatch %s\nresult %v", msg, mode, prior, declared, patchDoc, applied)
		}
		declaredKeys := map[string]bool{}
		for _, r := range declaredRules {
			m := r.(map[string]any)
			declaredKeys[m["Id"].(string)] = true
			if got[m["Id"].(string)] != m["Port"] {
				fail(fmt.Sprintf("declared member %s not at its declared value", m["Id"]))
			}
		}
		for _, r := range priorRules {
			m := r.(map[string]any)
			if !declaredKeys[m["Id"].(string)] && got[m["Id"].(string)] != m["Port"] {
				fail(fmt.Sprintf("undeclared provider-default member %s changed or lost", m["Id"]))
			}
		}
		if len(order) != len(got) {
			fail("a member is duplicated")
		}
	})
}

func orEmptyList(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}
