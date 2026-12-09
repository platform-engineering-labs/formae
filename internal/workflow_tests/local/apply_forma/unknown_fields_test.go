// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package workflow_tests_local

// Fields a provider returns that the resource's schema does not know.
//
// Rules under test:
//   - State is what the user can set. Drift is a difference, for the fields the
//     code's package knows, between the code and the cloud: any change to such a
//     field, by anyone (a person, another tool, the cloud), including new keys in
//     a free-form value and other writers' entries in a list the code owns. Drift
//     rejects a soft reconcile.
//   - A field the schema does not know is never state, never compared and never
//     extracted.
//   - A top-level field the schema does not know (a new cloud field, or
//     technical content such as an ARN or a status) is ignored entirely: no
//     drift, no version, no rejection of any kind, and no mode writes or unsets
//     it. The agent may keep it with the read-only properties (references to it
//     resolve); it is never stored as state. There is no schema hint for
//     outputs: what the user can reach through a reference is declared by the
//     package's resolvables, everything else nobody cares about.
//   - An unknown field nested inside a field the user sets (a typed object, a
//     list element, an atomic object) is a schema change, not drift: a soft
//     reconcile is rejected with a distinct error; a patch ignores it and
//     leaves it. It is never stored.
//   - A hard reconcile is a bulldozer: what is in the code wins. Every state
//     field the code does not have is unset, known or unknown inside a known
//     field, whatever the cloud then does. Top-level unknown fields are left.
//   - A plugin upgrade that makes a field known: an absent or null value is
//     nothing; a value is a version. While the code's package does not know the
//     field it is not drift: a soft reconcile is rejected with its own error
//     (the package cannot express the field; upgrade the package, then absorb).
//   - A forma declaring a field the agent's plugin does not know is rejected
//     with a proper error.
//
// The simulated cloud keeps one document per resource, applies formae's patch
// documents to it the way a JSON-patch provider does, and can add, change or
// drop fields out of band. Plugin upgrades are simulated by switching the
// schema the test plugin serves (fakeaws.SetEvolvingSchemaVersion).

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"

	"github.com/platform-engineering-labs/formae/internal/metastructure/config"
	"github.com/platform-engineering-labs/formae/internal/testplugin/fakeaws"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// --- A/B: unknown fields appearing, changing, disappearing during sync ------

func TestUnknownFields_Sync(t *testing.T) {
	cases := []struct {
		name     string
		atCreate func(string) string // provider-added fields at create (nil = none)
		change   func(c *evoCloud)   // out-of-band change before the sync
		present  bool                // the cloud returns a nested unknown field after the change
		values   []string            // nested unknown values that must never be stored
		top      []string            // top-level unknown values that must never be stored as state
		known    bool                // control case: the change is to a known field
	}{
		// Top-level unknown fields are ignored: no rejection, nothing to unset.
		{name: "A1 top-level unknown appears", change: func(c *evoCloud) { c.set("NewTop", "unk-1") },
			top: []string{"unk-1"}},
		{name: "A1 top-level unknown changes", atCreate: withSet("NewTop", "unk-1"), change: func(c *evoCloud) { c.set("NewTop", "unk-2") },
			top: []string{"unk-1", "unk-2"}},
		{name: "A1 top-level unknown disappears", atCreate: withSet("NewTop", "unk-1"), change: func(c *evoCloud) { c.del("NewTop") },
			top: []string{"unk-1"}},
		{name: "A2 top-level unknown object appears", change: func(c *evoCloud) { c.set("NewObj", map[string]any{"a": "unk-1"}) },
			top: []string{"unk-1"}},
		{name: "A3 nested unknown in typed object appears", change: func(c *evoCloud) { c.set("Config.NewNested", "unk-1") },
			present: true, values: []string{"unk-1"}},
		{name: "A3 nested unknown in typed object changes", atCreate: withSet("Config.NewNested", "unk-1"), change: func(c *evoCloud) { c.set("Config.NewNested", "unk-2") },
			present: true, values: []string{"unk-1", "unk-2"}},
		{name: "A3 nested unknown in typed object disappears", atCreate: withSet("Config.NewNested", "unk-1"), change: func(c *evoCloud) { c.del("Config.NewNested") },
			values: []string{"unk-1"}},
		{name: "A3 nested unknown object in typed object appears", change: func(c *evoCloud) { c.set("Config.NewObj", map[string]any{"a": "unk-1"}) },
			present: true, values: []string{"unk-1"}},
		{name: "A4 nested unknown in set-list element appears", change: func(c *evoCloud) { c.set("Rules.0.NewNested", "unk-1") },
			present: true, values: []string{"unk-1"}},
		{name: "A4 nested unknown in array-list element appears", change: func(c *evoCloud) { c.set("Steps.0.NewNested", "unk-1") },
			present: true, values: []string{"unk-1"}},
		{name: "A4 nested unknown in keyed-list element appears", change: func(c *evoCloud) { c.set("Members.0.NewNested", "unk-1") },
			present: true, values: []string{"unk-1"}},
		{name: "A4 nested unknown in atomic object appears", change: func(c *evoCloud) { c.set("Spec.NewNested", "unk-1") },
			present: true, values: []string{"unk-1"}},
		// null counts as absent; an empty object is a value.
		{name: "A9 nested unknown appears with null value", change: func(c *evoCloud) { c.set("Config.NewNested", nil) }},
		{name: "A9 top-level unknown appears with null value", change: func(c *evoCloud) { c.set("NewTop", nil) }},
		{name: "A9 nested unknown appears with empty object", change: func(c *evoCloud) { c.set("Config.NewObj", map[string]any{}) },
			present: true},
		{name: "A9 nested unknown goes from value to null", atCreate: withSet("Config.NewNested", "unk-1"),
			change: func(c *evoCloud) { c.set("Config.NewNested", nil) }, values: []string{"unk-1"}},
		{name: "B7 nested and top-level unknown appear together", change: func(c *evoCloud) {
			c.set("Config.NewNested", "unk-1")
			c.set("NewTop", "unk-2")
		}, present: true, values: []string{"unk-1"}, top: []string{"unk-2"}},
		// Controls: changes to known fields, including inside free-form values.
		{name: "control known top-level field changes", change: func(c *evoCloud) { c.set("Mode", "z") }, known: true},
		{name: "control known nested field changes", change: func(c *evoCloud) { c.set("Config.Mode", "z") }, known: true},
		{name: "control known field set to null by the cloud", change: func(c *evoCloud) { c.set("Mode", nil) }, known: true},
		// A new key in a free-form value the code owns is drift: who wrote it does
		// not matter.
		{name: "control free-form map gains a key", change: func(c *evoCloud) { c.set("Tags.team", "x") }, known: true},
		{name: "control free-form document gains a key", change: func(c *evoCloud) { c.set("Policy.Effect", "x") }, known: true},
		{name: "control known and nested unknown change together: drift wins", change: func(c *evoCloud) {
			c.set("Config.NewNested", "unk-1")
			c.set("Config.Mode", "z")
		}, known: true, values: []string{"unk-1"}},
	}
	for _, tc := range cases {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnv(t, tc.atCreate)
			e.sync() // baseline sync after create
			v := e.versions()
			tc.change(e.cloud)
			e.sync()
			if tc.known {
				e.assertStateChange(v)
			} else {
				e.assertNoStateChange(v, tc.present)
			}
			e.assertNotStored(tc.values...)
			e.assertNotState(tc.top...)
		})
	}
}

// B4: an unknown field flapping between present and absent over many syncs.
func TestUnknownFields_Flapping(t *testing.T) {
	runEvo(t, "B4 nested unknown flaps", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		for i := 0; i < 3; i++ {
			e.cloud.set("Config.NewNested", "unk-1")
			e.sync()
			e.assertNoStateChange(v, true)
			e.cloud.del("Config.NewNested")
			e.sync()
		}
		e.assertNoStateChange(v, false)
		e.assertNotStored("unk-1")
	})
}

// --- D/F: unknown fields during formae's own update, per apply mode ---------

func TestUnknownFields_Update(t *testing.T) {
	changedMode := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
	changedConfig := strings.Replace(evoDeclared, `"Config":{"Mode":"m","Size":1}`, `"Config":{"Mode":"n","Size":1}`, 1)
	changedSpec := strings.Replace(evoDeclared, `"Spec":{"A":"x"}`, `"Spec":{"A":"y"}`, 1)
	changedRules := strings.Replace(evoDeclared, `"Action":"allow"`, `"Action":"deny"`, 1)

	// D4: a top-level unknown field moved in the cloud after the last sync and
	// before formae's update. It is ignored: every mode goes through and none
	// writes or unsets it.
	for _, m := range []struct {
		name  string
		mode  pkgmodel.FormaApplyMode
		force bool
	}{
		{"soft reconcile", pkgmodel.FormaApplyModeReconcile, false},
		{"hard reconcile", pkgmodel.FormaApplyModeReconcile, true},
		{"patch", pkgmodel.FormaApplyModePatch, false},
	} {
		runEvo(t, "D4 "+m.name+" with a top-level unknown that moved goes through and leaves it", func(t *testing.T) {
			e := newEvoEnv(t, withSet("NewTop", "unk-1"))
			e.sync()
			e.cloud.set("NewTop", "unk-2")
			err, ok := e.applyMode(changedMode, fakeaws.EvolvingSchemaV1, m.mode, m.force)
			require.NoError(t, err)
			assert.True(t, ok, "a top-level unknown field never rejects anything")
			assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"), "the declared change must reach the cloud")
			assert.Equal(t, "unk-2", gjsonGet(e.cloud.get(), "NewTop"), "no mode touches a top-level unknown field")
			e.assertNotState("unk-1", "unk-2")
		})
	}

	// D4: an unknown field nested in a known field moved in the cloud after the
	// last sync and before formae's update. Soft: rejected as a schema change at
	// submit. Hard and patch: the update goes through; the read right before the
	// update must not reject for an unknown field.
	for _, tc := range []struct {
		name, path string
	}{
		{"nested", "Config.NewNested"},
	} {
		runEvo(t, "D4 soft reconcile with a recorded "+tc.name+" unknown is rejected as a schema change", func(t *testing.T) {
			e := newEvoEnv(t, withSet(tc.path, "unk-1"))
			e.sync()
			e.cloud.set(tc.path, "unk-2")
			err, _ := e.apply(changedMode, fakeaws.EvolvingSchemaV1, false)
			assert.Equal(t, schemaRejected, classify(t, err))
			assert.Equal(t, "a", gjsonGet(e.cloud.get(), "Mode"), "a rejected reconcile writes nothing")
		})
		runEvo(t, "D4 hard reconcile with a "+tc.name+" unknown that moved goes through", func(t *testing.T) {
			e := newEvoEnv(t, withSet(tc.path, "unk-1"))
			e.sync()
			e.cloud.set(tc.path, "unk-2")
			err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true)
			require.NoError(t, err)
			assert.True(t, ok, "the update must not be rejected because an unknown field moved")
			assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"), "the declared change must reach the cloud")
			assert.Nil(t, gjsonGet(e.cloud.get(), tc.path), "a hard reconcile unsets what the code does not have")
			soft, changes := e.simulate(changedMode, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, accepted, soft, "the write result replaced the record: no sync needed")
			assert.False(t, changes)
		})
		runEvo(t, "D4 patch with a "+tc.name+" unknown that moved goes through", func(t *testing.T) {
			e := newEvoEnv(t, withSet(tc.path, "unk-1"))
			e.sync()
			e.cloud.set(tc.path, "unk-2")
			err, ok := e.applyMode(changedMode, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
			require.NoError(t, err)
			assert.True(t, ok, "the patch must not be rejected because an unknown field moved")
			assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
			assert.Equal(t, "unk-2", gjsonGet(e.cloud.get(), tc.path), "a patch leaves unknown fields alone")
		})
	}

	// D5/D6: an unknown field appears, or a technical top-level field (an ARN)
	// changes, after submit and right before formae's read before the update.
	// Nothing was recorded at submit, so every mode is admitted, and that read
	// must not reject. Top-level unknown fields are left by every mode.
	modes := []struct {
		name  string
		mode  pkgmodel.FormaApplyMode
		force bool
	}{
		{"soft reconcile", pkgmodel.FormaApplyModeReconcile, false},
		{"hard reconcile", pkgmodel.FormaApplyModeReconcile, true},
		{"patch", pkgmodel.FormaApplyModePatch, false},
	}
	for _, m := range modes {
		for _, tc := range []struct {
			name     string
			atCreate func(string) string
			change   func(string) string
		}{
			{"D5 nested unknown appears right before the read before the update", nil, withSet("Config.NewNested", "unk-1")},
			{"D5 top-level unknown appears right before the read before the update", nil, withSet("NewTop", "unk-1")},
			{"D6 top-level technical field changes right before the read before the update", withSet("Arn", "arn:1"),
				withSet("Arn", "arn:2")},
		} {
			output := strings.HasPrefix(tc.name, "D6")
			top := strings.Contains(tc.name, "top-level unknown")
			path := "Config.NewNested"
			if top {
				path = "NewTop"
			}
			runEvo(t, tc.name+" ("+m.name+")", func(t *testing.T) {
				e := newEvoEnv(t, tc.atCreate)
				e.sync()
				e.cloud.armRead(tc.change)
				err, ok := e.applyMode(changedMode, fakeaws.EvolvingSchemaV1, m.mode, m.force)
				require.NoError(t, err)
				e.requireReadFired()
				assert.True(t, ok, "the read before the update must not reject")
				assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"), "the declared change must reach the cloud")
				if output {
					assert.Equal(t, "arn:2", gjsonGet(e.cloud.get(), "Arn"), "a technical field is never written")
					return
				}
				if top {
					e.assertNotState("unk-1")
					assert.Equal(t, "unk-1", gjsonGet(e.cloud.get(), path), "no mode touches a top-level unknown field")
					e.declared = changedMode
					soft, _ := e.simulate(changedMode, fakeaws.EvolvingSchemaV1)
					assert.Equal(t, accepted, soft, "a top-level unknown field never rejects a soft reconcile")
					return
				}
				e.assertNotStored("unk-1")
				if m.force {
					assert.Nil(t, gjsonGet(e.cloud.get(), path), "a hard reconcile unsets what the code does not have")
					return
				}
				assert.Equal(t, "unk-1", gjsonGet(e.cloud.get(), path), "soft reconcile and patch leave unknown fields")
				e.declared = changedMode
				e.assertSchemaChange([]string{path}, nil) // the read before the update replaced the record
			})
		}
	}

	// D7: a known field changes between submit and the read before the update.
	// Soft reconcile stops. Hard reconcile bulldozes it. Patch does not care: it
	// writes only its own values and leaves the rest.
	for _, m := range modes {
		runEvo(t, "D7 known field changes right before the read before the update ("+m.name+")", func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			e.cloud.armRead(withSet("Config.Mode", "z"))
			err, ok := e.applyMode(changedMode, fakeaws.EvolvingSchemaV1, m.mode, m.force)
			if m.mode == pkgmodel.FormaApplyModePatch {
				require.NoError(t, err)
				e.requireReadFired()
				assert.True(t, ok, "a patch does not care about changes to fields it does not write")
				assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
				assert.Equal(t, "z", gjsonGet(e.cloud.get(), "Config.Mode"), "a patch leaves what it was not told to change")
				return
			}
			if m.force {
				require.NoError(t, err)
				e.requireReadFired()
				assert.True(t, ok, "a hard reconcile bulldozes")
				assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
				assert.Equal(t, "m", gjsonGet(e.cloud.get(), "Config.Mode"), "the concurrent change is bulldozed too")
				e.declared = changedMode
				e.sync()
				assert.Equal(t, 0, e.driftCount())
			} else {
				e.requireReadFired()
				assert.True(t, err != nil || !ok, "a concurrent known change stops the update")
				assert.Equal(t, "a", gjsonGet(e.cloud.get(), "Mode"))
			}
		})
	}

	// D9: soft reconcile replaces a whole value (atomic, keyed-list element,
	// ordered-list element) while an unknown field appeared inside it right
	// before the read before the update. Soft reconcile does not undo outside
	// changes: the unknown content is carried and the next soft reconcile is
	// rejected for it.
	for _, tc := range []struct {
		name, unknown, declared, path, want string
	}{
		{"atomic object", "Spec.NewNested", changedSpec, "Spec.A", "y"},
		{"keyed-list element", "Members.0.NewNested", strings.Replace(evoDeclared, `"Value":"v1"`, `"Value":"v2"`, 1), "Members.0.Value", "v2"},
		{"ordered-list element", "Steps.0.NewNested", strings.Replace(evoDeclared, `"Name":"s1"`, `"Name":"s2"`, 1), "Steps.0.Name", "s2"},
	} {
		runEvo(t, "D9 soft reconcile of a changed "+tc.name+" keeps an unknown that appeared inside it", func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			e.cloud.armRead(withSet(tc.unknown, "keep"))
			err, ok := e.apply(tc.declared, fakeaws.EvolvingSchemaV1, false)
			require.NoError(t, err)
			e.requireReadFired()
			require.True(t, ok)
			assert.Equal(t, tc.want, gjsonGet(e.cloud.get(), tc.path), "the declared change is written")
			assert.Equal(t, "keep", gjsonGet(e.cloud.get(), tc.unknown), "soft reconcile does not undo an outside change")
			e.declared = tc.declared
			want := tc.unknown // atomic object: the full path
			if strings.HasPrefix(tc.unknown, "Members") || strings.HasPrefix(tc.unknown, "Steps") {
				want = strings.SplitN(tc.unknown, ".", 2)[0] // list-element paths: representation pending
			}
			e.assertSchemaChange([]string{want, "NewNested"}, nil)
		})
	}

	runEvo(t, "D7 another writer makes the same change the code makes, right before the read before the update (soft reconcile)", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.armRead(withSet("Mode", "b"))
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, false)
		require.NoError(t, err)
		e.requireReadFired()
		assert.True(t, ok, "the cloud now equals the code: nothing is undone, the reconcile goes on")
		assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
	})

	runEvo(t, "D11 soft reconcile omits a container while an unknown appears inside it right before the read", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.armRead(withSet("Config.NewNested", "unk-1"))
		without, err := sjson.Delete(evoDeclared, "Config")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, false)
		require.NoError(t, err)
		e.requireReadFired()
		require.True(t, ok)
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Mode"), "the code dropped Config: its state is unset")
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Size"))
		assert.Equal(t, "unk-1", gjsonGet(e.cloud.get(), "Config.NewNested"), "the outside unknown stays")
		e.declared = without
		v := e.versions()
		e.sync()
		assert.Equal(t, v, e.versions(), "Config holding only an unknown is absent as state")
		assert.Equal(t, 0, e.driftCount())
		e.assertSchemaChange([]string{"Config.NewNested"}, nil)
	})

	runEvo(t, "D12 soft reconcile deletes a list element in which an unknown appeared right before the read", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.armRead(withSet("Members.0.NewNested", "keep"))
		without := strings.Replace(evoDeclared, `"Members":[{"Key":"k1","Value":"v1"}]`, `"Members":[]`, 1)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, false)
		e.requireReadFired()
		assert.True(t, err != nil || !ok, "removing the element would undo an outside change: soft reconcile stops")
		assert.Equal(t, "keep", gjsonGet(e.cloud.get(), "Members.0.NewNested"))
		o, _ := e.simulate(without, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, schemaRejected, o, "the stopping read recorded the unknown")
		err, ok = e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, `[]`, gjsonRaw(e.cloud.get(), "Members"), "hard reconcile bulldozes")
	})

	runEvo(t, "C18 provider filled a field at a create while the plugin did not know it; upgraded package omits it", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Extra", "provider-filled"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV6Default)
		e.sync()
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, driftRejected, soft, "not a write result under the Ap of that time: an outside value")
	})

	runEvo(t, "D12 soft reconcile omits a whole typed list whose element got an unknown right before the read", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.armRead(withSet("Members.0.NewNested", "keep"))
		without, err := sjson.Delete(evoDeclared, "Members")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, false)
		e.requireReadFired()
		assert.True(t, err != nil || !ok, "unlike an object container (D11), removing the list removes its elements: stop")
		assert.Equal(t, "keep", gjsonGet(e.cloud.get(), "Members.0.NewNested"))
		o, _ := e.simulate(without, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, schemaRejected, o, "the stopping read recorded the unknown")
	})

	for _, tc := range []struct {
		name, unknownAt, declared string
		stops                     bool
	}{
		{"the removed position holds the unknown: stop", "Steps.1.NewNested", `[{"Name":"s1"}]`, true},
		{"the kept position holds the unknown: carried, goes on", "Steps.0.NewNested", `[{"Name":"s2"}]`, false},
	} {
		runEvo(t, "D12 soft reconcile shrinks an ordered list: "+tc.name, func(t *testing.T) {
			two := declaredWithRaw("Steps", `[{"Name":"s1"},{"Name":"s2"}]`)
			e := newEvoEnvWith(t, evoOpts{declared: two})
			e.sync()
			e.cloud.armRead(withSet(tc.unknownAt, "keep"))
			err, ok := e.apply(declaredWithRaw("Steps", tc.declared), fakeaws.EvolvingSchemaV1, false)
			e.requireReadFired()
			if tc.stops {
				assert.True(t, err != nil || !ok)
				assert.Equal(t, "keep", gjsonGet(e.cloud.get(), tc.unknownAt))
				o, _ := e.simulate(declaredWithRaw("Steps", tc.declared), fakeaws.EvolvingSchemaV1)
				assert.Equal(t, schemaRejected, o, "the stopping read recorded the unknown")
				return
			}
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, "s2", gjsonGet(e.cloud.get(), "Steps.0.Name"))
			assert.Equal(t, "keep", gjsonGet(e.cloud.get(), "Steps.0.NewNested"), "position 0 is replaced with carry")
			assert.Nil(t, gjsonGet(e.cloud.get(), "Steps.1"))
		})
	}

	runEvo(t, "D7 after the patch the concurrent change is still drift", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.armRead(withSet("Config.Mode", "z"))
		err, ok := e.applyMode(changedMode, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		e.requireReadFired()
		require.True(t, ok)
		require.Equal(t, "z", gjsonGet(e.cloud.get(), "Config.Mode"), "the concurrent change landed during the patch")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the patch did not write Config.Mode, so it did not absorb it")
	})

	// F1: a patch changes only what it is told; unknown fields next to or
	// inside the changed value stay as they are.
	for _, tc := range []struct {
		name     string
		unknown  string
		declared string
	}{
		{"F1 patch of a typed object leaves its unknown sub-field", "Config.NewNested", changedConfig},
		{"F1 patch of a top-level field leaves a top-level unknown", "NewTop", changedMode},
		// A set has no identity: patch adds the changed element next to the
		// old one (today's behaviour); the old one keeps its unknown sub-field.
		{"F1 patch of a set-list element leaves its unknown sub-field", "Rules.0.NewNested", changedRules},
		{"F1 patch of an atomic object leaves its unknown sub-field", "Spec.NewNested", changedSpec},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnv(t, withSet(tc.unknown, "keep-me"))
			e.sync()
			err, ok := e.applyMode(tc.declared, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
			require.NoError(t, err)
			require.True(t, ok, "the patch must succeed")
			require.NotEmpty(t, e.cloud.updateRequests(), "an update must reach the plugin")
			assert.Equal(t, "keep-me", gjsonGet(e.cloud.get(), tc.unknown),
				"a patch must not remove or reset a field it does not know")
			switch {
			case strings.HasPrefix(tc.unknown, "Rules"):
				assert.Equal(t, "allow", gjsonGet(e.cloud.get(), "Rules.0.Action"), "the old member stays")
				assert.Contains(t, e.cloud.get(), `"Action":"deny"`, "the changed member is added")
				e.sync()
				assert.Equal(t, 0, e.driftCount(), "both members are formae's writes: no outside change")
			case strings.HasPrefix(tc.unknown, "Spec"):
				assert.Equal(t, "y", gjsonGet(e.cloud.get(), "Spec.A"))
			case strings.HasPrefix(tc.unknown, "Config"):
				assert.Equal(t, "n", gjsonGet(e.cloud.get(), "Config.Mode"))
			default:
				assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
			}
		})
	}

	// F1 hard: a top-level unknown field appeared; a hard reconcile of the
	// unchanged forma has nothing to do and leaves it.
	runEvo(t, "F1 hard reconcile with a top-level unknown that appeared leaves it", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("NewTop", "unk-1")
		e.sync()
		hard, changes := e.check(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		assert.Equal(t, accepted, hard)
		assert.False(t, changes, "a top-level unknown field is nothing to unset")
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "unk-1", gjsonGet(e.cloud.get(), "NewTop"), "a hard reconcile leaves a top-level unknown field")
	})

	// F1 hard: unknown fields appeared inside known fields; a hard reconcile of
	// the unchanged forma unsets them and leaves every declared value as declared.
	for _, tc := range []struct {
		name    string
		unknown string
	}{
		{"F1 hard reconcile with a nested unknown that appeared", "Config.NewNested"},
		{"F1 hard reconcile with an unknown in a list element", "Rules.0.NewNested"},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			e.cloud.set(tc.unknown, "unk-1")
			e.sync()
			versions := e.versions()
			err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
			require.NoError(t, err)
			require.True(t, ok)
			assert.NotEmpty(t, e.cloud.updateRequests(), "the unknown field is unset")
			assert.Nil(t, gjsonGet(e.cloud.get(), tc.unknown), "a hard reconcile unsets what the code does not have")
			assert.JSONEq(t, evoDeclared, e.cloud.get(), "the cloud is exactly the code")
			e.sync()
			e.assertNoStateChange(versions, false)
		})
	}

	// H: the user deletes a known field from the code. Any reconcile (soft or
	// hard) unsets it, at any depth: the code version wins. A patch leaves it.
	for _, m := range modes {
		for _, tc := range []struct{ name, path string }{
			{"top-level", "Policy"},
			{"nested", "Config.Size"},
			{"list-element", "Members.0.Value"},
			{"container", "Config"},
			{"free-form map", "Tags"},
		} {
			runEvo(t, "H1 "+m.name+" with an omitted "+tc.name+" field", func(t *testing.T) {
				e := newEvoEnv(t, nil)
				e.sync()
				without, err := sjson.Delete(evoDeclared, tc.path)
				require.NoError(t, err)
				err, ok := e.applyMode(without, fakeaws.EvolvingSchemaV1, m.mode, m.force)
				require.NoError(t, err)
				require.True(t, ok)
				if m.mode == pkgmodel.FormaApplyModePatch {
					assert.JSONEq(t, evoDeclared, e.cloud.get(), "a patch leaves what the code does not specify")
					return
				}
				assert.Nil(t, gjsonGet(e.cloud.get(), tc.path), "the code does not have it, so it is unset")
				assert.JSONEq(t, without, e.cloud.get(), "the cloud is exactly the code")
			})
		}
	}

	// H2: the code omits a provider-filled field and the provider filled it at
	// formae's create. That value is the default, a result of formae's own
	// write: not drift, and no reconcile unsets it again ("back to default").
	runEvo(t, "H2 a default the provider filled at formae's create is left as the default", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{onWrite: withSet("Extra", "provider-filled"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		assert.Equal(t, 0, e.driftCount())
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes, "soft reconcile: already at the default")
		hard, changes := e.check(evoDeclared, fakeaws.EvolvingSchemaV6Default, true)
		assert.Equal(t, accepted, hard)
		assert.False(t, changes, "hard reconcile: already at the default")
	})

	runEvo(t, "H2 a default that shows only on the first read after formae's create", func(t *testing.T) {
		e := startEvoAgent(t, evoOpts{plugin: fakeaws.EvolvingSchemaV6Default})
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Extra": "d"}
		e.cloud.restoreOnRead = true
		e.cloud.mu.Unlock()
		_, err := e.m.ApplyForma(e.forma(evoDeclared, fakeaws.EvolvingSchemaV6Default),
			&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile}, "test-client-id", "", "")
		require.NoError(t, err)
		e.waitIdle("create")
		e.restart()
		e.sync()
		e.sync()
		require.Equal(t, "d", gjsonGet(e.cloud.get(), "Extra"))
		assert.Equal(t, 0, e.driftCount(), "the provider's answer to formae's create is the default")
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes, "not unset again")
	})

	runEvo(t, "D13 soft reconcile with a whole-body plugin keeps an unknown that appeared right before the read", func(t *testing.T) {
		for _, omitConfig := range []bool{false, true} {
			e := newEvoEnv(t, nil)
			e.cloud.mu.Lock()
			e.cloud.fullBodyContract = true
			e.cloud.mu.Unlock()
			e.sync()
			e.cloud.armRead(withSet("Config.NewNested", "unk-1"))
			declared := changedMode
			if omitConfig {
				declared, _ = sjson.Delete(evoDeclared, "Config")
			}
			err, ok := e.apply(declared, fakeaws.EvolvingSchemaV1, false)
			require.NoError(t, err)
			e.requireReadFired()
			require.True(t, ok, "omitConfig=%v", omitConfig)
			assert.Equal(t, "unk-1", gjsonGet(e.cloud.get(), "Config.NewNested"),
				"the prior properties formae hands the plugin hold the fresh unknown (omitConfig=%v)", omitConfig)
			assert.NotEmpty(t, e.cloud.updateRequests(), "an update reached the plugin")
			if omitConfig {
				assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Mode"), "the code dropped Config: its state is unset")
				assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Size"))
			} else {
				assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"), "the declared change is written")
			}
			e.stop()
			e.stop = nil
		}
	})

	runEvo(t, "H2 a default filled at formae's create while the plugin knew the field, old package", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{onWrite: withSet("Extra", "provider-filled"), plugin: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "a write result, not an outside change the package cannot express")
		hard, changes := e.check(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		assert.Equal(t, accepted, hard)
		assert.False(t, changes, "the default from formae's create is not unset")
	})

	runEvo(t, "H1 hard reconcile omits a container whose child the provider refills", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Config.Size": 2} // differs from the declared 1: a refill is visible
		e.cloud.mu.Unlock()
		without, err := sjson.Delete(evoDeclared, "Config")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.NotEmpty(t, e.cloud.updateRequests(), "the omitted container is removed")
		require.Nil(t, gjsonGet(e.cloud.get(), "Config.Mode"), "the omitted container lost its other children")
		require.Equal(t, float64(2), gjsonGet(e.cloud.get(), "Config.Size"), "the provider refilled the default")
		e.declared = without
		e.sync()
		assert.Equal(t, 0, e.driftCount())
		hard, changes := e.check(without, fakeaws.EvolvingSchemaV1, true)
		assert.Equal(t, accepted, hard)
		assert.False(t, changes, "a refilled child keeps the container: no unset/refill loop")
	})

	runEvo(t, "H1 hard reconcile omits a container whose child shows up again on the first read", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Config.Size": 2} // differs from the declared 1: a refill is visible
		e.cloud.restoreOnRead = true
		e.cloud.mu.Unlock()
		without, err := sjson.Delete(evoDeclared, "Config")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.NotEmpty(t, e.cloud.updateRequests(), "the omitted container is removed")
		e.declared = without
		e.restart()
		e.sync()
		require.Nil(t, gjsonGet(e.cloud.get(), "Config.Mode"), "the omitted container lost its other children")
		require.Equal(t, float64(2), gjsonGet(e.cloud.get(), "Config.Size"), "the provider refilled the default")
		assert.Equal(t, 0, e.driftCount(), "a refill below a removed subtree is the provider's answer, not an outside addition")
		soft, changes := e.simulate(without, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
		hard, changes := e.check(without, fakeaws.EvolvingSchemaV1, true)
		assert.Equal(t, accepted, hard)
		assert.False(t, changes)
	})

	runEvo(t, "H1 hard reconcile omits a container holding a recorded unknown", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		without, err := sjson.Delete(evoDeclared, "Config")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config"), "nothing is kept: the container goes")
	})

	runEvo(t, "U5 soft reconcile right after an unset whose default shows on the read before the update", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Extra", "user"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Extra": "d"}
		e.cloud.restoreOnRead = true
		e.cloud.mu.Unlock()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV6Default, true)
		require.NoError(t, err)
		require.True(t, ok)
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok = e.apply(changed, fakeaws.EvolvingSchemaV6Default, false)
		require.NoError(t, err)
		require.True(t, ok, "the default is the answer to formae's unset, not a concurrent change")
		reqs := e.cloud.updateRequests()
		require.Len(t, reqs, 2)
		require.NotNil(t, reqs[1].PatchDocument)
		assert.NotContains(t, *reqs[1].PatchDocument, "/Extra", "the default is not unset again")
		e.declared = changed
		e.sync()
		assert.Equal(t, 0, e.driftCount())
	})

	runEvo(t, "H2 another writer removes a provider default the code omits: not drift", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{onWrite: withSet("Extra", "provider-filled"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.del("Extra")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the code omits it and the cloud lacks it: code and cloud agree")
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
		e.cloud.set("Extra", "provider-filled")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the provider putting its default back is the baseline again")
	})

	runEvo(t, "H2 after an outside removal of a default, the code may declare the field", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{onWrite: withSet("Extra", "provider-filled"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.del("Extra")
		e.sync()
		soft, changes := e.simulate(declaredWith("Extra", "user"), fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft, "absent and the refilled default are both 'unset or default': not an outside change")
		assert.True(t, changes)
	})

	runEvo(t, "H2 a field the package cannot express is removed by an outside change", func(t *testing.T) {
		// Extra was written by formae (baseline user, not a default), so its
		// removal is a real outside change; the old package cannot express it.
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Extra", "user"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.del("Extra")
		e.sync()
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "the code does not have it and the cloud no longer has it: nothing differs")
	})

	runEvo(t, "H4 a half-applied reconcile with a newer package brings the written field into the lens", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = "Mode"
		e.cloud.mu.Unlock()
		changed := strings.Replace(declaredWith("Config.Extra", "x"), `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV2Added, true)
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, "x", gjsonGet(e.cloud.get(), "Config.Extra"), "the write landed")
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = ""
		e.cloud.mu.Unlock()
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the matched write under V2 joined the lens")
	})

	runEvo(t, "H3 hard reconcile leaves top-level technical fields alone", func(t *testing.T) {
		e := newEvoEnv(t, withSets("Arn", "arn:1", "Status", "ok"))
		e.sync()
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "arn:1", gjsonGet(e.cloud.get(), "Arn"), "a technical field is not state")
		assert.Equal(t, "ok", gjsonGet(e.cloud.get(), "Status"))
	})

	runEvo(t, "H4 a half-applied update: a removal answered with the default counts, the failed change keeps its desired state", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Extra", "user"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = "Mode"
		e.cloud.restoreDefaults = map[string]any{"Extra": "d"}
		e.cloud.mu.Unlock()
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV6Default, true) // Mode b fails, Extra unset
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, "a", gjsonGet(e.cloud.get(), "Mode"), "Mode did not change")
		require.Equal(t, "d", gjsonGet(e.cloud.get(), "Extra"), "the provider answered the unset with its default")
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = ""
		e.cloud.mu.Unlock()
		assert.Equal(t, 0, e.driftCount(), "before any sync: the failure result's default is observed, no phantom drift")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "Extra d is formae's write result; Mode a is still the desired state")
		soft, changes := e.simulate(declaredWith("Extra", "user"), fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft, "the old forma is not drift-rejected: Mode's desired state stayed a")
		assert.True(t, changes, "it wants Extra user back")
		soft, changes = e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes, "Extra d is the refilled default of an omitted field: no unset loop")
		soft, changes = e.simulate(changedMode, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft, "Mode's baseline stayed a")
		assert.True(t, changes, "Mode b is still to be written")
	})

	runEvo(t, "H4 a half-applied update's failure result replaces the unknown-path record", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "x"))
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = "Mode"
		e.cloud.mu.Unlock()
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true) // Config.NewNested unset lands, Mode fails
		require.NoError(t, err)
		require.False(t, ok)
		require.Nil(t, gjsonGet(e.cloud.get(), "Config.NewNested"))
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "before any sync: the failure result showed no unknown, the record is empty")
	})

	runEvo(t, "H4 a half-applied update whose removal failed keeps the field desired", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Extra", "user"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = "Extra" // the removal of Extra fails; Mode b lands
		e.cloud.mu.Unlock()
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV6Default, true)
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, "user", gjsonGet(e.cloud.get(), "Extra"), "the removal did not land")
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = ""
		e.cloud.mu.Unlock()
		assert.Equal(t, 0, e.driftCount(), "before any sync: no phantom drift")
		pre, preChanges := e.simulate(changedMode, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, pre)
		assert.True(t, preChanges, "before any sync the failed removal is still planned")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "user is still the baseline: a value equal to the prior one is a failed removal, not a default")
		soft, changes := e.simulate(changedMode, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft)
		assert.True(t, changes, "the retry still removes Extra")
		e.cloud.del("Extra")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the stored desired state still holds Extra user: an outside deletion is drift")
	})

	for _, tc := range []struct {
		name, field, raw, keep, gone string
		goneValue                    any
	}{
		{"free-form document", "Policy", `{"A":1,"B":2}`, "Policy.B", "Policy.A", 1},
		{"typed container", "Config", `{"Mode":"m","Size":1}`, "Config.Size", "Config.Mode", "m"},
		{"free-form map", "Tags", `{"env":"dev","team":"a"}`, "Tags.team", "Tags.env", "dev"},
	} {
		runEvo(t, "H4 a half-applied removal of a "+tc.name+" is judged per leaf", func(t *testing.T) {
			declared := declaredWithRaw(tc.field, tc.raw)
			e := newEvoEnvWith(t, evoOpts{declared: declared})
			e.sync()
			e.cloud.mu.Lock()
			e.cloud.partialFailPath = tc.keep // this leaf's removal fails, the rest lands
			e.cloud.mu.Unlock()
			without, err := sjson.Delete(declared, tc.field)
			require.NoError(t, err)
			err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
			require.NoError(t, err)
			require.False(t, ok)
			require.NotNil(t, gjsonGet(e.cloud.get(), tc.keep), "the failed leaf stayed")
			e.cloud.mu.Lock()
			e.cloud.partialFailPath = ""
			e.cloud.mu.Unlock()
			assert.Equal(t, 0, e.driftCount())
			soft, changes := e.simulate(without, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, accepted, soft)
			assert.True(t, changes, "the failed leaf is still to be removed")
			e.cloud.del(tc.keep)
			e.sync()
			assert.Equal(t, 1, e.driftCount(), "the failed leaf kept its desired value: its outside deletion is drift")
		})

		runEvo(t, "H4 a half-applied removal of a "+tc.name+" records the leaf that went", func(t *testing.T) {
			declared := declaredWithRaw(tc.field, tc.raw)
			e := newEvoEnvWith(t, evoOpts{declared: declared})
			e.sync()
			e.cloud.mu.Lock()
			e.cloud.partialFailPath = tc.keep
			e.cloud.mu.Unlock()
			without, err := sjson.Delete(declared, tc.field)
			require.NoError(t, err)
			_, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
			require.False(t, ok)
			require.Nil(t, gjsonGet(e.cloud.get(), tc.gone), "this leaf's removal landed")
			e.cloud.mu.Lock()
			e.cloud.partialFailPath = ""
			e.cloud.mu.Unlock()
			e.cloud.set(tc.gone, tc.goneValue) // the old value comes back from outside
			e.sync()
			assert.Equal(t, 1, e.driftCount(), "the removal was recorded: the old value returning is an outside change")
		})
	}

	runEvo(t, "H4 a half-applied hard reconcile with an old package takes the removed field out of the lens", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Config.Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = "Mode"
		e.cloud.mu.Unlock()
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true) // V1 omits Config.Extra: removed; Mode fails
		require.NoError(t, err)
		require.False(t, ok)
		require.Nil(t, gjsonGet(e.cloud.get(), "Config.Extra"))
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = ""
		e.cloud.mu.Unlock()
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the V1 reconcile removed it and cannot express it: it left the lens")
	})

	runEvo(t, "H4 a half-applied hard reconcile with an old package does not widen the lens", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.set("Config.Extra", "x")
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = "Mode" // Mode fails, the removal of Config.Extra lands
		e.cloud.mu.Unlock()
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.False(t, ok)
		require.Nil(t, gjsonGet(e.cloud.get(), "Config.Extra"))
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = ""
		e.cloud.mu.Unlock()
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the V1 package cannot express Config.Extra: it stays out of the lens")
	})

	runEvo(t, "H4 a half-applied update records only the change that landed", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = "Policy"
		e.cloud.mu.Unlock()
		without, _ := sjson.Delete(changedMode, "Policy")
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"), "Mode landed")
		require.NotNil(t, gjsonGet(e.cloud.get(), "Policy"), "the removal did not")
		e.cloud.mu.Lock()
		e.cloud.partialFailPath = ""
		e.cloud.mu.Unlock()
		// Before any sync: the failure result already updated the observed state.
		assert.Equal(t, 0, e.driftCount(), "no phantom drift before a sync")
		soft, changes := e.simulate(without, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "the retry is not drift-rejected")
		assert.True(t, changes, "it still wants Policy removed: the failed removal was not recorded")
		soft, changes = e.simulate(changedMode, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes, "Mode b is recorded")
		e.sync()
		assert.Equal(t, 0, e.driftCount())
		e.cloud.set("Mode", "a")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "b was recorded as formae's write: going back to a is an outside change")
	})

	for _, m := range modes[:2] {
		runEvo(t, "H4 "+m.name+" omits a field the provider cannot write without", func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			e.cloud.mu.Lock()
			e.cloud.requiredOnWrite = []string{"Policy"}
			e.cloud.mu.Unlock()
			without, _ := sjson.Delete(evoDeclared, "Policy")
			err, ok := e.applyMode(without, fakeaws.EvolvingSchemaV1, m.mode, m.force)
			require.NoError(t, err)
			require.NotEmpty(t, e.cloud.updateRequests(), "the provider was asked")
			assert.False(t, ok, "the apply errors with the provider's error")
			assert.True(t, e.anyFailureContains("provider: Policy is required"))
			assert.JSONEq(t, evoDeclared, e.cloud.get(), "nothing was written")
			e.sync()
			assert.Equal(t, 0, e.driftCount(), "a failed write does not move the baseline")
			soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, accepted, soft)
		})
		runEvo(t, "H4 "+m.name+" that fails leaves the unknown-path record", func(t *testing.T) {
			if !m.force {
				t.Skip("a soft reconcile is already rejected at submit for the recorded unknown")
			}
			e := newEvoEnv(t, withSet("Config.NewNested", "x"))
			e.sync()
			e.cloud.mu.Lock()
			e.cloud.requiredOnWrite = []string{"Policy"}
			e.cloud.mu.Unlock()
			without, _ := sjson.Delete(evoDeclared, "Policy")
			err, ok := e.applyMode(without, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModeReconcile, true)
			require.NoError(t, err, "a hard reconcile is admitted")
			require.NotEmpty(t, e.cloud.updateRequests(), "the provider was asked and failed")
			require.False(t, ok)
			err = e.submitErr(evoDeclared, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, schemaRejected, classify(t, err), "a failure result without properties replaces nothing")
		})
		runEvo(t, "H4 "+m.name+" that fails also changes Mode: the baseline stays and a retry is accepted", func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			e.cloud.mu.Lock()
			e.cloud.requiredOnWrite = []string{"Policy"}
			e.cloud.mu.Unlock()
			without, _ := sjson.Delete(changedMode, "Policy")
			err, ok := e.applyMode(without, fakeaws.EvolvingSchemaV1, m.mode, m.force)
			require.NoError(t, err)
			require.NotEmpty(t, e.cloud.updateRequests(), "the provider was asked")
			require.False(t, ok)
			assert.True(t, e.anyFailureContains("provider: Policy is required"))
			e.sync()
			assert.Equal(t, 0, e.driftCount(), "recorded only on success: no phantom drift")
			o, _ := e.simulate(without, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, accepted, o, "a retry of the same forma is not drift-rejected")
		})
	}

	for _, m := range modes[:2] {
		runEvo(t, "H5 "+m.name+" omits a create-only field: the resource is replaced", func(t *testing.T) {
			withZone := declaredWith("Zone", "z1")
			e := newEvoEnvWith(t, evoOpts{declared: withZone})
			e.sync()
			err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, m.force)
			require.NoError(t, err)
			require.True(t, ok)
			e.cloud.mu.Lock()
			creates := e.cloud.creates
			e.cloud.mu.Unlock()
			assert.Equal(t, 2, creates, "a create-only field can only go away by creating again")
			e.cloud.mu.Lock()
			deletes := e.cloud.deletes
			e.cloud.mu.Unlock()
			assert.Equal(t, 1, deletes, "the old resource was deleted")
			e.cloud.mu.Lock()
			deleted := e.cloud.deleted
			e.cloud.mu.Unlock()
			assert.False(t, deleted, "and the replacement exists")
			assert.Nil(t, gjsonGet(e.cloud.get(), "Zone"))
		})
	}

	runEvo(t, "H6 hard reconcile of unchanged code when the recorded unknown is already gone", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		_, planned := e.check(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		assert.True(t, planned, "the simulation plans from the record")
		e.cloud.del("Config.NewNested")
		reads := e.cloud.readCount()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok, "nothing left to unset in the fresh read: the apply succeeds")
		assert.Greater(t, e.cloud.readCount(), reads, "the apply read the resource")
		assert.JSONEq(t, evoDeclared, e.cloud.get())
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "that read replaced the record")
	})

	// D10: an outside change to a field the code omits lands right before the
	// read before the update: soft reconcile stops instead of unsetting it.
	runEvo(t, "D10 outside change to an omitted field right before the read before the update (soft reconcile)", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.armRead(withSet("Policy.Effect", "x"))
		without, err := sjson.Delete(evoDeclared, "Policy")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, false)
		e.requireReadFired()
		assert.True(t, err != nil || !ok, "a concurrent outside change stops a soft reconcile")
		assert.Equal(t, "x", gjsonGet(e.cloud.get(), "Policy.Effect"), "and it is not undone")
	})

	runEvo(t, "H6 hard reconcile when the recorded unknown is already gone", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		e.cloud.del("Config.NewNested")
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok, "the unset is computed from the fresh read, not the record")
		assert.JSONEq(t, changedMode, e.cloud.get())
	})
}

// --- C: plugin upgrades and downgrades --------------------------------------

// v3Declared is the forma written against schema V3, which no longer has Mode
// and Config.Size.
func v3Declared() string {
	out := strings.Replace(evoDeclared, "\n  \"Mode\":\"a\",", "", 1)
	return strings.Replace(out, `"Config":{"Mode":"m","Size":1}`, `"Config":{"Mode":"m"}`, 1)
}

func TestUnknownFields_PluginSchemaChange(t *testing.T) {
	// Upgrade: a field becomes known. A value is a version; absent or null is
	// nothing. The code's package (V1) does not know the field, so the value is
	// not drift: a soft reconcile is rejected because the package cannot
	// express it.
	for _, tc := range []struct {
		name     string
		atCreate func(string) string
		change   func(c *evoCloud) // out-of-band change together with the upgrade
		path     string
		want     any // value now known; nil = absent or null, no drift
	}{
		{name: "C2 top-level field with a value becomes known", atCreate: withSet("Extra", "x"), path: "Extra", want: "x"},
		{name: "C2 nested field with a value becomes known", atCreate: withSet("Config.Extra", "x"), path: "Config.Extra", want: "x"},
		{name: "C2 absent field becomes known", path: "Config.Extra"},
		{name: "C2 typed object with a value becomes known", atCreate: withSet("Limits.Max", 5), path: "Limits.Max", want: float64(5)},
		{name: "C2 null field becomes known", atCreate: withSet("Config.Extra", nil), path: "Config.Extra"},
		{name: "C2 field with an empty string becomes known", atCreate: withSet("Extra", ""), path: "Extra", want: ""},
		{name: "C2 field with zero becomes known", atCreate: withSet("Limits.Max", 0), path: "Limits.Max", want: float64(0)},
		{name: "C2 field with false becomes known", atCreate: withSet("Extra", false), path: "Extra", want: false},
		// A fixed typed object without state children is no state content,
		// equal to absent.
		{name: "C2 typed object that is empty becomes known", atCreate: withSet("Limits", map[string]any{}), path: "Limits"},
		{name: "C9 top-level field becomes known while its value changes", atCreate: withSet("Extra", "x"),
			change: func(c *evoCloud) { c.set("Extra", "y") }, path: "Extra", want: "y"},
		{name: "C9 nested field becomes known while its value changes", atCreate: withSet("Config.Extra", "x"),
			change: func(c *evoCloud) { c.set("Config.Extra", "y") }, path: "Config.Extra", want: "y"},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnv(t, tc.atCreate)
			e.sync()
			v := e.versions()
			if tc.change != nil {
				tc.change(e.cloud)
			}
			fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
			e.sync()
			if tc.want == nil {
				e.assertNoStateChange(v, false)
				return
			}
			assert.Greater(t, e.versions(), v, "a value in a newly known field is a version")
			assert.Equal(t, 0, e.driftCount(), "the package does not know the field: not drift")
			e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, tc.path)
			hard, changes := e.check(evoDeclared, fakeaws.EvolvingSchemaV1, true)
			assert.Equal(t, accepted, hard, "hard reconcile bulldozes")
			assert.True(t, changes, "it unsets the value the code does not have")
			absorbed := declaredWith(tc.path, tc.want)
			soft, changes := e.simulate(absorbed, fakeaws.EvolvingSchemaV2Added)
			assert.Equal(t, accepted, soft, "the upgraded package declaring the cloud's value absorbs it")
			assert.False(t, changes)
			r := extracted(t, e, e.stack)
			assert.Equal(t, tc.want, gjsonGet(string(r.Properties), tc.path), "extract outputs the newly known field")
		})
	}

	runEvo(t, "C4 field becomes known while absent, later gets a value", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		e.sync()
		e.assertNoStateChange(v, false)
		e.cloud.set("Config.Extra", "x")
		e.sync()
		assert.Equal(t, v+1, e.versions())
		assert.Equal(t, 0, e.driftCount(), "the package does not know the field: not drift")
		e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, "Config.Extra")
		soft, _ := e.simulate(declaredWith("Config.Extra", "x"), fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft, "a package that has the field can absorb it")
	})

	runEvo(t, "C14 upgraded package that knows the field but does not declare it: drift", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.Extra", "x")
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		e.sync()
		e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, "Config.Extra")
		assert.Equal(t, 0, e.driftCount(), "stored drift uses the last apply's package (V1): none")
		o, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, driftRejected, o, "the package knows Config.Extra, the code does not have the outside value")
		o, _ = e.simulate(declaredWith("Config.Extra", "z"), fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, driftRejected, o, "declaring another value does not absorb the outside value")
	})

	runEvo(t, "C15 package cannot express one field and the plugin does not know another: both reported", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.Extra", "x")
		e.cloud.set("Config.NewNested", "unk-1")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		e.sync()
		err := e.submitErr(evoDeclared, fakeaws.EvolvingSchemaV1)
		require.Error(t, err)
		assert.False(t, classify(t, err) == driftRejected || classify(t, err) == accepted, "neither is drift")
		text := errText(err)
		assert.Contains(t, text, "Config.Extra")
		assert.Contains(t, text, packageBehindMarker)
		assert.Contains(t, text, "Config.NewNested")
		assert.Contains(t, text, schemaChangedMarker)
	})

	runEvo(t, "C16 drift together with a field the package cannot express and an unknown one: drift wins, all reported", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Mode", "z")
		e.cloud.set("Config.Extra", "x")
		e.cloud.set("Config.NewNested", "unk-1")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		e.sync()
		err := e.submitErr(evoDeclared, fakeaws.EvolvingSchemaV1)
		require.True(t, isReconcileRejected(err), "drift wins: %v", err)
		assert.NotEmpty(t, driftObservationID(err), "a drift rejection (with an observation), not an A-only one")
		raw, jerr := json.Marshal(err)
		require.NoError(t, jerr)
		full := err.Error() + string(raw)
		assert.Contains(t, full, "Config.Extra", "the drift rejection also lists the field the package cannot express")
		assert.Contains(t, full, "Config.NewNested", "and the unknown field")
	})

	runEvo(t, "C17 plugin too old wins over drift", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Mode", "z")
		e.sync()
		o, _ := e.simulate(declaredWith("Config.Extra", "x"), fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, pluginTooOld, o)
	})

	runEvo(t, "D8 a field the package cannot express appears right before the read before the update (soft reconcile)", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.armRead(withSet("Config.Extra", "x"))
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV1, false)
		e.requireReadFired()
		assert.True(t, err != nil || !ok, "an outside change to a field the plugin knows stops a soft reconcile")
		assert.Equal(t, "a", gjsonGet(e.cloud.get(), "Mode"))
		assert.Equal(t, "x", gjsonGet(e.cloud.get(), "Config.Extra"), "a soft reconcile does not undo an outside change")
	})

	runEvo(t, "C5 provider-filled field becomes known, hard reconcile unsets it, the provider puts its default back", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Extra", "provider-filled"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV6Default)
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Extra": "d"}
		e.cloud.mu.Unlock()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "d", gjsonGet(e.cloud.get(), "Extra"))
		e.sync()
		e.sync()
		assert.Equal(t, 0, e.driftCount())
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "the default the provider put back is the reconcile's result, not an outside change the package cannot express")
		hard, changes := e.check(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		assert.Equal(t, accepted, hard)
		assert.False(t, changes, "back at the default: no unset/refill loop")
	})

	runEvo(t, "C10 hard reconcile of unchanged code after an upgrade removes the newly known value", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, "Config.Extra")
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Extra"), "the code does not have it: unset")
		e.sync()
		e.sync()
		assert.Equal(t, 0, e.driftCount())
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
	})

	runEvo(t, "C12 patch with the old package after an upgrade leaves the newly known value", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok, "patch does not care")
		assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
		assert.Equal(t, "x", gjsonGet(e.cloud.get(), "Config.Extra"))
		e.sync()
		e.assertPackageBehind(changed, fakeaws.EvolvingSchemaV1, "Config.Extra") // a patch that left it does not absorb it
	})

	runEvo(t, "C13 a field inside set-list elements becomes known across a restart", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Rules.0.Extra", "x"))
		e.sync()
		v := e.versions()
		e.stop()
		e.stop = nil
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.start()
		e.sync()
		e.sync()
		assert.Equal(t, v+1, e.versions(), "the value is one version")
		e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, "Rules")
	})

	runEvo(t, "C11 plugin upgrade across an agent restart", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		v := e.versions()
		e.stop()
		e.stop = nil
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.start()
		e.sync()
		e.sync()
		assert.Equal(t, v+1, e.versions(), "the value is one version")
		assert.Equal(t, 0, e.driftCount(), "the package does not know the field: not drift")
		e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, "Config.Extra")
	})

	runEvo(t, "C5 provider-filled field becomes known: the package cannot express it, a hard reconcile unsets it", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Extra", "provider-filled"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV6Default)
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the package does not know the field: not drift")
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		e.assertPackageBehind(changed, fakeaws.EvolvingSchemaV1, "Extra")
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		e.declared = changed
		e.sync()
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "after the hard reconcile: no drift")
		assert.Nil(t, gjsonGet(e.cloud.get(), "Extra"), "the code does not have it: unset")
		soft, _ := e.simulate(changed, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft)
	})

	runEvo(t, "C6 declared under the new schema, changed while downgraded, upgraded again: drift", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Config.Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "while downgraded the field is unknown: no drift")
		o, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, pluginTooOld, o, "while downgraded the forma declares a field the plugin does not know")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the package knows it and formae wrote x")
		soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, driftRejected, soft)
	})

	runEvo(t, "C6 a version written while downgraded keeps the baseline of the then-unknown field", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Config.Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		e.cloud.set("Mode", "z")
		e.sync()
		e.cloud.set("Mode", "a")
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		soft, changes := e.simulate(e.declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft, "x is still formae's write, and Mode is back")
		assert.False(t, changes)
		soft, changes = e.simulate(declaredWith("Config.Extra", "y"), fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft, "x is the baseline: the code changing it is not drift")
		assert.True(t, changes)
	})

	runEvo(t, "C6 hard reconcile while downgraded unsets formae's own value; after the upgrade it is not drift", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Config.Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Nil(t, gjsonGet(e.cloud.get(), "Config.Extra"), "unset as an unknown")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		soft, changes := e.simulate(declaredWith("Config.Extra", "x"), fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft, "formae's own unset cleared the baseline: not an outside change")
		assert.True(t, changes, "the code wants x back")
	})

	runEvo(t, "C6 declared and reconciled under the new schema, downgrade, upgrade again", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Config.Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		v := e.versions()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		assert.Equal(t, v, e.versions(), "the value equals the last reconcile: no version")
		assert.Equal(t, 0, e.driftCount(), "the value equals the last reconcile: no drift")
		soft, changes := e.simulate(e.declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
	})

	// Downgrade: fields become unknown. Not compared, not extracted; the cloud
	// still returning a nested one (Config.Size) is a schema change, a top-level
	// one (Mode) is ignored; a forma declaring them is an error.
	for _, tc := range []struct {
		name   string
		change func(c *evoCloud)
	}{
		{name: "C3 fields become unknown"},
		{name: "C9 field becomes unknown while its value changes", change: func(c *evoCloud) { c.set("Config.Size", 2) }},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			v := e.versions()
			if tc.change != nil {
				tc.change(e.cloud)
			}
			fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV3Removed)
			e.sync()
			assert.Equal(t, v, e.versions(), "a field becoming unknown is not a version")
			assert.Equal(t, 0, e.driftCount(), "a field becoming unknown is not drift")
			o, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, pluginTooOld, o, "a forma declaring Mode, which the plugin no longer knows")
			soft, _ := e.simulate(v3Declared(), fakeaws.EvolvingSchemaV3Removed)
			assert.Equal(t, schemaRejected, soft, "the cloud still returns Config.Size inside Config")
			hard, changes := e.check(v3Declared(), fakeaws.EvolvingSchemaV3Removed, true)
			assert.Equal(t, accepted, hard)
			assert.True(t, changes, "it unsets Config.Size, which the code does not have; the top-level Mode is left")
			for _, mode := range []struct {
				mode  pkgmodel.FormaApplyMode
				force bool
			}{{pkgmodel.FormaApplyModeReconcile, true}, {pkgmodel.FormaApplyModePatch, false}} {
				err, _ := e.applyMode(evoDeclared, fakeaws.EvolvingSchemaV1, mode.mode, mode.force)
				assert.Equal(t, pluginTooOld, classify(t, err), "mode %s force=%v", mode.mode, mode.force)
			}
			r := extracted(t, e, e.stack)
			assert.Nil(t, gjsonGet(string(r.Properties), "Mode"), "extract must not output a field the plugin no longer knows")
			assert.Nil(t, gjsonGet(string(r.Properties), "Config.Size"))
		})
	}

	runEvo(t, "C7 destroy after a downgrade with a forma declaring fields the plugin no longer knows", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV3Removed)
		e.sync()
		resp, err := e.m.DestroyForma(e.forma(evoDeclared, fakeaws.EvolvingSchemaV1),
			&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile}, "test-client-id", "", "")
		require.NoError(t, err, "destroy is never rejected for fields the plugin no longer knows")
		e.waitIdle("destroy")
		assert.True(t, e.commandSucceeded(resp))
		assert.Nil(t, e.storedIn(e.stack, evoLabel))
	})

	// C8: upgrade with a value (a version, not drift: the package does not know
	// it), then downgrade: the field is unknown again and its presence is a
	// schema change.
	runEvo(t, "C8 upgrade then downgrade", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "after the upgrade: the package does not know the field, not drift")
		v := e.versions()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		e.assertNoStateChange(v, true)
	})
}

// An unknown appearing inside a typed container the code omits: the container
// holds no state, so it is absent as state (not {}).
func TestUnknownFields_OmittedContainer(t *testing.T) {
	runEvo(t, "A3 unknown appears inside a container the code omits", func(t *testing.T) {
		without, err := sjson.Delete(evoDeclared, "Config")
		require.NoError(t, err)
		e := newEvoEnvWith(t, evoOpts{declared: without})
		e.sync()
		v := e.versions()
		e.cloud.set("Config", map[string]any{"NewNested": "unk-1"})
		e.sync()
		e.assertNoStateChange(v, true)
		e.assertNotStored("unk-1")
	})
}
