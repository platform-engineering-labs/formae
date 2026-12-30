// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package resource_update

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/metastructure/patch"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// The pre-update Read may return keyed members in another order without
// counting as a change. A patch-mode update then re-derives its patch, so the
// list positions in PatchDocument, and in the DesiredProperties built from it,
// address the member the declaration names.
func TestReDerivePatchAfterRead_ReorderedKeyedMembers(t *testing.T) {
	schema := pkgmodel.Schema{
		Identifier: "Name",
		Fields:     []string{"Name", "Members"},
		Hints: map[string]pkgmodel.FieldHint{
			"Members": {UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet, IndexField: "Key"},
		},
	}
	planned := json.RawMessage(`{"Name":"r","Members":[{"Key":"k1","Value":"v1"},{"Key":"k2","Value":"v2"}]}`)
	read := json.RawMessage(`{"Name":"r","Members":[{"Key":"k2","Value":"v2"},{"Key":"k1","Value":"v1"}]}`)
	declared := json.RawMessage(`{"Name":"r","Members":[{"Key":"k2","Value":"v2-new"}]}`)

	newData := func(mode pkgmodel.FormaApplyMode) ResourceUpdateData {
		ru := &ResourceUpdate{
			Operation:    OperationUpdate,
			PriorState:   pkgmodel.Resource{Label: "r", Type: "Test::Config::Entry", Schema: schema, Properties: read},
			DesiredState: pkgmodel.Resource{Label: "r", Type: "Test::Config::Entry", Schema: schema, Properties: declared},
		}
		// The patch planned against the stored order: k2 is at position 1.
		ru.DesiredState.PatchDocument = json.RawMessage(`[{"op":"replace","path":"/Members/1/Value","value":"v2-new"}]`)
		return ResourceUpdateData{resourceUpdate: ru, applyMode: mode, priorBeforeRead: planned}
	}

	data := newData(pkgmodel.FormaApplyModePatch)
	require.NoError(t, data.reDerivePatchAfterRead())
	assert.JSONEq(t, `[{"op":"replace","path":"/Members/0/Value","value":"v2-new"}]`, string(data.resourceUpdate.DesiredState.PatchDocument))

	desired, err := patch.PatchModeDesiredForWrite(declared, read, data.resourceUpdate.DesiredState.PatchDocument, schema)
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"r","Members":[{"Key":"k2","Value":"v2-new"},{"Key":"k1","Value":"v1"}]}`, string(desired))

	unchanged := newData(pkgmodel.FormaApplyModePatch)
	unchanged.priorBeforeRead = read
	require.NoError(t, unchanged.reDerivePatchAfterRead())
	assert.Contains(t, string(unchanged.resourceUpdate.DesiredState.PatchDocument), "/Members/1/", "an unchanged prior keeps the planned patch")
}

// An empty planned patch is never re-derived: it addresses no list position,
// and re-deriving could turn a metadata-only update into a write.
func TestReDerivePatchAfterRead_EmptyPatchStaysEmpty(t *testing.T) {
	schema := pkgmodel.Schema{
		Identifier: "Name",
		Fields:     []string{"Name", "Token", "Members"},
		Hints: map[string]pkgmodel.FieldHint{
			"Members": {UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet, IndexField: "Key"},
			"Token":   {RequiredOnUpdate: true},
		},
	}
	planned := json.RawMessage(`{"Name":"r","Token":"t1","Members":[{"Key":"k1","Value":"v1"},{"Key":"k2","Value":"v2"}]}`)
	read := json.RawMessage(`{"Name":"r","Token":"t1","Members":[{"Key":"k2","Value":"v2"},{"Key":"k1","Value":"v1"}]}`)
	ru := &ResourceUpdate{
		Operation:    OperationUpdate,
		PriorState:   pkgmodel.Resource{Label: "r", Type: "Test::Config::Entry", Schema: schema, Properties: read},
		DesiredState: pkgmodel.Resource{Label: "r2", Type: "Test::Config::Entry", Schema: schema, Properties: planned, PatchDocument: json.RawMessage(`[]`)},
	}
	data := ResourceUpdateData{resourceUpdate: ru, applyMode: pkgmodel.FormaApplyModePatch, priorBeforeRead: planned}
	require.NoError(t, data.reDerivePatchAfterRead())
	assert.Equal(t, "[]", string(ru.DesiredState.PatchDocument))
}
