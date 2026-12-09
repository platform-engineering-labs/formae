// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package dstest

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// RunStoreResourceSchemaRetention pins which schema a stored resource row
// keeps. The last known state is evaluated with the plugin schema of the write
// that stored it: a store that changes nothing writes
// nothing, so the row keeps its schema; a store that rewrites the row in place
// (read-only properties changed) records the incoming schema; a store that
// changes a property records it on the new version while older versions keep
// theirs.
func RunStoreResourceSchemaRetention(t *testing.T, newDS func(t *testing.T) TestDatastore) {
	v1 := pkgmodel.Schema{Identifier: "name", Fields: []string{"name", "mode"}}
	v2 := pkgmodel.Schema{Identifier: "name", Fields: []string{"name", "mode", "extra"}}

	setup := func(t *testing.T) (TestDatastore, *pkgmodel.Resource) {
		td := newDS(t)
		_, err := td.CreateTarget(&pkgmodel.Target{Label: "t1", Namespace: "default", Config: json.RawMessage(`{}`)})
		require.NoError(t, err)
		r := &pkgmodel.Resource{
			NativeID: "n1", Stack: "s1", Type: "type-1", Label: "l1", Target: "t1", Managed: true,
			Properties: json.RawMessage(`{"name":"l1","mode":"a"}`),
			Schema:     v1,
		}
		_, err = td.StoreResource(r, "cmd-1")
		require.NoError(t, err)
		return td, r
	}
	latest := func(t *testing.T, td TestDatastore) (*pkgmodel.Resource, int) {
		all, err := td.LoadAllResourceVersions()
		require.NoError(t, err)
		var last *pkgmodel.Resource
		n := 0
		for _, v := range all {
			if v.Resource != nil && v.Resource.Label == "l1" {
				n++
				last = v.Resource
			}
		}
		require.NotNil(t, last)
		return last, n
	}
	loadCurrent := func(t *testing.T, td TestDatastore) *pkgmodel.Resource {
		byStack, err := td.LoadAllResourcesByStack()
		require.NoError(t, err)
		for _, r := range byStack["s1"] {
			if r.Label == "l1" {
				return r
			}
		}
		t.Fatal("resource not found")
		return nil
	}

	t.Run("StoreResourceSchemaRetention/schema-only change keeps the stored schema", func(t *testing.T) {
		td, r := setup(t)
		defer td.CleanUpFn() //nolint:errcheck
		r2 := *r
		r2.Schema = v2
		_, err := td.StoreResource(&r2, "cmd-2")
		require.NoError(t, err)
		_, n := latest(t, td)
		assert.Equal(t, 1, n, "no new version")
		assert.Equal(t, v1.Fields, loadCurrent(t, td).Schema.Fields, "the row keeps the schema it was written with")
	})

	t.Run("StoreResourceSchemaRetention/read-only change rewrites in place with the incoming schema", func(t *testing.T) {
		td, r := setup(t)
		defer td.CleanUpFn() //nolint:errcheck
		r2 := *r
		r2.Schema = v2
		r2.ReadOnlyProperties = json.RawMessage(`{"Arn":"arn:1"}`)
		_, err := td.StoreResource(&r2, "cmd-2")
		require.NoError(t, err)
		_, n := latest(t, td)
		assert.Equal(t, 1, n, "a read-only change does not add a version")
		assert.Equal(t, v2.Fields, loadCurrent(t, td).Schema.Fields, "the rewritten row records the incoming schema")
	})

	t.Run("StoreResourceSchemaRetention/property change adds a version, the old version keeps its schema", func(t *testing.T) {
		td, r := setup(t)
		defer td.CleanUpFn() //nolint:errcheck
		r2 := *r
		r2.Schema = v2
		r2.Properties = json.RawMessage(`{"name":"l1","mode":"b"}`)
		_, err := td.StoreResource(&r2, "cmd-2")
		require.NoError(t, err)
		all, err := td.LoadAllResourceVersions()
		require.NoError(t, err)
		byMode := map[string][]string{}
		n := 0
		for _, v := range all {
			if v.Resource != nil && v.Resource.Label == "l1" {
				n++
				var p struct {
					Mode string `json:"mode"`
				}
				require.NoError(t, json.Unmarshal(v.Resource.Properties, &p))
				byMode[p.Mode] = v.Resource.Schema.Fields
			}
		}
		require.Equal(t, 2, n, "a property change adds exactly one version")
		require.Len(t, byMode, 2, "one version per property state")
		assert.Equal(t, v1.Fields, byMode["a"], "the earlier version keeps its schema")
		assert.Equal(t, v2.Fields, byMode["b"], "the new version records the incoming schema")
		assert.Equal(t, v2.Fields, loadCurrent(t, td).Schema.Fields, "the current row is the new version")
	})
}
