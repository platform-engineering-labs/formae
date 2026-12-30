// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package workflow_tests_local

// Multi-step and cross-feature scenarios for fields the schema does not know.
// Same rules as unknown_fields_test.go. Each subtest is one scenario, named by
// its ID and what it checks.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"

	"github.com/platform-engineering-labs/formae/internal/metastructure/config"
	"github.com/platform-engineering-labs/formae/internal/testplugin/fakeaws"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

func withSets(pairs ...any) func(string) string {
	return func(doc string) string {
		for i := 0; i+1 < len(pairs); i += 2 {
			doc, _ = sjson.Set(doc, pairs[i].(string), pairs[i+1])
		}
		return doc
	}
}

func declaredWith(path string, value any) string {
	out, _ := sjson.Set(evoDeclared, path, value)
	return out
}

// evoParent is a second, plain resource on the evo stack.
func evoParent() pkgmodel.Resource {
	return pkgmodel.Resource{Label: "p", Type: "FakeAWS::Versioned::Parent", Stack: "evo-stack", Target: evoTarget,
		Schema: pkgmodel.Schema{Identifier: "Name", Fields: []string{"Name", "Value"},
			Hints: map[string]pkgmodel.FieldHint{"Name": {CreateOnly: true}}},
		Properties: json.RawMessage(`{"Name":"p","Value":"1"}`)}
}

func declaredWithRaw(path, raw string) string {
	out, _ := sjson.SetRaw(evoDeclared, path, raw)
	return out
}

// --- S: several syncs in a row, schema changes between them ---------------

func TestUnknownFields_MultiStep(t *testing.T) {
	runEvo(t, "S1 nested unknown appears then five quiet syncs", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.set("Config.NewNested", "unk-1")
		for i := 0; i < 5; i++ {
			e.sync()
		}
		e.assertNoStateChange(v, true)
		e.assertNotStored("unk-1")
	})

	runEvo(t, "S2 nested unknown changes on four consecutive syncs", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		for i, val := range []string{"unk-a", "unk-b", "unk-c", "unk-d"} {
			e.cloud.set("Config.NewNested", val)
			e.sync()
			assert.Equal(t, v, e.versions(), "sync %d must not add a version", i+1)
		}
		e.assertNoStateChange(v, true)
		e.assertNotStored("unk-a", "unk-b", "unk-c", "unk-d")
	})

	runEvo(t, "S3 unknown appears, plugin upgrade makes it known, then it changes", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.set("Config.Extra", "x")
		e.sync()
		e.assertNoStateChange(v, true)
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		e.sync()
		assert.Equal(t, v+1, e.versions(), "step 3 (upgrade, two syncs): the value is one version")
		assert.Equal(t, 0, e.driftCount(), "step 3: the package does not know the field, not drift")
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, v+2, e.versions(), "step 4: a change to a now-known field is a new version")
		assert.Equal(t, 0, e.driftCount(), "step 4: still not drift for the V1 package")
		assert.Equal(t, "y", gjsonGet(string(e.stored().Properties), "Config.Extra"))
		e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, "Config.Extra")
	})

	runEvo(t, "S4 unknown churn does not hide a later known change", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		for _, val := range []string{"unk-a", "unk-b", "unk-c"} {
			e.cloud.set("Config.NewNested", val)
			e.sync()
		}
		e.cloud.set("Mode", "z")
		e.sync()
		assert.Equal(t, v+1, e.versions())
		assert.Equal(t, 1, e.driftCount())
		soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft, "the known change must still reject a soft reconcile")
	})

	runEvo(t, "S5 upgrade, downgrade, change while unknown, upgrade again", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "first upgrade: the package does not know the field, not drift")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "downgrade: the field is unknown, no drift")
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "a change while unknown is not drift")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "upgrade again: still not drift for the V1 package")
		assert.Equal(t, "y", gjsonGet(string(e.stored().Properties), "Config.Extra"), "with the current value")
		e.assertPackageBehind(evoDeclared, fakeaws.EvolvingSchemaV1, "Config.Extra")
	})

	runEvo(t, "S6 old package after the plugin learned a field with a value", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		e.assertPackageBehind(changed, fakeaws.EvolvingSchemaV1, "Config.Extra")
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok, "hard reconcile bulldozes")
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Extra"), "the code does not have it: unset")
		e.declared = changed
		e.sync()
		e.sync()
		v := e.versions()
		assert.Equal(t, 0, e.driftCount(), "after the hard reconcile: no drift")
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Greater(t, e.versions(), v, "a value in a known field is a version")
		assert.Equal(t, 0, e.driftCount(), "the package does not know the field: not drift")
		e.assertPackageBehind(changed, fakeaws.EvolvingSchemaV1, "Config.Extra")
	})

	runEvo(t, "S7 newer package schema without a value for the new field", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft, "the schema lists Config.Extra but the forma declares no value for it")
		assert.False(t, changes)
	})

	runEvo(t, "S7 newer package schema with a null value for the new field", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		declared := declaredWith("Config.Extra", nil)
		soft, changes := e.simulate(declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft, "null is absent: nothing the plugin would have to know")
		assert.False(t, changes)
		for _, mode := range []struct {
			mode  pkgmodel.FormaApplyMode
			force bool
		}{{pkgmodel.FormaApplyModeReconcile, true}, {pkgmodel.FormaApplyModePatch, false}} {
			err, ok := e.applyMode(declared, fakeaws.EvolvingSchemaV2Added, mode.mode, mode.force)
			require.NoError(t, err, "mode %s force=%v", mode.mode, mode.force)
			assert.True(t, ok)
		}
		assert.Empty(t, e.cloud.updateRequests(), "nothing to write")
	})

	runEvo(t, "S9 a status result replaces the record without a sync", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "unk-1"))
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.async = true
		e.cloud.mu.Unlock()
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Nil(t, gjsonGet(e.cloud.get(), "Config.NewNested"))
		soft, changes := e.simulate(changed, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "the status result carried the read without the unknown")
		assert.False(t, changes)
	})

	runEvo(t, "S7 newer package declares an empty object for a field the plugin does not know", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		o, _ := e.simulate(declaredWith("Limits", map[string]any{}), fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, pluginTooOld, o, "only null is absent for the plugin-too-old check; {} is declared")
	})

	runEvo(t, "S8 the create result fills the record: no sync needed", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "unk-1"))
		err := e.submitErr(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, schemaRejected, classify(t, err))
	})

	runEvo(t, "S7 creating a resource with a field the agent's plugin does not know", func(t *testing.T) {
		e := startEvoAgent(t, evoOpts{})
		for _, mode := range []struct {
			mode  pkgmodel.FormaApplyMode
			force bool
		}{{pkgmodel.FormaApplyModeReconcile, false}, {pkgmodel.FormaApplyModeReconcile, true}, {pkgmodel.FormaApplyModePatch, false}} {
			err, _ := e.applyMode(declaredWith("Config.Extra", "x"), fakeaws.EvolvingSchemaV2Added, mode.mode, mode.force)
			assert.Equal(t, pluginTooOld, classify(t, err), "mode %s force=%v", mode.mode, mode.force)
		}
		e.cloud.mu.Lock()
		creates := e.cloud.creates
		e.cloud.mu.Unlock()
		assert.Zero(t, creates, "rejected before the provider is called")
	})

	runEvo(t, "S7 newer package declares a field the agent's plugin does not know", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		declared := declaredWith("Config.Extra", "x")
		for _, mode := range []struct {
			name  string
			mode  pkgmodel.FormaApplyMode
			force bool
		}{
			{"soft", pkgmodel.FormaApplyModeReconcile, false},
			{"hard", pkgmodel.FormaApplyModeReconcile, true},
			{"patch", pkgmodel.FormaApplyModePatch, false},
		} {
			err, _ := e.applyMode(declared, fakeaws.EvolvingSchemaV2Added, mode.mode, mode.force)
			assert.Equal(t, pluginTooOld, classify(t, err), "%s apply", mode.name)
			if err != nil {
				assert.Contains(t, err.Error(), "Config.Extra", "the error names the field")
				assert.Contains(t, err.Error(), fakeaws.EvolvingResourceType, "and the resource type")
			}
		}
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Extra"), "nothing was written")
	})

	runEvo(t, "S8 the unknown-path record survives a restart and clears on the next read", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{discoverable: true})
		e.sync()
		v := e.versions()
		e.cloud.set("Config.NewNested", "unk-1")
		e.cloud.set("NewTop", "unk-2")
		e.sync()
		// The top-level unknown is ignored: never recorded, never reported.
		e.assertSchemaChange([]string{"Config.NewNested"}, []string{"NewTop"})
		reads := e.cloud.readCount()
		e.restart()
		e.assertSchemaChange([]string{"Config.NewNested"}, []string{"NewTop"})
		assert.Equal(t, reads, e.cloud.readCount(), "the record came from storage, not from a read after the restart")
		e.cloud.del("Config.NewNested")
		e.sync()
		e.assertNoStateChange(v, false) // NewTop is still in the cloud: nothing to reject
		e.assertNotStored("unk-1")
		e.assertNotState("unk-2")
	})

	runEvo(t, "S10 the record is from the last read: an unknown gone since is still rejected until the next read", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		e.cloud.del("Config.NewNested")
		soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, schemaRejected, soft)
		e.sync()
		soft, _ = e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft)
	})

	runEvo(t, "S11 a schema change on one stack does not reject a soft reconcile of another", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		other := &pkgmodel.Forma{
			Stacks: []pkgmodel.Stack{{Label: "other-stack"}},
			Resources: []pkgmodel.Resource{{Label: "p", Type: "FakeAWS::Versioned::Parent", Stack: "other-stack",
				Target: evoTarget, Schema: pkgmodel.Schema{Identifier: "Name", Fields: []string{"Name", "Value"},
					Hints: map[string]pkgmodel.FieldHint{"Name": {CreateOnly: true}}},
				Properties: json.RawMessage(`{"Name":"p","Value":"1"}`)}},
			Targets: []pkgmodel.Target{{Label: evoTarget, Namespace: "FakeAWS", Config: json.RawMessage(`{}`)}},
		}
		_, err := e.m.ApplyForma(other, &config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile, Simulate: true},
			"test-client-id", "", "")
		assert.Equal(t, accepted, classify(t, err))
	})

	parent := evoParent()

	runEvo(t, "S14 a command fails on one resource after another resource's update succeeded", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{extra: []pkgmodel.Resource{parent}})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.async = true
		e.cloud.holdStatus = true // evo's update stays in progress until the parent's update landed
		e.cloud.mu.Unlock()
		parent2 := parent
		parent2.Properties = json.RawMessage(`{"Name":"p","Value":"2"}`)
		e.extra = []pkgmodel.Resource{parent2}
		changedMode := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		resp, err := e.m.ApplyForma(e.forma(changedMode, fakeaws.EvolvingSchemaV1),
			&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile, Force: true}, "test-client-id", "", "")
		require.NoError(t, err, "a hard reconcile is admitted")
		require.Eventually(t, func() bool {
			p := e.pollStored(e.stack, "p")
			return p != nil && gjsonGet(string(p.Properties), "Value") == "2"
		}, 15*time.Second, 20*time.Millisecond, "the parent's update landed and was stored")
		require.Eventually(t, func() bool { return len(e.cloud.updateRequests()) > 0 },
			15*time.Second, 20*time.Millisecond, "evo's update was sent")
		e.cloud.mu.Lock()
		e.cloud.statusFail = "provider: rejected"
		e.cloud.holdStatus = false
		e.cloud.mu.Unlock()
		e.waitIdle("apply")
		require.False(t, e.commandSucceeded(resp), "the command failed on evo")
		assert.Equal(t, "a", gjsonGet(e.cloud.get(), "Mode"), "evo's write did not land")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the parent's successful update is recorded; evo is unchanged")
		e.cloud.mu.Lock()
		e.cloud.others["p"] = `{"Name":"p","Value":"1"}`
		e.cloud.mu.Unlock()
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "p's baseline is 2: going back to 1 is an outside change")
	})

	// S12: dropping a resource would bulldoze outside changes made since the last
	// successful reconcile, so a soft reconcile stops (owner rule 2026-12-08); a
	// destroy (C7, W9) or a hard reconcile goes on.
	runEvo(t, "S12 the forma drops a resource whose record lists unknown paths", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{extra: []pkgmodel.Resource{parent}})
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		only := &pkgmodel.Forma{
			Stacks:    []pkgmodel.Stack{{Label: e.stack}},
			Resources: []pkgmodel.Resource{parent},
			Targets:   []pkgmodel.Target{{Label: evoTarget, Namespace: "FakeAWS", Config: json.RawMessage(`{}`)}},
		}
		_, err := e.m.ApplyForma(only, &config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile},
			"test-client-id", "", "")
		assert.Equal(t, schemaRejected, classify(t, err), "destroying it would bulldoze an outside change: soft stops")
		assert.NotNil(t, e.storedIn(e.stack, evoLabel), "not destroyed")
		resp, err := e.m.ApplyForma(only, &config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile, Force: true},
			"test-client-id", "", "")
		require.NoError(t, err, "hard reconcile bulldozes")
		e.waitIdle("hard reconcile")
		assert.True(t, e.commandSucceeded(resp))
		assert.Nil(t, e.storedIn(e.stack, evoLabel), "the dropped resource is destroyed")
	})

	runEvo(t, "S12 the forma drops a resource with a value its package cannot express", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{extra: []pkgmodel.Resource{parent}, plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.set("Config.Extra", "x")
		e.sync()
		only := &pkgmodel.Forma{
			Stacks:    []pkgmodel.Stack{{Label: e.stack}},
			Resources: []pkgmodel.Resource{parent},
			Targets:   []pkgmodel.Target{{Label: evoTarget, Namespace: "FakeAWS", Config: json.RawMessage(`{}`)}},
		}
		_, err := e.m.ApplyForma(only, &config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile},
			"test-client-id", "", "")
		assert.Equal(t, packageBehind, classify(t, err), "destroying it would bulldoze an outside change: soft stops")
		resp, err := e.m.ApplyForma(only, &config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile, Force: true},
			"test-client-id", "", "")
		require.NoError(t, err, "hard reconcile bulldozes")
		e.waitIdle("hard reconcile")
		assert.True(t, e.commandSucceeded(resp))
		assert.Nil(t, e.storedIn(e.stack, evoLabel))
		e.cloud.mu.Lock()
		deleted := e.cloud.deleted
		e.cloud.mu.Unlock()
		assert.True(t, deleted, "gone from the cloud")
	})

	runEvo(t, "S13 two resources, one drifted, one with a schema change: drift wins", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{extra: []pkgmodel.Resource{parent}})
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.cloud.mu.Lock()
		e.cloud.others["p"] = `{"Name":"p","Value":"2"}`
		e.cloud.mu.Unlock()
		e.sync()
		soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft, "precedence: drift before schema change")
		err := e.submitErr(e.declared, fakeaws.EvolvingSchemaV1)
		raw, jerr := json.Marshal(err)
		require.NoError(t, jerr)
		assert.Contains(t, err.Error()+string(raw), "Config.NewNested", "the drift rejection also lists the schema change")
	})

	runEvo(t, "S15 drift on one resource, a field the package cannot express on another: both reported", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added, extra: []pkgmodel.Resource{evoParent()}})
		e.sync()
		e.cloud.set("Config.Extra", "x")
		e.cloud.mu.Lock()
		e.cloud.others["p"] = `{"Name":"p","Value":"2"}`
		e.cloud.mu.Unlock()
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "p's drift is listed; evo's Extra is not drift for V1")
		err := e.submitErr(evoDeclared, fakeaws.EvolvingSchemaV1)
		require.Equal(t, driftRejected, classify(t, err), "drift on p wins: %v", err)
		raw, jerr := json.Marshal(err)
		require.NoError(t, jerr)
		full := err.Error() + string(raw)
		assert.Contains(t, full, "Config.Extra", "evo's package-behind finding is listed too")
		assert.Contains(t, full, packageBehindMarker)
		assert.Contains(t, full, `"p"`, "and p's drift")
	})

	runEvo(t, "S9 agent restart in the middle of a hard reconcile", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "unk-1"))
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.async = true
		e.cloud.holdStatus = true
		e.cloud.mu.Unlock()
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		_, err := e.m.ApplyForma(e.forma(changed, fakeaws.EvolvingSchemaV1),
			&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile, Force: true}, "test-client-id", "", "")
		require.NoError(t, err)
		require.Eventually(t, func() bool { return len(e.cloud.updateRequests()) > 0 }, 15*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			e.cloud.mu.Lock()
			defer e.cloud.mu.Unlock()
			return e.cloud.statusSeen > 0
		}, 15*time.Second, 20*time.Millisecond, "the update must be in progress before the restart")
		assert.Equal(t, "a", gjsonGet(e.cloud.get(), "Mode"), "the write has not landed before the restart")
		e.restart()
		e.cloud.mu.Lock()
		e.cloud.holdStatus = false
		e.cloud.mu.Unlock()
		e.waitIdle("resumed update")
		assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"), "the resumed update must land")
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.NewNested"), "and unset the unknown field")
		e.declared = changed
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "no drift after the resumed update")
		e.assertNotStored("unk-1")
	})
}

// --- R: rows written before the fix still carry unknown fields ------------

func TestUnknownFields_Rollout(t *testing.T) {
	seed := func(t *testing.T) *evoEnv {
		e := newEvoEnv(t, nil)
		e.sync()
		// A row as today's code writes it: the nested unknown sits in Properties.
		r := e.stored()
		props, err := sjson.SetBytes(r.Properties, "Config.NewNested", "unk-1")
		require.NoError(t, err)
		r.Properties = props
		cmds, err := e.m.Datastore.LoadFormaCommands()
		require.NoError(t, err)
		require.NotEmpty(t, cmds)
		_, err = e.m.Datastore.StoreResource(r, cmds[0].ID)
		require.NoError(t, err)
		e.cloud.set("Config.NewNested", "unk-1")
		return e
	}

	runEvo(t, "R1 pre-fix row with a nested unknown, cloud unchanged", func(t *testing.T) {
		e := seed(t)
		v := e.versions()
		e.sync()
		e.sync()
		e.assertNoStateChange(v, true)
		r := extracted(t, e, e.stack)
		assert.Nil(t, gjsonGet(string(r.Properties), "Config.NewNested"), "extract must not output it")
	})

	runEvo(t, "R2 pre-fix row with a nested unknown, cloud changes it", func(t *testing.T) {
		e := seed(t)
		v := e.versions()
		e.cloud.set("Config.NewNested", "unk-2")
		e.sync()
		e.assertNoStateChange(v, true)
	})
}

// --- X: top-level technical fields (an ARN, a status) and references -------
//
// There is no schema hint for outputs. What a user can reach through a
// reference is declared by the package's resolvables; the agent ignores a
// top-level field the schema does not know (rule in unknown_fields_test.go),
// and a reference to it resolves from the plugin's read.

func dependentOn(property string) pkgmodel.Resource {
	return pkgmodel.Resource{
		Label: "dep",
		Type:  "FakeAWS::Versioned::Consumer",
		Properties: json.RawMessage(`{"Name":"dep","ParentRef":{"$res":true,"$label":"evo","$type":"` +
			fakeaws.EvolvingResourceType + `","$stack":"evo-stack","$property":"` + property + `"}}`),
		Stack:  "evo-stack",
		Target: evoTarget,
		Schema: pkgmodel.Schema{Identifier: "Name", Fields: []string{"Name", "ParentRef"},
			Hints: map[string]pkgmodel.FieldHint{"Name": {CreateOnly: true}}},
	}
}

func refValue(t *testing.T, e *evoEnv) any {
	r := e.storedIn(e.stack, "dep")
	require.NotNil(t, r, "dependent not stored")
	return gjsonGet(string(r.Properties), "ParentRef.$value")
}

func TestUnknownFields_References(t *testing.T) {
	for _, tc := range []struct {
		name, path string
	}{
		{"X2 reference to a top-level technical field", "Arn"},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnvWith(t, evoOpts{onWrite: withSet(tc.path, "arn:1"), extra: []pkgmodel.Resource{dependentOn(tc.path)}})
			assert.Equal(t, "arn:1", refValue(t, e), "the reference must resolve at create")
			e.sync()
			e.sync()
			v := e.versions()
			assert.Equal(t, 0, e.driftCount(), "no drift on either resource")
			e.cloud.set(tc.path, "arn:2")
			e.sync()
			assert.Equal(t, v, e.versions(), "a technical field's change is not a version")
			assert.Equal(t, 0, e.driftCount(), "a technical field's change is not drift")
			err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, false)
			require.NoError(t, err, "re-applying must not be rejected")
			if !ok {
				// Record whether a second attempt goes through; the expectation
				// stays that the first one does.
				_, ok2 := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, false)
				t.Logf("first re-apply failed; second re-apply succeeded=%v, ref=%v", ok2, refValue(t, e))
			}
			require.True(t, ok, "the dependent's update must not be rejected")
			assert.Equal(t, "arn:2", refValue(t, e), "the dependent picks up the new value on the next reconcile")
		})
	}

	runEvo(t, "X5 content below a top-level technical object is ignored too", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Status", map[string]any{"Phase": "ok"}))
		e.sync()
		v := e.versions()
		e.cloud.set("Status.NewChild", "x")
		e.sync()
		assert.Equal(t, v, e.versions(), "not state")
		assert.Equal(t, 0, e.driftCount())
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "not a schema change: the whole top-level field is ignored")
		assert.False(t, changes)
		changedMode := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "x", gjsonGet(e.cloud.get(), "Status.NewChild"), "hard reconcile never unsets it")
	})

	runEvo(t, "X4 technical field changes on a resource nobody references", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Arn", "arn:1"))
		e.sync()
		v := e.versions()
		e.cloud.set("Arn", "arn:2")
		e.sync()
		e.assertNoStateChange(v, false)
		e.assertNotState("arn:1", "arn:2")
		r := extracted(t, e, e.stack)
		assert.Nil(t, gjsonGet(string(r.Properties), "Arn"), "extract does not output a field the schema does not know")
	})
}

func TestUnknownFields_WholeObjectReference(t *testing.T) {
	runEvo(t, "X3 reference to a whole typed object that gains an unknown sub-field", func(t *testing.T) {
		// The unknown is there from the create on, so dep resolves Config while
		// it is live.
		e := newEvoEnvWith(t, evoOpts{extra: []pkgmodel.Resource{dependentOn("Config")},
			onWrite: withSet("Config.NewNested", "unk-1")})
		e.sync()
		e.sync()
		r0 := e.storedIn(e.stack, "dep")
		require.NotNil(t, r0)
		require.Equal(t, "m", gjsonGet(string(r0.Properties), "ParentRef.$value.Mode"), "the reference resolved")
		assert.Nil(t, gjsonGet(string(r0.Properties), "ParentRef.$value.NewNested"),
			"resolved while the unknown was live: still not part of the value")
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		assert.True(t, ok, "a hard reconcile of the unchanged forma must succeed")
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.NewNested"), "and unsets the unknown field")
		r := e.storedIn(e.stack, "dep")
		require.NotNil(t, r)
		assert.Equal(t, "m", gjsonGet(string(r.Properties), "ParentRef.$value.Mode"),
			"the reference keeps resolving to the whole object with its known fields")
		assert.Nil(t, gjsonGet(string(r.Properties), "ParentRef.$value.NewNested"),
			"the unknown sub-field is not part of the resolved value")
	})
}

// --- P: secret values ------------------------------------------------------

func TestUnknownFields_Secrets(t *testing.T) {
	runEvo(t, "P1 unknown field becomes known and secret through a plugin upgrade", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Extra", "s3cr3t-value"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV4Secret)
		e.sync()
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the package does not know the field: not drift")
		e.assertSecretGone("s3cr3t-value")
	})

	runEvo(t, "P2 package marks a field secret that the agent's plugin knows but not as secret", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		declared := declaredWith("Extra", "s3cr3t-2")
		err, ok := e.apply(declared, fakeaws.EvolvingSchemaV4Secret, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "s3cr3t-2", gjsonGet(e.cloud.get(), "Extra"), "the secret reached the cloud")
		assert.NotNil(t, gjsonGet(string(e.stored().Properties), "Extra"), "the row holds the secret, hashed")
		e.assertSecretGone("s3cr3t-2")
		e.declared = declared
		v := e.versions()
		e.sync()
		e.sync()
		e.assertSecretGone("s3cr3t-2")
		assert.Equal(t, v, e.versions(), "syncs compare under the union: no churn")
		assert.Equal(t, 0, e.driftCount())
	})

	runEvo(t, "P4 a whole-body plugin never writes a masked secret back", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV4Secret)
		declared := declaredWith("Extra", "s3cr3t-6")
		e := newEvoEnvWith(t, evoOpts{declared: declared,
			plugin: fakeaws.EvolvingSchemaV4Secret, pkg: fakeaws.EvolvingSchemaV4Secret})
		e.cloud.mu.Lock()
		e.cloud.fullBodyContract = true
		e.cloud.mu.Unlock()
		e.sync()
		changed := strings.Replace(declared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV4Secret, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
		assert.Equal(t, "s3cr3t-6", gjsonGet(e.cloud.get(), "Extra"), "the unchanged secret keeps its value, not the mask")
		reqs := e.cloud.updateRequests()
		require.NotEmpty(t, reqs)
		prior := string(reqs[len(reqs)-1].PriorProperties)
		require.NotNil(t, gjsonGet(prior, "Extra"), "the prior carries the secret field")
		assert.NotContains(t, prior, "s3cr3t-6", "the prior secret reaches the plugin masked")
	})

	runEvo(t, "P3 plugin marks a field secret while a command is running", func(t *testing.T) {
		declared := declaredWith("Extra", "s3cr3t-5")
		e := newEvoEnvWith(t, evoOpts{declared: declared,
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.async = true
		e.cloud.holdStatus = true
		e.cloud.mu.Unlock()
		changed := strings.Replace(declared, `"Mode":"a"`, `"Mode":"b"`, 1)
		resp, err := e.m.ApplyForma(e.forma(changed, fakeaws.EvolvingSchemaV2Added),
			&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile}, "test-client-id", "", "")
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			e.cloud.mu.Lock()
			defer e.cloud.mu.Unlock()
			return e.cloud.statusSeen > 0
		}, 15*time.Second, 20*time.Millisecond, "the update must be in progress")
		defer func() {
			assert.True(t, e.commandSucceeded(resp), "the held update completed despite the scrub")
		}()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV4Secret)
		require.NoError(t, e.m.ForceSync())
		require.Eventually(t, func() bool {
			all, err := e.m.Datastore.LoadAllResourceVersions()
			if err != nil {
				return false
			}
			raw, err := json.Marshal(all)
			if err != nil || strings.Contains(string(raw), "s3cr3t-5") {
				return false
			}
			cmds, err := e.m.Datastore.LoadFormaCommands()
			if err != nil {
				return false
			}
			for _, c := range cmds {
				if c.ID == resp.CommandID {
					continue // the held command is scrubbed once it finishes
				}
				raw, err := json.Marshal(c)
				if err != nil || strings.Contains(string(raw), "s3cr3t-5") {
					return false
				}
			}
			return true
		}, 15*time.Second, 100*time.Millisecond, "the stored versions and finished commands are scrubbed while the update is still held")
		e.cloud.mu.Lock()
		e.cloud.holdStatus = false
		e.cloud.mu.Unlock()
		e.waitIdle("held update")
		e.declared = changed
		e.sync()
		e.assertSecretGone("s3cr3t-5")
		e.restart()
		e.sync()
		e.assertSecretGone("s3cr3t-5")
	})
}

// --- L/T: list shapes, maps, recursion, type changes ----------------------

const twoRules = `[{"Id":"r1","Action":"allow"},{"Id":"r2","Action":"deny"}]`

func TestUnknownFields_Shapes(t *testing.T) {
	declared2 := declaredWithRaw("Rules", twoRules)

	runEvo(t, "L0 set-list reordered by the cloud, no unknown fields (control)", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declared2})
		e.sync()
		v := e.versions()
		e.cloud.setRaw("Rules", `[{"Id":"r2","Action":"deny"},{"Id":"r1","Action":"allow"}]`)
		e.sync()
		e.assertNoStateChange(v, false)
	})

	runEvo(t, "L1 set-list reordered by the cloud, elements carry unknown fields", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declared2, onWrite: withSets("Rules.0.NewNested", "unk-a", "Rules.1.NewNested", "unk-b")})
		e.sync()
		v := e.versions()
		e.cloud.setRaw("Rules", `[{"Id":"r2","Action":"deny","NewNested":"unk-b"},{"Id":"r1","Action":"allow","NewNested":"unk-a"}]`)
		e.sync()
		e.assertNoStateChange(v, true)
		e.assertNotStored("unk-a", "unk-b")
	})

	runEvo(t, "L2 cloud adds a set-list element next to elements with unknown fields", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declared2, onWrite: withSets("Rules.0.NewNested", "unk-a")})
		e.sync()
		v := e.versions()
		e.cloud.setRaw("Rules.-1", `{"Id":"r3","Action":"allow"}`)
		e.sync()
		assert.Equal(t, v+1, e.versions(), "a new element is a known change")
		assert.Equal(t, 1, e.driftCount())
	})

	runEvo(t, "L3 cloud removes the set-list element that carries an unknown field", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declared2, onWrite: withSets("Rules.1.NewNested", "unk-b")})
		e.sync()
		v := e.versions()
		e.cloud.setRaw("Rules", `[{"Id":"r1","Action":"allow"}]`)
		e.sync()
		assert.Equal(t, v+1, e.versions(), "a removed element is a known change")
		assert.Equal(t, 1, e.driftCount())
		soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft, "formae wrote the element, so its removal rejects a soft reconcile")
	})

	runEvo(t, "L4 keyed-list element's known value changes while it carries an unknown", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Members.0.NewNested", "unk-a"))
		e.sync()
		v := e.versions()
		e.cloud.set("Members.0.Value", "v2")
		e.sync()
		e.assertStateChange(v)
	})

	runEvo(t, "L6 unknown field inside a typed map value", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.set("Routes.r1.NewNested", "unk-1")
		e.sync()
		e.assertNoStateChange(v, true)
	})

	runEvo(t, "L7 known field inside a typed map value changes (control)", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.set("Routes.r1.Target", "t2")
		e.sync()
		e.assertStateChange(v)
	})

	runEvo(t, "L8 known field below a recursion cut changes (control)", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.set("Node.Child.Name", "c2")
		e.sync()
		e.assertStateChange(v)
	})

	runEvo(t, "L9 unknown field below a recursion cut appears", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.set("Node.Child.NewNested", "unk-1")
		e.sync()
		e.assertNoStateChange(v, true)
	})

	runEvo(t, "T1 nested unknown changes type from value to object", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "unk-1"))
		e.sync()
		v := e.versions()
		e.cloud.setRaw("Config.NewNested", `{"a":"unk-2"}`)
		e.sync()
		e.assertNoStateChange(v, true)
		e.assertNotStored("unk-1", "unk-2")
	})

	runEvo(t, "T2 known field changes type from value to object (control)", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.setRaw("Mode", `{"a":1}`)
		e.sync()
		e.assertStateChange(v)
	})
}

// --- W: formae's own writes -----------------------------------------------

func TestUnknownFields_Writes(t *testing.T) {
	changedMode := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
	changedSteps := strings.Replace(evoDeclared, `"Steps":[{"Name":"s1"}]`, `"Steps":[{"Name":"s2"}]`, 1)
	changedMembers := strings.Replace(evoDeclared, `"Value":"v1"`, `"Value":"v2"`, 1)

	// W1/W2: a full-body plugin can only leave unknown fields alone if formae
	// hands it the fresh read, unknown fields included, as prior properties.
	for _, tc := range []struct{ name, unknown string }{
		{"W1 patch hands a full-body plugin the nested unknown as prior", "Config.NewNested"},
		{"W2 patch hands a full-body plugin the top-level unknown as prior", "NewTop"},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnv(t, withSet(tc.unknown, "keep-me"))
			e.cloud.mu.Lock()
			e.cloud.fullBodyContract = true
			e.cloud.mu.Unlock()
			e.sync()
			e.cloud.set(tc.unknown, "keep-me-2")
			err, ok := e.applyMode(changedMode, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
			require.NoError(t, err)
			require.True(t, ok)
			reqs := e.cloud.updateRequests()
			require.NotEmpty(t, reqs)
			assert.Equal(t, "keep-me-2", gjsonGet(string(reqs[len(reqs)-1].PriorProperties), tc.unknown),
				"prior properties carry the unknown field as the cloud has it now")
			assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
			assert.Equal(t, "keep-me-2", gjsonGet(e.cloud.get(), tc.unknown),
				"a contract-keeping full-body plugin leaves the unknown field")
		})
	}

	// W3-W5: hard reconcile changes a known value inside an element or atomic
	// object that carries an unknown field: the known value is written, the
	// unknown one unset.
	changedSpec := strings.Replace(evoDeclared, `"Spec":{"A":"x"}`, `"Spec":{"A":"y"}`, 1)
	for _, tc := range []struct{ name, unknown, declared string }{
		{"W3 hard reconcile with an unknown in an ordered-list element", "Steps.0.NewNested", changedSteps},
		{"W4 hard reconcile with an unknown in a keyed-list element", "Members.0.NewNested", changedMembers},
		{"W5 hard reconcile with an unknown in an atomic object", "Spec.NewNested", changedSpec},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			e.cloud.set(tc.unknown, "unk-1")
			e.sync()
			err, ok := e.apply(tc.declared, fakeaws.EvolvingSchemaV1, true)
			require.NoError(t, err)
			require.True(t, ok)
			assert.JSONEq(t, tc.declared, e.cloud.get(), "the cloud is exactly the code")
		})
	}

	runEvo(t, "W12 patch of an atomic object carries the unknown sub-content as the cloud has it now", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Spec.NewNested", "old"))
		e.cloud.mu.Lock()
		e.cloud.fullBodyContract = true
		e.cloud.mu.Unlock()
		e.sync()
		e.cloud.set("Spec.NewNested", "fresh")
		err, ok := e.applyMode(changedSpec, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "y", gjsonGet(e.cloud.get(), "Spec.A"))
		assert.Equal(t, "fresh", gjsonGet(e.cloud.get(), "Spec.NewNested"))
	})

	// W12 for list elements: the carried unknown is the fresh read's, not the
	// value stored at the last sync. (An ordered list carries nothing: patch
	// overwrites it whole, see W7.)
	for _, tc := range []struct{ name, unknown, declared, path, want string }{
		{"keyed-list element", "Members.0.NewNested", changedMembers, "Members.0.Value", "v2"},
	} {
		runEvo(t, "W12 patch of a "+tc.name+" carries the unknown as the cloud has it now", func(t *testing.T) {
			e := newEvoEnv(t, withSet(tc.unknown, "old"))
			e.cloud.mu.Lock()
			e.cloud.fullBodyContract = true // the body is formae's patch on the prior: a stale or missing carry shows
			e.cloud.mu.Unlock()
			e.sync()
			e.cloud.set(tc.unknown, "fresh")
			err, ok := e.applyMode(tc.declared, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, tc.want, gjsonGet(e.cloud.get(), tc.path))
			assert.Equal(t, "fresh", gjsonGet(e.cloud.get(), tc.unknown))
		})
	}

	// W6: a patch of a keyed-list element leaves its unknown sub-field.
	runEvo(t, "W6 patch of a keyed-list element leaves its unknown sub-field", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Members.0.NewNested", "keep-me"))
		e.sync()
		err, ok := e.applyMode(changedMembers, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "keep-me", gjsonGet(e.cloud.get(), "Members.0.NewNested"),
			"a patch must not remove or reset a field it does not know")
		assert.Equal(t, "v2", gjsonGet(e.cloud.get(), "Members.0.Value"), "the declared change is written")
	})

	// W7: an ordered list has no identity to merge by, so a patch overwrites
	// it whole with the declared list, unknown sub-fields included.
	runEvo(t, "W7 patch of an ordered list overwrites it whole", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Steps.0.NewNested", "dropped"))
		e.sync()
		err, ok := e.applyMode(changedSteps, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, []any{map[string]any{"Name": "s2"}}, gjsonGet(e.cloud.get(), "Steps"), "the declared list is the whole list")
	})

	runEvo(t, "W8 patch after a nested unknown changed", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "unk-1"))
		e.sync()
		e.cloud.set("Config.NewNested", "unk-2")
		err, ok := e.applyMode(changedMode, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		assert.True(t, ok, "a patch must not fail because an unknown field moved")
		assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
		assert.Equal(t, "unk-2", gjsonGet(e.cloud.get(), "Config.NewNested"))
	})

	runEvo(t, "W11 patch under known drift: an unknown field next to it does not change the outcome", func(t *testing.T) {
		changedConfig := strings.Replace(evoDeclared, `"Config":{"Mode":"m","Size":1}`, `"Config":{"Mode":"n","Size":1}`, 1)
		run := func(withUnknown bool) (bool, any, any) {
			e := newEvoEnv(t, nil)
			e.sync()
			e.cloud.set("Mode", "z")
			if withUnknown {
				e.cloud.set("Config.NewNested", "unk-1")
			}
			e.sync()
			err, ok := e.applyMode(changedConfig, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
			mode := gjsonGet(e.cloud.get(), "Config.Mode")
			top := gjsonGet(e.cloud.get(), "Mode")
			e.stop()
			e.stop = nil
			return err == nil && ok, mode, top
		}
		okWithout, modeWithout, topWithout := run(false)
		okWith, modeWith, topWith := run(true)
		assert.True(t, okWithout, "a patch does not care about drift in fields it does not write")
		assert.True(t, okWith, "nor about an unknown field next to it")
		assert.Equal(t, "n", modeWithout)
		assert.Equal(t, "n", modeWith)
		// The patch also declares Mode "a"; the synced state is "z", so the
		// patch's value wins on that field.
		assert.Equal(t, "a", topWithout)
		assert.Equal(t, "a", topWith)
	})

	runEvo(t, "W9 destroy after a nested unknown changed", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "unk-1"))
		e.sync()
		e.cloud.set("Config.NewNested", "unk-2")
		resp, err := e.m.DestroyForma(e.forma(evoDeclared, fakeaws.EvolvingSchemaV1),
			&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile}, "test-client-id", "", "")
		require.NoError(t, err, "destroy must not be rejected because an unknown field moved")
		e.waitIdle("destroy")
		assert.True(t, e.commandSucceeded(resp))
		assert.Nil(t, e.storedIn(e.stack, evoLabel), "the resource is gone")
		e.cloud.mu.Lock()
		deletes, deleted := e.cloud.deletes, e.cloud.deleted
		e.cloud.mu.Unlock()
		assert.Equal(t, 1, deletes, "the cloud resource was deleted")
		assert.True(t, deleted, "and is gone from the cloud")
	})

	runEvo(t, "W10 newer-package forma absorbs a newly known field's value", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		declared := declaredWith("Config.Extra", "x")
		soft, changes := e.simulate(declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes, "declaring the value the cloud already has plans nothing")
		err, ok := e.apply(declared, fakeaws.EvolvingSchemaV2Added, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.declared = declared
		e.restart() // the no-change record must survive a restart
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "absorbed: no drift")
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "a later change of the absorbed field is drift")
		soft, _ = e.simulate(declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, driftRejected, soft)
	})

	runEvo(t, "W10 the absorbed value is the baseline after a restart", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Extra", "x"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		declared := declaredWith("Config.Extra", "x")
		err, ok := e.apply(declared, fakeaws.EvolvingSchemaV2Added, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.declared = declared
		e.restart()
		e.cloud.del("Config.Extra")
		e.sync()
		soft, _ := e.simulate(declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, driftRejected, soft, "x was absorbed; its removal is an outside change")
	})
}

// --- O: discovery, extract, auto-reconcile --------------------------------

// newUnmanagedEvo starts an agent with a discoverable target and a resource
// that exists only in the cloud, then discovers it.
func newUnmanagedEvo(t *testing.T, doc string) *evoEnv {
	t.Helper()
	e := startEvoAgent(t, evoOpts{discoverable: true})
	e.cloud.setDoc(doc)
	_, err := e.m.Datastore.CreateTarget(&pkgmodel.Target{Label: evoTarget, Namespace: "FakeAWS",
		Config: json.RawMessage(`{}`), Discoverable: true})
	require.NoError(t, err)
	e.discover()
	require.Eventually(t, func() bool { return e.pollStored(unmanagedName, evoLabel) != nil },
		15*time.Second, 100*time.Millisecond, "discovery did not store the resource")
	e.waitIdle("discovery sync")
	return e
}

func extracted(t *testing.T, e *evoEnv, stack string) *pkgmodel.Resource {
	f, err := e.m.ExtractResources("")
	require.NoError(t, err)
	for i := range f.Resources {
		if f.Resources[i].Label == evoLabel && f.Resources[i].Stack == stack {
			return &f.Resources[i]
		}
	}
	t.Fatalf("resource not in extract output")
	return nil
}

func TestUnknownFields_OtherPaths(t *testing.T) {
	runEvo(t, "O1 discovered resource: unknown appears and changes over syncs", func(t *testing.T) {
		e := newUnmanagedEvo(t, evoDeclared)
		e.sync()
		v := e.versionsIn(unmanagedName, evoLabel)
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		e.cloud.set("Config.NewNested", "unk-2")
		e.sync()
		assert.Equal(t, v, e.versionsIn(unmanagedName, evoLabel), "an unmanaged row must not gain versions from unknown fields")
		e.assertNotStored("unk-1", "unk-2")
	})

	runEvo(t, "O2 sync, discovery, sync on a managed resource while an unknown appears", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{discoverable: true})
		e.sync()
		v := e.versions()
		e.cloud.set("Config.NewNested", "unk-1")
		e.discover()
		e.sync()
		assert.Nil(t, e.storedIn(unmanagedName, evoLabel), "discovery must not duplicate a managed resource")
		e.assertSchemaChange([]string{"Config.NewNested"}, nil)
		e.assertNoStateChange(v, true)
	})

	runEvo(t, "O3 discovered resource, plugin upgrade makes a field with a value known", func(t *testing.T) {
		doc, _ := sjson.Set(evoDeclared, "Config.Extra", "x")
		e := newUnmanagedEvo(t, doc)
		e.sync()
		r := extracted(t, e, unmanagedName)
		assert.Nil(t, gjsonGet(string(r.Properties), "Config.Extra"), "before the upgrade: not extracted")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e.sync()
		e.sync()
		r = extracted(t, e, unmanagedName)
		assert.Equal(t, "x", gjsonGet(string(r.Properties), "Config.Extra"), "after the upgrade: extracted with its value")
	})

	runEvo(t, "O9 a discovered resource with a reserved tag", func(t *testing.T) {
		doc := withSet("Tags.aws:cloudformation:stack-name", "stack-1")(evoDeclared)
		e := startEvoAgent(t, evoOpts{discoverable: true})
		e.cloud.mu.Lock()
		e.cloud.hideReserved = true
		e.cloud.mu.Unlock()
		e.cloud.setDoc(doc)
		_, err := e.m.Datastore.CreateTarget(&pkgmodel.Target{Label: evoTarget, Namespace: "FakeAWS",
			Config: json.RawMessage(`{}`), Discoverable: true})
		require.NoError(t, err)
		e.discover()
		require.Eventually(t, func() bool { return e.pollStored(unmanagedName, evoLabel) != nil },
			15*time.Second, 100*time.Millisecond, "discovery did not store the resource")
		v := e.versionsIn(unmanagedName, evoLabel)
		e.cloud.set("Tags.aws:cloudformation:stack-name", "stack-2")
		e.sync()
		assert.Equal(t, v, e.versionsIn(unmanagedName, evoLabel), "a reserved entry's change is not a version")
		r := extracted(t, e, unmanagedName)
		assert.NotContains(t, string(r.Properties), "aws:cloudformation", "not extracted")
	})

	runEvo(t, "O4 extract a discovered resource that carries unknown fields", func(t *testing.T) {
		doc := withSets("Config.NewNested", "unk-1", "NewTop", "unk-2")(evoDeclared)
		e := newUnmanagedEvo(t, doc)
		e.sync()
		r := extracted(t, e, unmanagedName)
		assert.Nil(t, gjsonGet(string(r.Properties), "Config.NewNested"), "extract must not emit a nested unknown field")
		assert.Nil(t, gjsonGet(string(r.Properties), "NewTop"), "extract must not emit a top-level unknown field")
	})

	runEvo(t, "O5 extract a managed resource after unknown fields appeared", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.cloud.set("NewTop", "unk-2")
		e.sync()
		r := extracted(t, e, e.stack)
		assert.Nil(t, gjsonGet(string(r.Properties), "Config.NewNested"), "extract must not emit a nested unknown field")
		assert.Nil(t, gjsonGet(string(r.Properties), "NewTop"), "extract must not emit a top-level unknown field")
	})

	autoReconcile := []json.RawMessage{json.RawMessage(`{"Type":"auto-reconcile","IntervalSeconds":3600}`)}

	runEvo(t, "O6 auto-reconcile after an unknown field appeared", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{policies: autoReconcile})
		e.sync()
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		resp, err := e.m.ForceAutoReconcile(e.stack, "", "")
		require.NoError(t, err)
		e.waitIdle("auto-reconcile")
		require.NotNil(t, resp)
		assert.Equal(t, "no drift detected", resp.Message, "an unknown field is not drift, so there is nothing to revert")
		assert.Empty(t, e.cloud.updateRequests(), "auto-reconcile must not write because of an unknown field")
	})

	runEvo(t, "O10 auto-reconcile after a plugin downgrade, the desired state declares a field the plugin lost", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{policies: autoReconcile, declared: declaredWith("Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		e.cloud.set("Mode", "z")
		e.sync()
		before := len(e.cloud.updateRequests())
		resp, err := e.m.ForceAutoReconcile(e.stack, "", "")
		e.waitIdle("auto-reconcile")
		reported := err != nil && strings.Contains(err.Error(), pluginTooOldMarker) ||
			resp != nil && strings.Contains(resp.Message, pluginTooOldMarker)
		assert.True(t, reported, "plugin too old is reported (err=%v)", err)
		assert.Equal(t, before, len(e.cloud.updateRequests()), "nothing is written")
		assert.Equal(t, "z", gjsonGet(e.cloud.get(), "Mode"))
		assert.Equal(t, 1, e.driftCount(), "the drift stays listed")
	})

	runEvo(t, "O10 auto-reconcile after a downgrade refuses the whole stack", func(t *testing.T) {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{policies: autoReconcile, declared: declaredWith("Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added, extra: []pkgmodel.Resource{evoParent()}})
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		e.cloud.set("Mode", "z")
		e.cloud.mu.Lock()
		e.cloud.others["p"] = `{"Name":"p","Value":"2"}`
		e.cloud.mu.Unlock()
		e.sync()
		require.Equal(t, 2, e.driftCount(), "precondition: both resources are listed as drifted")
		resp, err := e.m.ForceAutoReconcile(e.stack, "", "")
		e.waitIdle("auto-reconcile")
		reported := err != nil && strings.Contains(err.Error(), pluginTooOldMarker) ||
			resp != nil && strings.Contains(resp.Message, pluginTooOldMarker)
		assert.True(t, reported, "plugin too old is reported (err=%v)", err)
		assert.Equal(t, "2", gjsonGet(e.cloud.other("p"), "Value"), "the stack is refused as a whole, like a submitted forma (6)")
		assert.Equal(t, 2, e.driftCount(), "both stay listed")
		assert.Equal(t, "z", gjsonGet(e.cloud.get(), "Mode"))
	})

	runEvo(t, "O10 control: the scheduled auto-reconcile runs in this setup", func(t *testing.T) {
		fast := []json.RawMessage{json.RawMessage(`{"Type":"auto-reconcile","IntervalSeconds":1}`)}
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{policies: fast, declared: declaredWith("Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.set("Mode", "z")
		e.sync()
		require.Eventually(t, func() bool { return gjsonGet(e.cloud.get(), "Mode") == "a" },
			10*time.Second, 100*time.Millisecond, "without a downgrade the scheduled run reverts the drift")
	})

	runEvo(t, "O10 scheduled auto-reconcile after a plugin downgrade does not write", func(t *testing.T) {
		fast := []json.RawMessage{json.RawMessage(`{"Type":"auto-reconcile","IntervalSeconds":1}`)}
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV2Added)
		e := newEvoEnvWith(t, evoOpts{policies: fast, declared: declaredWith("Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		e.sync()
		before := len(e.cloud.updateRequests())
		e.cloud.set("Mode", "z")
		e.sync()
		time.Sleep(3 * time.Second) // several scheduled runs
		e.waitIdle("scheduled auto-reconcile")
		assert.Equal(t, before, len(e.cloud.updateRequests()), "nothing is written")
		assert.Equal(t, "z", gjsonGet(e.cloud.get(), "Mode"))
		assert.Equal(t, 1, e.driftCount(), "the drift stays listed")
		// How a scheduled run reports plugin-too-old (command record, log, status)
		// is not designed yet; only the absence of writes is asserted here.
	})

	runEvo(t, "O7 auto-reconcile reverts a known change (control)", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{policies: autoReconcile})
		e.sync()
		e.cloud.set("Mode", "z")
		e.sync()
		_, err := e.m.ForceAutoReconcile(e.stack, "", "")
		require.NoError(t, err)
		require.Eventually(t, func() bool { return gjsonGet(e.cloud.get(), "Mode") == "a" },
			15*time.Second, 100*time.Millisecond, "auto-reconcile must revert the known change")
	})

	runEvo(t, "O8 auto-reconcile with a known change and an unknown field", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{policies: autoReconcile})
		e.sync()
		e.cloud.set("Mode", "z")
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync()
		_, err := e.m.ForceAutoReconcile(e.stack, "", "")
		require.NoError(t, err)
		require.Eventually(t, func() bool { return gjsonGet(e.cloud.get(), "Mode") == "a" },
			15*time.Second, 100*time.Millisecond, "auto-reconcile must revert the known change")
		e.waitIdle("auto-reconcile")
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.NewNested"), "a forced revert is hard: it unsets the unknown field")
		e.sync()
		assert.Equal(t, 0, e.driftCount())
	})
}

// --- N: controls and edge cases raised in design review -------------------

func TestUnknownFields_ReviewCases(t *testing.T) {
	runEvo(t, "N1 hard reconcile removes a top-level field the declaration omits", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		without, _ := sjson.Delete(evoDeclared, "Policy")
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Nil(t, gjsonGet(e.cloud.get(), "Policy"), "bulldozer: the code does not have it")
	})

	runEvo(t, "N2 a known change next to an unknown one still blocks an update (control)", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Mode", "z")
		e.cloud.set("Config.NewNested", "unk-1")
		e.sync() // the known change is recorded, so the stop is a drift rejection at submit
		changedConfig := strings.Replace(evoDeclared, `"Config":{"Mode":"m","Size":1}`, `"Config":{"Mode":"n","Size":1}`, 1)
		err, _ := e.apply(changedConfig, fakeaws.EvolvingSchemaV1, false)
		assert.Equal(t, driftRejected, classify(t, err), "stopped as drift, not for another reason")
		assert.Equal(t, "m", gjsonGet(e.cloud.get(), "Config.Mode"), "the update must not have been written")
	})

	runEvo(t, "N3 a known field becomes secret through a plugin upgrade", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Extra", "s3cr3t-3"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		v, d := e.versions(), e.driftCount()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV4Secret)
		e.sync()
		e.sync()
		assert.Equal(t, d, e.driftCount(), "a hint change alone is not drift")
		assert.Equal(t, v, e.versions(), "a hint change alone is not a version")
		e.assertSecretGone("s3cr3t-3")
		e.restart()
		e.sync()
		e.assertSecretGone("s3cr3t-3")
	})

	runEvo(t, "N4 older package applied after the plugin marked a field secret", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Extra", "s3cr3t-4"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV4Secret)
		e.sync()
		e.sync()
		declared := declaredWith("Extra", "s3cr3t-4")
		err, ok := e.apply(declared, fakeaws.EvolvingSchemaV2Added, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.sync()
		soft, changes := e.simulate(declared, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes, "re-applying the value the cloud already has must plan nothing")
		e.assertSecretGone("s3cr3t-4")
	})

	runEvo(t, "N4 a write with an older package after the plugin marked a field secret hashes with the union", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Extra", "s3cr3t-4"))
		e.sync()
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV4Secret)
		e.sync()
		e.sync()
		err, ok := e.apply(declaredWith("Extra", "s3cr3t-4b"), fakeaws.EvolvingSchemaV2Added, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "s3cr3t-4b", gjsonGet(e.cloud.get(), "Extra"), "an actual write ran")
		e.assertSecretGone("s3cr3t-4", "s3cr3t-4b")
	})

	runEvo(t, "N5 stored row without schema fields still detects a known change", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		all, err := e.m.Datastore.LoadAllResourceVersions()
		require.NoError(t, err)
		var last *datastoreVersion
		for _, rv := range all {
			if rv.Resource != nil && rv.Resource.Label == evoLabel && (last == nil || rv.Version > last.version) {
				last = &datastoreVersion{uri: rv.URI, version: rv.Version, r: rv.Resource}
			}
		}
		require.NotNil(t, last)
		last.r.Schema = pkgmodel.Schema{}
		require.NoError(t, e.m.Datastore.UpdateResourceVersionData(last.uri, last.version, last.r))
		v := e.versions()
		e.cloud.set("Mode", "z")
		e.sync()
		assert.Greater(t, e.versions(), v)
		assert.Equal(t, 1, e.driftCount(), "a known change must be drift even if the stored row has no schema")
		soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft)
	})

	runEvo(t, "N6 typed object whose known children change in an upgrade", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.Fresh", "x"))
		e.sync()
		v := e.versions()
		e.cloud.set("Config.Size", 2)
		e.cloud.set("Config.Fresh", "y")
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV5Reshaped)
		e.sync()
		assert.Equal(t, v+1, e.versions(), "the newly known Fresh has a value: one version")
		assert.Equal(t, 0, e.driftCount(), "Fresh is not in the V1 package and Size is no longer known: no drift")
		o, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, pluginTooOld, o, "the old forma declares Config.Size, which the plugin no longer knows")
	})

	runEvo(t, "N7 co-owned set member gains an unknown sub-field, then its known value changes", func(t *testing.T) {
		declared := declaredWithRaw("Grants", `[{"Id":"g1","Level":1}]`)
		e := newEvoEnvWith(t, evoOpts{declared: declared})
		e.sync()
		e.cloud.set("Grants.0.NewNested", "unk-1")
		e.sync()
		changed := strings.Replace(declared, `"Level":1`, `"Level":2`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.JSONEq(t, `[{"Id":"g1","Level":2}]`, gjsonRaw(e.cloud.get(), "Grants"),
			"bulldozer: the list is exactly the code, the old member and the unknown are gone")
	})

	runEvo(t, "N8 discovery filter on a nested field the schema does not know excludes the resource", func(t *testing.T) {
		e := startEvoAgent(t, evoOpts{discoverable: true})
		e.cloud.setDoc(withSet("Config.Internal", "true")(evoDeclared))
		_, err := e.m.Datastore.CreateTarget(&pkgmodel.Target{Label: evoTarget, Namespace: "FakeAWS",
			Config: json.RawMessage(`{}`), Discoverable: true})
		require.NoError(t, err)
		// A positive control in the same discovery run: an evolving resource the
		// filter lets through. Its finished sync command ends the run.
		control, err := sjson.Set(evoDeclared, "Name", evoControlID)
		require.NoError(t, err)
		e.cloud.mu.Lock()
		e.cloud.controlDoc = control
		e.cloud.mu.Unlock()
		reads := e.cloud.readCount()
		e.discoverAndWait(evoControlID)
		require.Greater(t, e.cloud.readCount(), reads, "discovery read the resource, so the filter had its fields")
		byStack, err := e.m.Datastore.LoadAllResourcesByStack()
		require.NoError(t, err)
		var nativeIDs []string
		for _, r := range byStack[unmanagedName] {
			nativeIDs = append(nativeIDs, r.NativeID)
		}
		require.Contains(t, nativeIDs, evoControlID, "the run stored the control resource")
		assert.NotContains(t, nativeIDs, evoLabel, "the filter must exclude the resource")
	})

	runEvo(t, "N9 discovered row evicted when a filtered unknown nested field appears", func(t *testing.T) {
		e := newUnmanagedEvo(t, evoDeclared)
		e.sync()
		e.cloud.set("Config.Internal", "true")
		e.sync()
		assert.Nil(t, e.storedIn(unmanagedName, evoLabel), "sync must evict the row the filter now matches")
	})
}

type datastoreVersion struct {
	uri, version string
	r            *pkgmodel.Resource
}

// --- U: outside changes to fields the user can set --------------------------
//
// Drift is any difference, for the fields the code's package knows, between
// the code and the cloud, whoever made it (a person, another tool, the cloud).
// No exception for content formae never wrote, for a list the plugin marks as
// shared with other writers (Grants is CoOwned in the fixture), or for a field
// the plugin marks as provider-filled. A hard reconcile makes the cloud exactly
// the code.

func TestUnknownFields_OutsideChanges(t *testing.T) {
	grants := declaredWithRaw("Grants", `[{"Id":"g1","Level":1}]`)
	for _, tc := range []struct {
		name     string
		declared string
		change   func(c *evoCloud)
	}{
		{"U1 another writer adds a tag", evoDeclared, func(c *evoCloud) { c.set("Tags.team", "x") }},
		{"U1 another writer changes a declared tag", evoDeclared, func(c *evoCloud) { c.set("Tags.env", "prod") }},
		{"U1 another writer removes a declared tag", evoDeclared, func(c *evoCloud) { c.del("Tags.env") }},
		{"U1 another writer removes all tags", evoDeclared, func(c *evoCloud) { c.del("Tags") }},
		{"U2 another writer adds a key to a typed map", evoDeclared, func(c *evoCloud) { c.set("Routes.r2", map[string]any{"Target": "t2"}) }},
		{"U2 another writer adds a key to a free-form document", evoDeclared, func(c *evoCloud) { c.set("Policy.Effect", "x") }},
		{"U3 another writer adds an entry to a list the code owns", grants,
			func(c *evoCloud) { c.setRaw("Grants", `[{"Id":"g1","Level":1},{"Id":"g2","Level":1}]`) }},
		{"U3 another writer changes an entry of a list the code owns", grants, func(c *evoCloud) { c.set("Grants.0.Level", 3) }},
		{"U3 another writer adds an element to a keyed list", evoDeclared,
			func(c *evoCloud) { c.setRaw("Members", `[{"Key":"k1","Value":"v1"},{"Key":"k2","Value":"v2"}]`) }},
		{"U3 another writer adds an element to an ordered list", evoDeclared,
			func(c *evoCloud) { c.setRaw("Steps", `[{"Name":"s1"},{"Name":"s2"}]`) }},
	} {
		runEvo(t, tc.name, func(t *testing.T) {
			e := newEvoEnvWith(t, evoOpts{declared: tc.declared})
			e.sync()
			v := e.versions()
			tc.change(e.cloud)
			e.sync()
			e.assertStateChange(v)
			err, ok := e.apply(tc.declared, fakeaws.EvolvingSchemaV1, true)
			require.NoError(t, err)
			require.True(t, ok)
			assert.JSONEq(t, tc.declared, e.cloud.get(), "a hard reconcile makes the cloud exactly the code")
			e.sync()
			assert.Equal(t, 0, e.driftCount())
		})
	}

	runEvo(t, "U4 another writer sets a field the plugin marks as provider-filled", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		v := e.versions()
		e.cloud.set("Extra", "x")
		e.sync()
		assert.Greater(t, e.versions(), v)
		assert.Equal(t, 1, e.driftCount(), "the package knows Extra, the user can set it: drift")
		soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, driftRejected, soft)
	})

	// U5: a reconcile unsets a field the code no longer has and the cloud puts
	// its default back. That is what the reconcile asked for ("unset or back to
	// default"), not drift.
	for _, m := range []struct {
		name   string
		force  bool
		onRead bool
	}{{"soft reconcile", false, false}, {"hard reconcile", true, false},
		{"soft reconcile, default shows on the next read", false, true},
		{"hard reconcile, default shows on the next read", true, true}} {
		runEvo(t, "U5 "+m.name+": the cloud puts its default back after the unset", func(t *testing.T) {
			declared := declaredWith("Extra", "user")
			e := newEvoEnvWith(t, evoOpts{declared: declared,
				plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
			e.sync()
			e.cloud.mu.Lock()
			e.cloud.restoreDefaults = map[string]any{"Extra": "d"}
			e.cloud.restoreOnRead = m.onRead
			e.cloud.mu.Unlock()
			err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV6Default, m.force)
			require.NoError(t, err)
			require.True(t, ok)
			require.NotEmpty(t, e.cloud.updateRequests(), "the omitted field was unset")
			e.declared = evoDeclared
			e.sync()
			e.sync()
			assert.Equal(t, "d", gjsonGet(e.cloud.get(), "Extra"), "the provider put its default back")
			assert.Equal(t, 0, e.driftCount(), "back to default is the reconcile's result: not drift")
			soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
			assert.Equal(t, accepted, soft)
			assert.False(t, changes, "back at the default: nothing left to unset")
			e.cloud.set("Extra", "other")
			e.sync()
			assert.Equal(t, 1, e.driftCount(), "a later change of the default by anyone is drift")
		})
	}

	runEvo(t, "U5 a field without a provider-default hint gets a default back after the unset", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Mode": "default"}
		e.cloud.mu.Unlock()
		without := strings.Replace(evoDeclared, "\n  \"Mode\":\"a\",", "", 1)
		require.NotEqual(t, evoDeclared, without)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "default", gjsonGet(e.cloud.get(), "Mode"))
		e.declared = without
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the provider's answer to the unset is the default, hint or not")
		soft, changes := e.simulate(without, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
	})

	runEvo(t, "U5 a patch's read is the first read after an unset and sees the default", func(t *testing.T) {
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
		err, ok = e.applyMode(changed, fakeaws.EvolvingSchemaV6Default, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.declared = changed
		// The patch's read saw d and closed the first-read window: a later
		// change is an outside change.
		e.cloud.set("Extra", "other")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the patch's read recorded d as the default and closed the window")
		e.cloud.set("Extra", "d")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "d is the baseline: back at it, nothing to list")
		soft, changes := e.simulate(changed, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
	})

	runEvo(t, "U5 agent restart between the unset and the first read that shows the default", func(t *testing.T) {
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
		e.declared = evoDeclared
		e.restart()
		e.sync()
		e.sync()
		assert.Equal(t, "d", gjsonGet(e.cloud.get(), "Extra"))
		assert.Equal(t, 0, e.driftCount(), "the first read after the unset still counts after a restart")
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
	})

	runEvo(t, "U5 the default appears only after the first read following the unset: drift", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Extra", "user"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV6Default, true)
		require.NoError(t, err)
		require.True(t, ok)
		e.declared = evoDeclared
		e.sync()
		require.Nil(t, gjsonGet(e.cloud.get(), "Extra"))
		e.cloud.set("Extra", "d")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "past the boundary a value is an outside change, even the default")
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, driftRejected, soft)
	})

	runEvo(t, "U9 the schema-change error names a map path with * and no keys or values", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Routes.r1.NewObj", map[string]any{"zz-secret-key": "zz-secret-val"})
		e.sync()
		err := e.submitErr(evoDeclared, fakeaws.EvolvingSchemaV1)
		require.Equal(t, schemaRejected, classify(t, err))
		assert.Contains(t, err.Error(), "Routes.*.NewObj")
		assert.NotContains(t, err.Error(), "zz-secret-key", "no descendant paths")
		assert.NotContains(t, err.Error(), "zz-secret-val", "no values")
		assert.NotContains(t, err.Error(), "Routes.r1", "no dynamic map keys")
		reads := e.cloud.readCount()
		e.restart()
		err = e.submitErr(evoDeclared, fakeaws.EvolvingSchemaV1)
		require.Equal(t, schemaRejected, classify(t, err), "the record survives a restart")
		assert.Equal(t, reads, e.cloud.readCount(), "from storage, not from a read after the restart")
		assert.Contains(t, err.Error(), "Routes.*.NewObj")
		assert.NotContains(t, err.Error(), "zz-secret")
		// The persisted record itself must hold only "Routes.*.NewObj"; its storage
		// is not designed yet, so only the rendered error is checked here.
	})

	runEvo(t, "U10 an outside change right after formae's write, before any sync, is drift", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		changedMode := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		e.declared = changedMode
		e.cloud.set("Tags.team", "x")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the first read after a write is a baseline only for what the write unset")
	})

	runEvo(t, "U11 a patch leaves another writer's list entry, and it stays drift", func(t *testing.T) {
		grants := declaredWithRaw("Grants", `[{"Id":"g1","Level":1}]`)
		e := newEvoEnvWith(t, evoOpts{declared: grants})
		e.sync()
		e.cloud.setRaw("Grants", `[{"Id":"g1","Level":1},{"Id":"g2","Level":1}]`)
		e.sync()
		changed := strings.Replace(grants, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Contains(t, gjsonRaw(e.cloud.get(), "Grants"), `"g2"`, "a patch never removes")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the patch did not absorb g2")
	})

	runEvo(t, "U12 a patch of a tag keeps another writer's tag, and it stays drift", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Tags.team", "x")
		e.sync()
		changed := strings.Replace(evoDeclared, `"Tags":{"env":"dev"}`, `"Tags":{"env":"prod"}`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "prod", gjsonGet(e.cloud.get(), "Tags.env"))
		assert.Equal(t, "x", gjsonGet(e.cloud.get(), "Tags.team"), "a patch never removes")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "writing one tag does not absorb another writer's tag")
	})

	runEvo(t, "U15 a patch of one list element keeps another writer's element, and it stays drift", func(t *testing.T) {
		grants := declaredWithRaw("Grants", `[{"Id":"g1","Level":1}]`)
		e := newEvoEnvWith(t, evoOpts{declared: grants})
		e.sync()
		e.cloud.setRaw("Grants", `[{"Id":"g1","Level":1},{"Id":"g2","Level":1}]`)
		e.sync()
		changed := strings.Replace(grants, `"Level":1`, `"Level":2`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Contains(t, gjsonRaw(e.cloud.get(), "Grants"), `"g2"`, "a patch never removes")
		assert.Contains(t, e.cloud.get(), `"Level":2`)
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "writing g1 does not absorb g2")
	})

	runEvo(t, "U16 a patch with a newer package does not pull undeclared fields into the drift lens", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV2Added, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.cloud.set("Extra", "x")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "Extra was not declared by the patch: the lens stays V1 for it")
		soft, _ := e.simulate(changed, fakeaws.EvolvingSchemaV2Added)
		assert.Equal(t, driftRejected, soft, "a V2 submit sees the outside change to Extra")
	})

	runEvo(t, "U16 a field a newer-package patch absorbed joins the drift lens", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		e.cloud.set("Extra", "x")
		e.sync()
		declared := declaredWith("Extra", "x")
		err, ok := e.applyMode(declared, fakeaws.EvolvingSchemaV2Added, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.cloud.set("Extra", "y")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "declared and absorbed by the patch: in the lens")
	})

	runEvo(t, "U17 a new typed-map key holding only an unknown field", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		v := e.versions()
		e.cloud.set("Routes.r2", map[string]any{"NewNested": "unk-1"})
		e.sync()
		assert.Greater(t, e.versions(), v, "a new map key is state, even with no known content")
		assert.Equal(t, 1, e.driftCount())
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft, "drift wins over the schema change")
		e.assertNotStored("unk-1")
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Nil(t, gjsonGet(e.cloud.get(), "Routes.r2"), "hard reconcile removes the key")
	})

	runEvo(t, "U18 a patch declares a value another writer removed", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.armRead(func(doc string) string {
			out, _ := sjson.Delete(doc, "Policy")
			return out
		})
		changed := strings.Replace(evoDeclared, `"Policy":{"Statement":"s"}`, `"Policy":{"Statement":"t"}`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		e.requireReadFired()
		require.True(t, ok, "the op type is chosen against the fresh read (stored state still has Policy)")
		assert.Equal(t, "t", gjsonGet(e.cloud.get(), "Policy.Statement"))
	})

	runEvo(t, "U18 another writer re-creates the value a patch writes, right before the read", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.del("Policy")
		e.sync()
		e.cloud.armRead(withSet("Policy", map[string]any{"Effect": "x"}))
		changed := strings.Replace(evoDeclared, `"Policy":{"Statement":"s"}`, `"Policy":{"Statement":"t"}`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		e.requireReadFired()
		require.True(t, ok)
		assert.JSONEq(t, `{"Effect":"x","Statement":"t"}`, gjsonRaw(e.cloud.get(), "Policy"),
			"written key by key: the other writer's key stays")
	})

	runEvo(t, "U19 after a patch the listing compares with the patched desired state", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		patched := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"z"`, 1)
		err, ok := e.applyMode(patched, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.cloud.set("Mode", "a")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the desired state is z since the patch")
		soft, _ := e.simulate(patched, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft, "listing and submit agree")
	})

	runEvo(t, "U20 a patch declaring an array inside a free-form document writes the whole array", func(t *testing.T) {
		withArr := declaredWithRaw("Policy", `{"Statement":[{"Sid":"a"}]}`)
		e := newEvoEnvWith(t, evoOpts{declared: withArr})
		e.sync()
		e.cloud.setRaw("Policy.Statement", `[{"Sid":"a"},{"Sid":"b"}]`)
		e.sync()
		changed := declaredWithRaw("Policy", `{"Statement":[{"Sid":"a","Effect":"Deny"}]}`)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.JSONEq(t, `[{"Sid":"a","Effect":"Deny"}]`, gjsonRaw(e.cloud.get(), "Policy.Statement"),
			"an array has no identity: declaring it declares all of it")
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "the declared array is absorbed")
	})

	runEvo(t, "U21 a no-change reconcile with a newer package moves the lens", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV2Added, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.cloud.set("Config.Extra", "x")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the lens is V2 now, which knows Config.Extra; the code omits it")
	})

	for _, tc := range []struct{ name, list string }{{"set", "Rules"}, {"ordered", "Steps"}} {
		runEvo(t, "U17 a new "+tc.name+"-list element holding only an unknown field", func(t *testing.T) {
			e := newEvoEnv(t, nil)
			e.sync()
			v := e.versions()
			e.cloud.setRaw(tc.list+".-1", `{"NewNested":"unk-1"}`)
			e.sync()
			assert.Greater(t, e.versions(), v, "a new element is a change of the known list")
			assert.Equal(t, 1, e.driftCount())
			soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, driftRejected, soft)
			e.assertNotStored("unk-1")
			err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
			require.NoError(t, err)
			require.True(t, ok)
			assert.JSONEq(t, evoDeclared, e.cloud.get(), "hard reconcile removes the element")
		})
	}

	runEvo(t, "U22 absorbing an outside deletion clears the baseline", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.del("Policy")
		e.sync()
		without, err := sjson.Delete(evoDeclared, "Policy")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, false)
		require.NoError(t, err, "the code now agrees with the cloud")
		require.True(t, ok)
		e.declared = without
		e.cloud.set("Policy", map[string]any{"Statement": "s"})
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the old value coming back is an outside change, not the baseline")
		soft, _ := e.simulate(without, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft, "a soft reconcile does not silently delete it")
	})

	runEvo(t, "U22 re-adding a field after its deletion was absorbed is not drift", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.del("Policy")
		e.sync()
		without, err := sjson.Delete(evoDeclared, "Policy")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, false)
		require.NoError(t, err)
		require.True(t, ok)
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "the baseline is absent now: the code adds Policy")
		assert.True(t, changes)
	})

	runEvo(t, "U23 a newer-package patch declaring a new field puts it into the drift lens", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		declared := declaredWith("Config.Extra", "x")
		err, ok := e.applyMode(declared, fakeaws.EvolvingSchemaV2Added, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.cloud.set("Config.Extra", "y")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "formae wrote x by patch: the listing covers fields a patch declared")
	})

	runEvo(t, "U24 a nested free-form key another writer added survives a patch and stays drift", func(t *testing.T) {
		nested := declaredWithRaw("Policy", `{"Inner":{"A":"1"}}`)
		e := newEvoEnvWith(t, evoOpts{declared: nested})
		e.sync()
		e.cloud.set("Policy.Inner.B", "2")
		e.sync()
		changed := declaredWithRaw("Policy", `{"Inner":{"A":"2"}}`)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "2", gjsonGet(e.cloud.get(), "Policy.Inner.A"))
		assert.Equal(t, "2", gjsonGet(e.cloud.get(), "Policy.Inner.B"), "key by key at every depth: B stays")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "B was not declared: still drift")
	})

	runEvo(t, "U26 a provider default appearing in the result of a write that did not touch the field is not drift", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Extra": "d"}
		e.cloud.mu.Unlock()
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV6Default, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "d", gjsonGet(e.cloud.get(), "Extra"), "the update result carries the provider's default")
		e.declared = changed
		e.sync()
		assert.Equal(t, 0, e.driftCount())
		soft, _ := e.simulate(changed, fakeaws.EvolvingSchemaV6Default)
		assert.Equal(t, accepted, soft, "not an outside change: soft goes on")
	})

	runEvo(t, "U25 an older package over formae's own newer write: soft goes on, the code wins", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Config.Extra", "x"),
			plugin: fakeaws.EvolvingSchemaV2Added, pkg: fakeaws.EvolvingSchemaV2Added})
		e.sync()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, false)
		require.NoError(t, err, "no change since the last successful reconcile: soft does not stop")
		require.True(t, ok)
		assert.Nil(t, gjsonGet(e.cloud.get(), "Config.Extra"), "the code does not have it: unset")
	})

	runEvo(t, "U14 a patch of a free-form document keeps another writer's key, and it stays drift", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Policy.Effect", "x")
		e.sync()
		changed := strings.Replace(evoDeclared, `"Policy":{"Statement":"s"}`, `"Policy":{"Statement":"t"}`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "t", gjsonGet(e.cloud.get(), "Policy.Statement"))
		assert.Equal(t, "x", gjsonGet(e.cloud.get(), "Policy.Effect"), "a patch never removes")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "absorption is per key: Effect was not declared")
	})

	runEvo(t, "U5 an outside change lands before the first read after a write that returned the default", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{declared: declaredWith("Extra", "user"),
			plugin: fakeaws.EvolvingSchemaV6Default, pkg: fakeaws.EvolvingSchemaV6Default})
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Extra": "d"}
		e.cloud.mu.Unlock()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV6Default, true)
		require.NoError(t, err)
		require.True(t, ok)
		e.declared = evoDeclared
		e.cloud.set("Extra", "other")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the update result already gave the default; the read shows an outside change")
	})

	runEvo(t, "U7 a package with an older map schema still expresses the map's content", func(t *testing.T) {
		e := newEvoEnvWith(t, evoOpts{pkg: fakeaws.EvolvingSchemaV7LeafMap})
		e.sync()
		e.cloud.set("Routes.r1.Target", "t9")
		e.sync()
		soft, _ := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV7LeafMap)
		assert.Equal(t, driftRejected, soft, "the package's leaf Routes covers Routes.r1.Target: drift, not package-behind")
	})

	runEvo(t, "U8 the provider answers an unset unknown field with a value", func(t *testing.T) {
		e := newEvoEnv(t, withSet("Config.NewNested", "x"))
		e.sync()
		e.cloud.mu.Lock()
		e.cloud.restoreDefaults = map[string]any{"Config.NewNested": "d"}
		e.cloud.mu.Unlock()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.NotEmpty(t, e.cloud.updateRequests(), "the unknown field was unset")
		require.Equal(t, "d", gjsonGet(e.cloud.get(), "Config.NewNested"), "the provider answered with a value")
		e.sync()
		e.assertSchemaChange([]string{"Config.NewNested"}, nil) // the refill rule covers known fields only
	})
}

// U6: a cloud-reserved tag (AWS "aws:" keys, which the user can neither set nor
// delete) is technical content: never state, never drift, never a version, no
// rejection of any kind, never extracted, and a hard reconcile leaves it. The
// plugin handles it in its own code, with no schema hint: it keeps reserved
// entries out of what it returns (hideReserved) and carries them over when it
// writes. formae core knows nothing about them and must not remove them from the
// cloud.
func TestUnknownFields_ReservedTags(t *testing.T) {
	runEvo(t, "U6 a whole-body plugin keeps a reserved tag while the code's tags change", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.cloud.mu.Lock()
		e.cloud.hideReserved = true
		e.cloud.fullBodyContract = true
		e.cloud.mu.Unlock()
		e.sync()
		e.cloud.set("Tags.aws:cloudformation:stack-name", "stack-1")
		e.sync()
		changed := strings.Replace(evoDeclared, `"Tags":{"env":"dev"}`, `"Tags":{"env":"prod"}`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "prod", gjsonGet(e.cloud.get(), "Tags.env"))
		assert.Equal(t, "stack-1", gjsonGet(e.cloud.get(), "Tags.aws:cloudformation:stack-name"))
	})

	runEvo(t, "U6 a JSON-patch plugin keeps a reserved tag while the code's tags change", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.cloud.mu.Lock()
		e.cloud.hideReserved = true
		e.cloud.mu.Unlock()
		e.sync()
		e.cloud.set("Tags.aws:cloudformation:stack-name", "stack-1")
		e.sync()
		changed := strings.Replace(evoDeclared, `"Tags":{"env":"dev"}`, `"Tags":{"env":"prod","team":"a"}`, 1)
		err, ok := e.apply(changed, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "prod", gjsonGet(e.cloud.get(), "Tags.env"))
		assert.Equal(t, "stack-1", gjsonGet(e.cloud.get(), "Tags.aws:cloudformation:stack-name"),
			"formae writes the tags it knows, not a whole Tags value")
		e.assertTagsWrittenPerKey()
	})

	for _, tc := range []struct{ name, tags string }{
		{"an empty map", `{}`},
	} {
		runEvo(t, "U6 the code declares "+tc.name+" while the cloud holds only a reserved tag", func(t *testing.T) {
			without, err := sjson.Delete(evoDeclared, "Tags")
			require.NoError(t, err)
			e := newEvoEnvWith(t, evoOpts{declared: without})
			e.cloud.mu.Lock()
			e.cloud.hideReserved = true
			e.cloud.mu.Unlock()
			e.sync()
			e.cloud.set("Tags", map[string]any{"aws:cloudformation:stack-name": "stack-1"})
			e.sync()
			declared := declaredWithRaw("Tags", tc.tags)
			soft, changes := e.simulate(declared, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, accepted, soft)
			assert.False(t, changes, "empty after hiding equals absent: nothing to write")
			err, ok := e.apply(declared, fakeaws.EvolvingSchemaV1, false)
			require.NoError(t, err)
			require.True(t, ok)
			e.declared = declared
			e.sync()
			soft, changes = e.simulate(declared, fakeaws.EvolvingSchemaV1)
			assert.Equal(t, accepted, soft, "no loop")
			assert.False(t, changes)
		})
	}

	runEvo(t, "U6 hard reconcile of code without tags keeps the reserved tag", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.cloud.mu.Lock()
		e.cloud.hideReserved = true
		e.cloud.mu.Unlock()
		e.sync()
		e.cloud.set("Tags.aws:cloudformation:stack-name", "stack-1")
		e.sync()
		without, err := sjson.Delete(evoDeclared, "Tags")
		require.NoError(t, err)
		err, ok := e.apply(without, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Nil(t, gjsonGet(e.cloud.get(), "Tags.env"), "the code's tags are gone")
		assert.Equal(t, "stack-1", gjsonGet(e.cloud.get(), "Tags.aws:cloudformation:stack-name"),
			"the plugin keeps the reserved tag it hides when formae removes the map")
	})

	runEvo(t, "U6 the code adds tags where the cloud has only a reserved tag", func(t *testing.T) {
		without, err := sjson.Delete(evoDeclared, "Tags")
		require.NoError(t, err)
		e := newEvoEnvWith(t, evoOpts{declared: without})
		e.cloud.mu.Lock()
		e.cloud.hideReserved = true
		e.cloud.mu.Unlock()
		e.sync()
		e.cloud.set("Tags", map[string]any{"aws:cloudformation:stack-name": "stack-1"})
		e.sync()
		err, ok := e.apply(evoDeclared, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "dev", gjsonGet(e.cloud.get(), "Tags.env"))
		assert.Equal(t, "stack-1", gjsonGet(e.cloud.get(), "Tags.aws:cloudformation:stack-name"),
			"the plugin carries the reserved tag when formae creates the map")
	})

	runEvo(t, "U13 a patch declaring the outside value absorbs it", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.sync()
		e.cloud.set("Mode", "z")
		e.sync()
		changed := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"z"`, 1)
		err, ok := e.applyMode(changed, fakeaws.EvolvingSchemaV1, pkgmodel.FormaApplyModePatch, false)
		require.NoError(t, err)
		require.True(t, ok)
		e.restart() // the no-change record must survive a restart
		e.sync()
		assert.Equal(t, 0, e.driftCount(), "a declared field equal to the cloud is absorbed, in any mode")
		e.cloud.set("Mode", "a")
		e.sync()
		assert.Equal(t, 1, e.driftCount(), "the baseline is z now: going back to a is an outside change")
		soft, _ := e.simulate(changed, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, driftRejected, soft)
	})

	runEvo(t, "U6 a reserved tag on a resource whose code has no tags", func(t *testing.T) {
		without, err := sjson.Delete(evoDeclared, "Tags")
		require.NoError(t, err)
		e := newEvoEnvWith(t, evoOpts{declared: without})
		e.cloud.mu.Lock()
		e.cloud.hideReserved = true
		e.cloud.mu.Unlock()
		e.sync()
		v := e.versions()
		e.cloud.set("Tags", map[string]any{"aws:cloudformation:stack-name": "stack-1"})
		e.sync()
		assert.Equal(t, v, e.versions(), "not state: no version")
		soft, changes := e.simulate(without, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft)
		assert.False(t, changes)
	})

	runEvo(t, "U6 the cloud adds a reserved aws: tag", func(t *testing.T) {
		e := newEvoEnv(t, nil)
		e.cloud.mu.Lock()
		e.cloud.hideReserved = true
		e.cloud.mu.Unlock()
		e.sync()
		v := e.versions()
		e.cloud.set("Tags.aws:cloudformation:stack-name", "stack-1")
		e.sync()
		assert.Equal(t, v, e.versions(), "not state: no version")
		assert.Equal(t, 0, e.driftCount(), "not drift")
		soft, changes := e.simulate(evoDeclared, fakeaws.EvolvingSchemaV1)
		assert.Equal(t, accepted, soft, "no rejection of any kind")
		assert.False(t, changes)
		changedMode := strings.Replace(evoDeclared, `"Mode":"a"`, `"Mode":"b"`, 1)
		err, ok := e.apply(changedMode, fakeaws.EvolvingSchemaV1, true)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "b", gjsonGet(e.cloud.get(), "Mode"))
		assert.Equal(t, "stack-1", gjsonGet(e.cloud.get(), "Tags.aws:cloudformation:stack-name"),
			"a hard reconcile leaves a reserved tag")
		e.assertNotStored("stack-1")
		r := extracted(t, e, e.stack)
		assert.NotContains(t, string(r.Properties), "aws:cloudformation", "never extracted")
	})
}
