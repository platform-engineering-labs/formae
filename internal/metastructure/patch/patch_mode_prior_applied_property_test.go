// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package patch

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"

	"github.com/platform-engineering-labs/formae/internal/metastructure/resolver"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// Simulation for the planned patch-mode fix: the document sent to a plugin
// as DesiredProperties becomes the prior properties with the planned patch
// applied. This property test generates random prior and declared documents,
// runs the agent's real patch generator in patch mode, applies the patch to the
// prior document and checks that the result keeps patch semantics: undeclared
// fields and members stay, declared values win, keyed members are upserted,
// sets and maps are merged, ordered lists become the declared list, and an
// empty set or map declaration removes nothing.

func simSchema() pkgmodel.Schema {
	return pkgmodel.Schema{
		Identifier: "Name",
		Fields:     []string{"Name", "Scalar", "Obj", "Obj.A", "Obj.B", "Labels", "Members", "Members.Key", "Members.Value", "Set", "Steps"},
		Hints: map[string]pkgmodel.FieldHint{
			"Members": {UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet, IndexField: "Key"},
			"Steps":   {UpdateMethod: pkgmodel.FieldUpdateMethodArray},
		},
	}
}

func genSubset(t *rapid.T, label string, universe []string) []string {
	var out []string
	for _, v := range universe {
		if rapid.Bool().Draw(t, label+"-"+v) {
			out = append(out, v)
		}
	}
	return out
}

func genDoc(t *rapid.T, label string, optional bool) map[string]any {
	doc := map[string]any{"Name": "n"}
	present := func(field string) bool {
		return !optional || rapid.IntRange(0, 9).Draw(t, label+"-has-"+field) < 4
	}
	if present("Scalar") {
		doc["Scalar"] = rapid.SampledFrom([]string{"a", "b", "c"}).Draw(t, label+"-scalar")
	}
	if present("Obj") {
		obj := map[string]any{}
		for _, k := range genSubset(t, label+"-obj", []string{"A", "B"}) {
			obj[k] = rapid.SampledFrom([]string{"x", "y"}).Draw(t, label+"-obj-"+k)
		}
		doc["Obj"] = obj
	}
	if present("Labels") {
		labels := map[string]any{}
		for _, k := range genSubset(t, label+"-labels", []string{"l1", "l2", "l3"}) {
			labels[k] = rapid.SampledFrom([]string{"x", "y"}).Draw(t, label+"-label-"+k)
		}
		doc["Labels"] = labels
	}
	if present("Members") {
		members := []any{}
		for _, k := range genSubset(t, label+"-members", []string{"m1", "m2", "m3"}) {
			members = append(members, map[string]any{"Key": k, "Value": rapid.SampledFrom([]string{"x", "y"}).Draw(t, label+"-member-"+k)})
		}
		doc["Members"] = members
	}
	if present("Set") {
		set := []any{}
		for _, v := range genSubset(t, label+"-set", []string{"s1", "s2", "s3"}) {
			set = append(set, v)
		}
		doc["Set"] = set
	}
	if !simWithoutSteps && present("Steps") {
		steps := []any{}
		for _, v := range genSubset(t, label+"-steps", []string{"p1", "p2", "p3"}) {
			steps = append(steps, v)
		}
		doc["Steps"] = steps
	}
	return doc
}

// applyOps applies an RFC 6902 document's add/replace/remove operations.
func applyOps(doc any, patchDoc json.RawMessage) (any, error) {
	if len(patchDoc) == 0 || string(patchDoc) == "null" {
		return doc, nil
	}
	var ops []map[string]any
	if err := json.Unmarshal(patchDoc, &ops); err != nil {
		return nil, err
	}
	for _, op := range ops {
		path, _ := op["path"].(string)
		var parts []string
		for _, p := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
			parts = append(parts, strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~"))
		}
		var err error
		doc, err = applyAt(doc, parts, op["op"].(string), op["value"])
		if err != nil {
			return nil, fmt.Errorf("%v at %s: %w", op["op"], path, err)
		}
	}
	return doc, nil
}

func applyAt(node any, parts []string, op string, value any) (any, error) {
	key := parts[0]
	last := len(parts) == 1
	switch n := node.(type) {
	case map[string]any:
		if last {
			switch op {
			case "add", "replace":
				n[key] = value
			case "remove":
				delete(n, key)
			default:
				return nil, fmt.Errorf("unsupported op %s", op)
			}
			return n, nil
		}
		child, ok := n[key]
		if !ok {
			return nil, fmt.Errorf("missing %s", key)
		}
		next, err := applyAt(child, parts[1:], op, value)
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
		if err != nil || i < 0 || i > len(n) {
			return nil, fmt.Errorf("bad index %s", key)
		}
		if last {
			switch op {
			case "add":
				n = append(n, nil)
				copy(n[i+1:], n[i:])
				n[i] = value
			case "replace":
				if i == len(n) {
					return nil, fmt.Errorf("replace past end")
				}
				n[i] = value
			case "remove":
				if i == len(n) {
					return nil, fmt.Errorf("remove past end")
				}
				n = append(n[:i], n[i+1:]...)
			}
			return n, nil
		}
		if i == len(n) {
			return nil, fmt.Errorf("descend past end")
		}
		next, err := applyAt(n[i], parts[1:], op, value)
		if err != nil {
			return nil, err
		}
		n[i] = next
		return n, nil
	}
	return nil, fmt.Errorf("cannot descend into %T", node)
}

func deepCopy(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func stringSet(v any) map[string]bool {
	out := map[string]bool{}
	list, _ := v.([]any)
	for _, e := range list {
		out[fmt.Sprint(e)] = true
	}
	return out
}

func membersByKey(v any) map[string]any {
	out := map[string]any{}
	list, _ := v.([]any)
	for _, e := range list {
		m := e.(map[string]any)
		out[m["Key"].(string)] = m["Value"]
	}
	return out
}

var simCases, simDiffers atomic.Int64

// simWithoutSteps leaves ordered lists out, to check the other shapes past the
// ordered-list finding.
var simWithoutSteps bool

func TestPatchModePriorWithPatchApplied_KeepsPatchSemantics(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		prior := genDoc(t, "prior", false)
		declared := genDoc(t, "declared", true)
		priorJSON, _ := json.Marshal(prior)
		declaredJSON, _ := json.Marshal(declared)

		patchDoc, createOnly, _, err := GeneratePatch(priorJSON, declaredJSON, priorJSON, declaredJSON,
			resolver.NewResolvableProperties(), simSchema(), nil, pkgmodel.FormaApplyModePatch)
		if err != nil {
			t.Fatalf("GeneratePatch: %v", err)
		}
		if len(createOnly) > 0 && string(createOnly) != "[]" && string(createOnly) != "null" {
			t.Fatalf("unexpected create-only patch %s", createOnly)
		}
		applied, err := applyOps(deepCopy(prior), patchDoc)
		if err != nil {
			t.Fatalf("the patch does not apply to the prior document: %v\nprior %s\ndeclared %s\npatch %s", err, priorJSON, declaredJSON, patchDoc)
		}
		result := applied.(map[string]any)
		appliedJSON, _ := json.Marshal(result)
		fail := func(format string, args ...any) {
			t.Fatalf(format+"\nprior    %s\ndeclared %s\npatch    %s\nresult   %s", append(args, priorJSON, declaredJSON, patchDoc, appliedJSON)...)
		}

		simCases.Add(1)
		var dj, rj any
		_ = json.Unmarshal(declaredJSON, &dj)
		_ = json.Unmarshal(appliedJSON, &rj)
		if !reflect.DeepEqual(dj, rj) {
			simDiffers.Add(1)
		}

		for _, field := range []string{"Scalar", "Obj", "Labels", "Members", "Set", "Steps"} {
			dv, declaredHas := declared[field]
			pv, priorHas := prior[field]
			rv, resultHas := result[field]
			if !declaredHas {
				if priorHas != resultHas || (priorHas && !reflect.DeepEqual(deepCopy(pv), rv)) {
					fail("undeclared field %s changed: prior %v result %v", field, pv, rv)
				}
				continue
			}
			switch field {
			case "Scalar":
				if !reflect.DeepEqual(dv, rv) {
					fail("declared scalar not applied")
				}
			case "Obj", "Labels":
				rm, _ := rv.(map[string]any)
				for k, v := range dv.(map[string]any) {
					if !reflect.DeepEqual(v, rm[k]) {
						fail("%s: declared key %s not applied", field, k)
					}
				}
				if pm, ok := pv.(map[string]any); ok {
					for k := range pm {
						if _, declaredKey := dv.(map[string]any)[k]; !declaredKey {
							if _, kept := rm[k]; !kept {
								fail("%s: undeclared key %s removed", field, k)
							}
						}
					}
				}
			case "Members":
				rm := membersByKey(rv)
				for k, v := range membersByKey(dv) {
					if !reflect.DeepEqual(v, rm[k]) {
						fail("Members: declared member %s not upserted", k)
					}
				}
				for k := range membersByKey(pv) {
					if _, declaredKey := membersByKey(dv)[k]; !declaredKey {
						if _, kept := rm[k]; !kept {
							fail("Members: undeclared member %s removed", k)
						}
					}
				}
			case "Set":
				rs := stringSet(rv)
				for v := range stringSet(dv) {
					if !rs[v] {
						fail("Set: declared member %s missing", v)
					}
				}
				for v := range stringSet(pv) {
					if !rs[v] {
						fail("Set: undeclared member %s removed", v)
					}
				}
			case "Steps":
				// Ordered list: patch replaces it with the declared list, an
				// empty one included.
				want := dv.([]any)
				if len(want) == 0 && !priorHas {
					break // nothing to clear
				}
				if fmt.Sprint(want) != fmt.Sprint(rv) {
					fail("Steps: want %v, got %v", want, rv)
				}
			}
		}
	})
	t.Logf("cases: %d; cases where the declared-only document differs from prior+patch (a whole-document plugin would write the wrong state today): %d",
		simCases.Load(), simDiffers.Load())
}

func TestPatchModePriorWithPatchApplied_WithoutOrderedLists(t *testing.T) {
	simWithoutSteps = true
	defer func() { simWithoutSteps = false }()
	simCases.Store(0)
	simDiffers.Store(0)
	TestPatchModePriorWithPatchApplied_KeepsPatchSemantics(t)
}
