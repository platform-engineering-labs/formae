// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package fakeaws

import (
	"slices"
	"strings"
	"sync/atomic"

	"github.com/platform-engineering-labs/formae/pkg/model"
)

// EvolvingResourceType models a resource whose provider API and plugin schema
// change over time. Tests use it to simulate a cloud provider adding fields the
// schema does not know, and plugin upgrades or downgrades that make fields
// known or unknown, without waiting for a real provider to change.
const EvolvingResourceType = "FakeAWS::Evolving::Resource"

// Schema versions served for EvolvingResourceType. The plugin coordinator asks
// the test plugin for its schema on every lookup, so switching the version in
// the middle of a test behaves like a plugin upgrade the agent picked up.
const (
	// EvolvingSchemaV1 is the baseline schema.
	EvolvingSchemaV1 int32 = 1
	// EvolvingSchemaV2Added adds a top-level field "Extra", a nested field
	// "Config.Extra", a field "Rules.Extra" inside set-list elements and a typed
	// object "Limits" {Max} (unknown to known).
	EvolvingSchemaV2Added int32 = 2
	// EvolvingSchemaV3Removed drops the top-level field "Mode" and the nested
	// field "Config.Size" (known to unknown).
	EvolvingSchemaV3Removed int32 = 3
	// EvolvingSchemaV4Secret is V2Added with "Extra" marked as the resource's
	// secret value (Opaque): a field that becomes known and secret at once.
	EvolvingSchemaV4Secret int32 = 4
	// EvolvingSchemaV5Reshaped changes the children of the typed object
	// "Config": "Config.Size" is dropped and "Config.Fresh" added, so the stored
	// and the current schema share only "Config.Mode" below "Config".
	EvolvingSchemaV5Reshaped int32 = 5
	// EvolvingSchemaV6Default is V2Added with "Extra" marked as filled by the
	// provider (HasProviderDefault).
	EvolvingSchemaV6Default int32 = 6
	// EvolvingSchemaV7LeafMap is V1 as a package published by today's schema
	// extractor: the typed map "Routes" is a leaf, without "Routes.*" paths.
	EvolvingSchemaV7LeafMap int32 = 7
)

var (
	evolvingSchemaVersion atomic.Int32
	evolvingDiscoverable  atomic.Bool
)

func init() {
	evolvingSchemaVersion.Store(EvolvingSchemaV1)
}

// SetEvolvingSchemaVersion switches the schema the plugin serves for
// EvolvingResourceType. Callers restore EvolvingSchemaV1 when done.
func SetEvolvingSchemaVersion(v int32) { evolvingSchemaVersion.Store(v) }

// SetEvolvingDiscoverable makes EvolvingResourceType discoverable. It is read
// when the plugin registers, so set it before the agent starts and restore
// false when done; other tests rely on the type not being listed.
func SetEvolvingDiscoverable(d bool) { evolvingDiscoverable.Store(d) }

// EvolvingSchema returns the schema for the given version, as the Pkl schema
// extractor would produce it: Fields holds top-level names and dotted paths for
// every field of a typed nested object (also for elements of typed lists).
//
// Layout (v1):
//   - Name: createOnly scalar
//   - Zone: optional createOnly scalar
//   - Mode: scalar
//   - Config: typed object {Mode, Size}
//   - Rules: typed list, set semantics {Id, Action}
//   - Steps: typed list, ordered array {Name}
//   - Members: typed list, keyed by Key {Key, Value}
//   - Spec: typed object, replaced as a whole (Atomic) {A}
//   - Tags: free-form map (no sub-fields known)
//   - Policy: free-form document (no sub-fields known)
//   - Node: self-referencing typed object {Name, Child: Node}. The extractor
//     stops at the recursion, so "Node.Child.Name" is known to Pkl but absent
//     from Fields.
//   - Grants: typed list, set semantics, co-owned with other writers {Id, Level}
//   - Routes: Mapping<String, Route{Target}>. Map values are written with the
//     path segment "*" ("Routes.*.Target"), the representation the extractor
//     fix must produce; today's extractor emits only "Routes".
func EvolvingSchema(version int32) model.Schema {
	fields := []string{
		"Name",
		"Zone",
		"Mode",
		"Config", "Config.Mode", "Config.Size",
		"Rules", "Rules.Id", "Rules.Action",
		"Steps", "Steps.Name",
		"Members", "Members.Key", "Members.Value",
		"Spec", "Spec.A",
		"Tags",
		"Policy",
		"Node", "Node.Name", "Node.Child",
		"Routes", "Routes.*", "Routes.*.Target",
		"Grants", "Grants.Id", "Grants.Level",
	}
	hints := map[string]model.FieldHint{
		"Name":    {CreateOnly: true},
		"Zone":    {CreateOnly: true},
		"Steps":   {UpdateMethod: model.FieldUpdateMethodArray},
		"Members": {UpdateMethod: model.FieldUpdateMethodEntitySet, IndexField: "Key"},
		"Spec":    {UpdateMethod: model.FieldUpdateMethodAtomic},
		"Grants":  {UpdateMethod: model.FieldUpdateMethodSet, CoOwned: &model.CoOwnership{}},
	}
	switch version {
	case EvolvingSchemaV2Added:
		fields = append(fields, "Extra", "Config.Extra", "Rules.Extra", "Limits", "Limits.Max")
	case EvolvingSchemaV3Removed:
		fields = slices.DeleteFunc(fields, func(f string) bool { return f == "Mode" || f == "Config.Size" })
	case EvolvingSchemaV4Secret:
		fields = append(fields, "Extra", "Config.Extra", "Rules.Extra", "Limits", "Limits.Max")
		hints["Extra"] = model.FieldHint{Opaque: true}
	case EvolvingSchemaV6Default:
		fields = append(fields, "Extra", "Config.Extra", "Rules.Extra", "Limits", "Limits.Max")
		hints["Extra"] = model.FieldHint{HasProviderDefault: true}
	case EvolvingSchemaV7LeafMap:
		fields = slices.DeleteFunc(fields, func(f string) bool { return strings.HasPrefix(f, "Routes.") })
	case EvolvingSchemaV5Reshaped:
		fields = slices.DeleteFunc(fields, func(f string) bool { return f == "Config.Size" })
		fields = append(fields, "Config.Fresh")
	}
	return model.Schema{
		Identifier: "Name",
		Fields:     fields,
		Hints:      hints,
	}
}

// CurrentEvolvingSchemaVersion is the schema version the plugin serves now.
func CurrentEvolvingSchemaVersion() int32 { return evolvingSchemaVersion.Load() }

func currentEvolvingSchema() model.Schema {
	return EvolvingSchema(evolvingSchemaVersion.Load())
}
