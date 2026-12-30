// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package patch

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/platform-engineering-labs/formae/internal/metastructure/resolver"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// PatchModeDesiredForWrite builds the document a patch-mode update sends to the
// plugin as DesiredProperties.
//
// The plugin contract (pkg/plugin/resource UpdateRequest) promises that
// DesiredProperties is the full desired document: PriorProperties with
// PatchDocument applied. In patch mode the declaration names only what the
// user wants changed, so the declared document alone is not that document, and
// a plugin writing it whole (Kubernetes server-side apply, most GCP and Azure
// resources, the test plugin) would remove everything the patch keeps.
//
// The result is the stored prior with the patch applied, which is what a
// plugin applying PatchDocument ends with. Every value envelope the
// declaration carries (secrets, set-once values, references, generator
// bindings) is then put back at its place, so the transforms that prepare
// desired properties for the plugin see the same envelopes they see today:
// the patch carries such values in plugin format, and an unchanged secret is
// suppressed from it. A value the declaration sets over a stored secret, plain
// or enveloped, is put back too; a stored secret nothing declares stays as the
// preserved placeholder.
//
// The stored prior is what the patch was derived against: a pre-update Read
// that finds any change rejects the update, and every re-derivation of the
// patch uses the same prior.
func PatchModeDesiredForWrite(declared, prior, patchDoc json.RawMessage, schema pkgmodel.Schema) (json.RawMessage, error) {
	var priorDoc any
	if len(prior) > 0 {
		if err := json.Unmarshal(prior, &priorDoc); err != nil {
			return nil, fmt.Errorf("patch-mode desired document: decode prior properties: %w", err)
		}
	}
	if priorDoc == nil {
		priorDoc = map[string]any{}
	}
	merged, err := ApplyJSONPatch(priorDoc, patchDoc)
	if err != nil {
		return nil, fmt.Errorf("patch-mode desired document: the patch does not apply to the prior properties: %w", err)
	}
	// Every stored digest left in the merged document is a secret the patch
	// keeps but formae cannot send. It becomes the preserved placeholder here,
	// at its stored place, rather than in the later freeze, which matches by
	// path against the prior and so misses a digest the overlay moved into a
	// declared collection envelope.
	merged = preserveStoredDigests(merged)

	if len(declared) > 0 {
		var declaredDoc any
		if err := json.Unmarshal(declared, &declaredDoc); err != nil {
			return nil, fmt.Errorf("patch-mode desired document: decode declared properties: %w", err)
		}
		merged = overlayDeclaredEnvelopes(declaredDoc, merged, "", schema)
	}

	out, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("patch-mode desired document: encode: %w", err)
	}
	return out, nil
}

// valueEnvelopeKeys mark a map as a formae value envelope rather than an object
// property of the resource.
var valueEnvelopeKeys = []string{"$value", "$ref", "$res", "$gen", "$visibility", "$strategy", "$hashed"}

func isValueEnvelope(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for _, k := range valueEnvelopeKeys {
		if _, has := m[k]; has {
			return true
		}
	}
	return false
}

func containsValueEnvelope(v any) bool {
	if isValueEnvelope(v) {
		return true
	}
	switch n := v.(type) {
	case map[string]any:
		for _, child := range n {
			if containsValueEnvelope(child) {
				return true
			}
		}
	case []any:
		for _, child := range n {
			if containsValueEnvelope(child) {
				return true
			}
		}
	}
	return false
}

func joinHintPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

// overlayDeclaredEnvelopes puts each value envelope of the declared node back
// into the merged node at the same place. It never adds, removes or reorders
// anything else: patch semantics decided the merged node already, and a
// declared envelope is a value the declaration sets, so it wins there.
func overlayDeclaredEnvelopes(declared, merged any, hintPath string, schema pkgmodel.Schema) any {
	if isValueEnvelope(declared) {
		return overlayDeclaredEnvelope(declared.(map[string]any), merged, hintPath, schema)
	}
	// A declared value over a stored secret is the value to write; an unset
	// one (null, "", an empty collection, as an unset nullable field renders)
	// declares nothing and keeps the placeholder.
	if isPreservedPlaceholder(merged) {
		if isUnsetValue(declared) {
			return merged
		}
		return declared
	}
	// A plain declared map or list over a stored envelope around a collection
	// declares the collection as a literal, as reconcile would send it: the
	// envelope goes, its value keeps the members the patch keeps.
	if env, ok := merged.(map[string]any); ok && isValueEnvelope(env) {
		inner := env["$value"]
		switch inner.(type) {
		case map[string]any, []any:
			return overlayDeclaredEnvelopes(declared, inner, hintPath, schema)
		}
		return merged
	}
	switch d := declared.(type) {
	case map[string]any:
		m, ok := merged.(map[string]any)
		if !ok {
			return merged
		}
		for k, dv := range d {
			if !overlayNeeded(dv, m[k]) {
				continue
			}
			if mv, has := m[k]; has {
				m[k] = overlayDeclaredEnvelopes(dv, mv, joinHintPath(hintPath, k), schema)
			} else {
				m[k] = dv
			}
		}
		return m
	case []any:
		m, ok := merged.([]any)
		if !ok {
			return merged
		}
		hint := schema.Hints[hintPath]
		switch hint.UpdateMethod {
		case pkgmodel.FieldUpdateMethodArray:
			for i, dv := range d {
				if i < len(m) && overlayNeeded(dv, m[i]) {
					m[i] = overlayDeclaredEnvelopes(dv, m[i], hintPath, schema)
				}
			}
		case pkgmodel.FieldUpdateMethodEntitySet:
			if hint.IndexField == "" {
				return m
			}
			for _, dv := range d {
				key, ok := entityKey(dv, hint.IndexField)
				if !ok {
					continue
				}
				for i, mv := range m {
					if mk, ok := entityKey(mv, hint.IndexField); ok && reflect.DeepEqual(mk, key) {
						if overlayNeeded(dv, mv) {
							m[i] = overlayDeclaredEnvelopes(dv, mv, hintPath, schema)
						}
						break
					}
				}
			}
		}
		// An unordered set has no identity to match a declared element by
		// once its envelopes are gone; such an element keeps the merged value,
		// which the opaque freeze turns into the preserved form when it is a
		// stored digest.
		return m
	}
	return merged
}

// overlayNeeded reports whether the declared node changes the merged node
// beyond the patch: an envelope of its own, a value over a stored secret (the
// patch omits an unchanged secret), or a plain value over a stored envelope,
// which declares a literal.
func overlayNeeded(declared, merged any) bool {
	return containsValueEnvelope(declared) || containsPreservedPlaceholder(merged) || containsValueEnvelope(merged)
}

// isUnsetValue reports whether a declared value is how an unset field renders.
func isUnsetValue(v any) bool {
	switch n := v.(type) {
	case nil:
		return true
	case string:
		return n == ""
	case map[string]any:
		return len(n) == 0
	case []any:
		return len(n) == 0
	}
	return false
}

// preservedPlaceholderKey marks the placeholder for a stored secret; it matches
// the sentinel the resource updater's opaque freeze writes.
const preservedPlaceholderKey = "$opaque"

func isPreservedPlaceholder(v any) bool {
	m, ok := v.(map[string]any)
	return ok && len(m) == 1 && m[preservedPlaceholderKey] == "preserved"
}

func containsPreservedPlaceholder(v any) bool {
	if isPreservedPlaceholder(v) {
		return true
	}
	switch n := v.(type) {
	case map[string]any:
		for _, child := range n {
			if containsPreservedPlaceholder(child) {
				return true
			}
		}
	case []any:
		for _, child := range n {
			if containsPreservedPlaceholder(child) {
				return true
			}
		}
	}
	return false
}

// preserveStoredDigests replaces every stored digest ($hashed envelope) with
// the preserved placeholder.
func preserveStoredDigests(v any) any {
	switch n := v.(type) {
	case map[string]any:
		if hashed, _ := n["$hashed"].(bool); hashed {
			return map[string]any{preservedPlaceholderKey: "preserved"}
		}
		for k, child := range n {
			n[k] = preserveStoredDigests(child)
		}
		return n
	case []any:
		for i, child := range n {
			n[i] = preserveStoredDigests(child)
		}
		return n
	}
	return v
}

// entityKey reads an entity's index field in plugin form, so a declared
// envelope key and a merged plain key compare equal.
func entityKey(entity any, indexField string) (any, bool) {
	m, ok := entity.(map[string]any)
	if !ok {
		return nil, false
	}
	// A member wrapped whole in a value envelope (a reference to an entity)
	// is keyed by its value.
	if isValueEnvelope(m) {
		inner, isMap := m["$value"].(map[string]any)
		if !isMap {
			return nil, false
		}
		m = inner
	}
	v, ok := m[indexField]
	if !ok {
		return nil, false
	}
	if env, isEnv := v.(map[string]any); isEnv && isValueEnvelope(env) {
		inner, has := env["$value"]
		if !has {
			return nil, false
		}
		return inner, true
	}
	return v, true
}

// ApplyJSONPatch applies an RFC 6902 document's add, replace and remove
// operations to doc in order. It is strict: a path into something missing, a
// list position the list does not have, or any other operation is an error.
func ApplyJSONPatch(doc any, patchDoc json.RawMessage) (any, error) {
	if len(patchDoc) == 0 || string(patchDoc) == "null" {
		return doc, nil
	}
	var ops []struct {
		Op    string          `json:"op"`
		Path  string          `json:"path"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(patchDoc, &ops); err != nil {
		return nil, fmt.Errorf("decode patch document: %w", err)
	}
	for _, op := range ops {
		if op.Path == "" || !strings.HasPrefix(op.Path, "/") {
			return nil, fmt.Errorf("%s: unsupported path %q", op.Op, op.Path)
		}
		var value any
		if op.Op == "add" || op.Op == "replace" {
			if len(op.Value) == 0 {
				return nil, fmt.Errorf("%s %s: missing value", op.Op, op.Path)
			}
			if err := json.Unmarshal(op.Value, &value); err != nil {
				return nil, fmt.Errorf("%s %s: decode value: %w", op.Op, op.Path, err)
			}
		}
		parts := strings.Split(op.Path[1:], "/")
		for i, p := range parts {
			parts[i] = strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~")
		}
		next, err := applyJSONPatchAt(doc, parts, op.Op, value)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", op.Op, op.Path, err)
		}
		doc = next
	}
	return doc, nil
}

func applyJSONPatchAt(node any, parts []string, op string, value any) (any, error) {
	key, last := parts[0], len(parts) == 1
	// The patch addresses plain values, while the stored prior may keep a map
	// or a list inside a value envelope (a reference or a set-once value).
	// Apply the op inside the envelope's value, keeping the envelope.
	if env, ok := node.(map[string]any); ok && isValueEnvelope(env) {
		inner, has := env["$value"]
		if !has {
			return nil, fmt.Errorf("cannot descend into a value envelope without a value at %q", key)
		}
		switch inner.(type) {
		case map[string]any, []any:
		default:
			return nil, fmt.Errorf("cannot descend into the value envelope at %q: its value is not a map or a list", key)
		}
		next, err := applyJSONPatchAt(inner, parts, op, value)
		if err != nil {
			return nil, err
		}
		out := make(map[string]any, len(env))
		for k, v := range env {
			out[k] = v
		}
		out["$value"] = next
		return out, nil
	}
	switch n := node.(type) {
	case map[string]any:
		if last {
			switch op {
			case "add":
				n[key] = value
			case "replace":
				if _, has := n[key]; !has {
					return nil, fmt.Errorf("replace of missing key %q", key)
				}
				n[key] = value
			case "remove":
				if _, has := n[key]; !has {
					return nil, fmt.Errorf("remove of missing key %q", key)
				}
				out := make(map[string]any, len(n)-1)
				for k, v := range n {
					if k != key {
						out[k] = v
					}
				}
				return out, nil
			default:
				return nil, fmt.Errorf("unsupported operation %q", op)
			}
			return n, nil
		}
		child, has := n[key]
		if !has {
			return nil, fmt.Errorf("missing key %q", key)
		}
		next, err := applyJSONPatchAt(child, parts[1:], op, value)
		if err != nil {
			return nil, err
		}
		n[key] = next
		return n, nil
	case []any:
		if key == "-" && last && op == "add" {
			return append(n, value), nil
		}
		i, err := strconv.Atoi(key)
		if err != nil || i < 0 || i > len(n) || (i == len(n) && (!last || op != "add")) {
			return nil, fmt.Errorf("position %s is not valid for a list of length %d", key, len(n))
		}
		if last {
			switch op {
			case "add":
				n = append(n, nil)
				copy(n[i+1:], n[i:])
				n[i] = value
			case "replace":
				n[i] = value
			case "remove":
				n = append(n[:i:i], n[i+1:]...)
			default:
				return nil, fmt.Errorf("unsupported operation %q", op)
			}
			return n, nil
		}
		next, err := applyJSONPatchAt(n[i], parts[1:], op, value)
		if err != nil {
			return nil, err
		}
		n[i] = next
		return n, nil
	}
	return nil, fmt.Errorf("cannot descend into %T at %q", node, key)
}

// overlayDeclaredEnvelope puts a declared envelope back. An envelope around a
// single value carries the declared value whole. An envelope around a map or a
// list (a reference to a collection, a set-once collection) names only what
// the declaration sets, so it carries the merged collection instead, with the
// declaration's own envelopes put back inside it: the undeclared members the
// patch keeps are not dropped.
func overlayDeclaredEnvelope(declared map[string]any, merged any, hintPath string, schema pkgmodel.Schema) any {
	inner, has := declared["$value"]
	if !has {
		return declared
	}
	switch inner.(type) {
	case map[string]any, []any:
	default:
		return declared
	}
	mergedInner := merged
	if env, ok := merged.(map[string]any); ok && isValueEnvelope(env) {
		mergedInner = env["$value"]
	}
	switch mergedInner.(type) {
	case map[string]any, []any:
	default:
		// The merged value is no collection (a stored digest, for instance):
		// nothing to keep beside the declaration.
		return declared
	}
	out := make(map[string]any, len(declared))
	for k, v := range declared {
		out[k] = v
	}
	// The plugin conversion unwraps only this outer envelope, so stored
	// envelopes inside the merged collection go in as their plain values.
	plain, err := pluginFormStoredValues(mergedInner)
	if err != nil {
		// Unconvertible stored content: send the declaration as declared, the
		// document the plugin received before patch mode merged the prior.
		return declared
	}
	out["$value"] = overlayDeclaredEnvelopes(inner, plain, hintPath, schema)
	return out
}

// pluginFormStoredValues converts the stored values inside a merged
// collection to plugin form with the resolver's own conversion, which
// assembles every stored shape (value envelopes, embedded templates). Stored
// digests are already the preserved placeholder.
func pluginFormStoredValues(v any) (any, error) {
	wrapped, err := json.Marshal(map[string]any{"v": v})
	if err != nil {
		return nil, err
	}
	converted, err := resolver.ConvertToPluginFormat(wrapped)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(converted, &out); err != nil {
		return nil, err
	}
	return out["v"], nil
}
