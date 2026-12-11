// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package patch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/metastructure/resolver"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// A patch overwrites an ordered (Array) list with the declared list, at any
// depth, and an empty declared list clears it.
func TestGeneratePatch_PatchOverwritesOrderedListsWhole(t *testing.T) {
	schema := pkgmodel.Schema{
		Identifier: "Name",
		Fields:     []string{"Name", "Steps", "Config", "Config.Items"},
		Hints: map[string]pkgmodel.FieldHint{
			"Steps":        {UpdateMethod: pkgmodel.FieldUpdateMethodArray},
			"Config.Items": {UpdateMethod: pkgmodel.FieldUpdateMethodArray},
		},
	}
	cases := []struct{ name, prior, declared, want string }{
		{"top-level replaced", `{"Name":"n","Steps":["a","b","c"]}`, `{"Name":"n","Steps":["c"]}`,
			`[{"op":"replace","path":"/Steps","value":["c"]}]`},
		{"top-level cleared", `{"Name":"n","Steps":["a","b"]}`, `{"Name":"n","Steps":[]}`,
			`[{"op":"replace","path":"/Steps","value":[]}]`},
		{"nested replaced", `{"Name":"n","Config":{"Items":["a","b"]}}`, `{"Name":"n","Config":{"Items":["b","a"]}}`,
			`[{"op":"replace","path":"/Config/Items","value":["b","a"]}]`},
		{"nested cleared", `{"Name":"n","Config":{"Items":["a","b"]}}`, `{"Name":"n","Config":{"Items":[]}}`,
			`[{"op":"replace","path":"/Config/Items","value":[]}]`},
		{"undeclared kept", `{"Name":"n","Steps":["a"],"Config":{"Items":["a"]}}`, `{"Name":"n"}`, `[]`},
		{"unchanged is no change", `{"Name":"n","Steps":["a","b"]}`, `{"Name":"n","Steps":["a","b"]}`, `[]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			patchDoc, _, _, err := GeneratePatch([]byte(c.prior), []byte(c.declared), []byte(c.prior), []byte(c.declared),
				resolver.NewResolvableProperties(), schema, nil, pkgmodel.FormaApplyModePatch)
			require.NoError(t, err)
			got := string(patchDoc)
			if got == "" || got == "null" {
				got = "[]"
			}
			assert.JSONEq(t, c.want, got)
		})
	}
}
