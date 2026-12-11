// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package resource_update

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
	"pgregory.net/rapid"

	"github.com/platform-engineering-labs/formae/internal/metastructure/patch"
	"github.com/platform-engineering-labs/formae/internal/metastructure/resolver"
	"github.com/platform-engineering-labs/formae/internal/metastructure/transformations"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

// Simulation of the planned patch-mode fix through the real pipeline. For a
// random stored prior state (secrets hashed by the persistence transformer,
// set-once values, $ref envelopes, co-owned members including ones formae does
// not own, a nested keyed list) and a random patch declaration, it plans the
// update with the real planner, then builds the candidate DesiredProperties:
// the stored prior with the planned patch applied, passed through the same
// plugin-facing transforms update() runs today. The candidate is compared with
// what a plugin applying the patch document to the live cloud ends with.

const simKsuid = "2Zsimulatedksuid00000000000"

func simFixSchema() pkgmodel.Schema {
	return pkgmodel.Schema{
		Identifier: "Name",
		Fields: []string{"Name", "Plain", "Secret", "Once", "Ref", "Labels", "Members", "Members.Key", "Members.Value",
			"Grants", "Net", "Net.Rules", "Net.Rules.Id", "Net.Rules.Val", "Net.Key", "Steps", "Steps.Name", "Steps.Port"},
		Hints: map[string]pkgmodel.FieldHint{
			"Secret":    {Opaque: true},
			"Members":   {UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet, IndexField: "Key"},
			"Grants":    {UpdateMethod: pkgmodel.FieldUpdateMethodSet, CoOwned: &pkgmodel.CoOwnership{}},
			"Net.Rules": {UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet, IndexField: "Id"},
			"Net.Key":   {Opaque: true},
			"Steps":     {UpdateMethod: pkgmodel.FieldUpdateMethodArray},
		},
	}
}

type simDocs struct {
	envelope map[string]any // forma form: opaque/setOnce/$ref envelopes with plaintext values
	live     map[string]any // what the provider holds: plain values, foreign co-owned members included
	owned    []string       // co-owned members formae declared
}

func pick(t *rapid.T, label string, values ...string) string {
	return rapid.SampledFrom(values).Draw(t, label)
}

func subset(t *rapid.T, label string, universe ...string) []string {
	var out []string
	for _, v := range universe {
		if rapid.Bool().Draw(t, label+"-"+v) {
			out = append(out, v)
		}
	}
	return out
}

func simGenerate(t *rapid.T, label string, declared bool) simDocs {
	env := map[string]any{"Name": "n"}
	live := map[string]any{"Name": "n"}
	has := func(f string) bool { return !declared || rapid.IntRange(0, 9).Draw(t, label+"-has-"+f) < 4 }
	var owned []string
	if has("Plain") {
		v := pick(t, label+"-plain", "a", "b")
		env["Plain"], live["Plain"] = v, v
	}
	if has("Secret") {
		v := pick(t, label+"-secret", "pw1", "pw2", "pw3")
		env["Secret"] = map[string]any{"$visibility": "Opaque", "$value": v}
		live["Secret"] = v
	}
	if has("Once") {
		v := pick(t, label+"-once", "o1", "o2")
		env["Once"] = map[string]any{"$strategy": "SetOnce", "$value": v}
		live["Once"] = v
	}
	if has("Ref") {
		v := pick(t, label+"-ref", "arn1", "arn2")
		env["Ref"] = map[string]any{"$ref": "formae://" + simKsuid + "#/Arn", "$value": v}
		live["Ref"] = v
	}
	if has("Labels") {
		m := map[string]any{}
		for _, k := range subset(t, label+"-labels", "l1", "l2", "l3") {
			m[k] = pick(t, label+"-label-"+k, "x", "y")
		}
		env["Labels"], live["Labels"] = m, deepCopyAny(m)
	}
	if has("Members") {
		var list []any
		for _, k := range subset(t, label+"-members", "m1", "m2", "m3") {
			list = append(list, map[string]any{"Key": k, "Value": pick(t, label+"-member-"+k, "x", "y")})
		}
		if list == nil {
			list = []any{}
		}
		env["Members"], live["Members"] = list, deepCopyAny(list)
	}
	if has("Grants") {
		mine := subset(t, label+"-grants", "g1", "g2", "g3")
		owned = mine
		var envList, liveList []any
		for _, g := range mine {
			envList = append(envList, g)
			liveList = append(liveList, g)
		}
		if !declared {
			// Members another writer added; formae never owned them.
			for _, g := range subset(t, label+"-foreign", "f1", "f2") {
				liveList = append(liveList, g)
			}
		}
		if envList == nil {
			envList = []any{}
		}
		if liveList == nil {
			liveList = []any{}
		}
		if !declared {
			// A stored row reflects what the provider reports, foreign members included.
			envList = liveList
		}
		env["Grants"], live["Grants"] = envList, liveList
	}
	if has("Net") {
		var rules []any
		for _, id := range subset(t, label+"-rules", "r1", "r2") {
			rules = append(rules, map[string]any{"Id": id, "Val": pick(t, label+"-rule-"+id, "p", "q")})
		}
		if rules == nil {
			rules = []any{}
		}
		envNet := map[string]any{"Rules": rules}
		liveNet := map[string]any{"Rules": deepCopyAny(rules)}
		if rapid.Bool().Draw(t, label+"-netkey") {
			k := pick(t, label+"-netkey-v", "nk1", "nk2")
			envNet["Key"] = map[string]any{"$visibility": "Opaque", "$value": k}
			liveNet["Key"] = k
		}
		env["Net"], live["Net"] = envNet, liveNet
	}
	if has("Steps") {
		var steps []any
		for i := 0; i < rapid.IntRange(0, 3).Draw(t, label+"-steps-n"); i++ {
			steps = append(steps, map[string]any{"Name": pick(t, label+"-step-name-"+strconv.Itoa(i), "s1", "s2"), "Port": pick(t, label+"-step-port-"+strconv.Itoa(i), "80", "443")})
		}
		if steps == nil {
			steps = []any{}
		}
		env["Steps"], live["Steps"] = steps, deepCopyAny(steps)
	}
	return simDocs{envelope: env, live: live, owned: owned}
}

func deepCopyAny(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// applyOpsSim applies an RFC 6902 document's add/replace/remove operations.
func applyOpsSim(doc any, patchDoc json.RawMessage) (any, error) {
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
		if doc, err = applyAtSim(doc, parts, op["op"].(string), op["value"]); err != nil {
			return nil, fmt.Errorf("%v at %s: %w", op["op"], path, err)
		}
	}
	return doc, nil
}

func applyAtSim(node any, parts []string, op string, value any) (any, error) {
	key, last := parts[0], len(parts) == 1
	switch n := node.(type) {
	case map[string]any:
		if last {
			switch op {
			case "add", "replace":
				n[key] = value
			case "remove":
				return withoutKey(n, key), nil
			}
			return n, nil
		}
		child, ok := n[key]
		if !ok {
			return nil, fmt.Errorf("missing %s", key)
		}
		next, err := applyAtSim(child, parts[1:], op, value)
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
		if err != nil || i < 0 || i > len(n) || (i == len(n) && !(last && op == "add")) {
			return nil, fmt.Errorf("bad index %s for length %d", key, len(n))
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
				n = append(n[:i], n[i+1:]...)
			}
			return n, nil
		}
		next, err := applyAtSim(n[i], parts[1:], op, value)
		if err != nil {
			return nil, err
		}
		n[i] = next
		return n, nil
	}
	return nil, fmt.Errorf("cannot descend into %T", node)
}

// toPlugin runs the plugin-facing transforms update() applies to the desired
// document, in the same order.
func toPlugin(ru ResourceUpdate, desired json.RawMessage) (json.RawMessage, error) {
	props, err := patch.ProjectDesiredForWrite(desired, ru.PriorState.Properties, ru.PriorState.OwnedMembers, ru.DesiredState.Schema)
	if err != nil {
		return nil, fmt.Errorf("project: %w", err)
	}
	if props, err = FreezeUnrecoverableOpaqueValues(ru.PriorState.Properties, props, ru.PriorState.Schema, ru.DesiredState.Schema, ru.DesiredState.Type); err != nil {
		return nil, fmt.Errorf("freeze opaque: %w", err)
	}
	if props, err = FreezeStableGeneratorBindings(props, ru.ProvenanceRecords); err != nil {
		return nil, fmt.Errorf("freeze generator: %w", err)
	}
	if props, err = freezeSetOnceRefsForPlugin(props, ru.frozenSetOnceRefs()); err != nil {
		return nil, fmt.Errorf("freeze set-once: %w", err)
	}
	res := ru.DesiredState
	res.Properties = props
	converted, err := convertResourceForPlugin(res)
	if err != nil {
		return nil, fmt.Errorf("convert: %w", err)
	}
	return converted.Properties, nil
}

// dropEmpty removes empty lists and objects below the top level: the plugin
// conversion already treats an empty collection like an absent one, today as
// well, so the two are equivalent here.
func dropEmpty(v any) any {
	switch n := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range n {
			val = dropEmpty(val)
			if val == nil {
				continue
			}
			if l, ok := val.([]any); ok && len(l) == 0 {
				continue
			}
			if m, ok := val.(map[string]any); ok && len(m) == 0 {
				continue
			}
			out[k] = val
		}
		return out
	case []any:
		out := make([]any, len(n))
		for i, e := range n {
			out[i] = dropEmpty(e)
		}
		return out
	}
	return v
}

// canonicalSim sorts unordered collections so documents compare by content.
func canonicalSim(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := map[string]any{}
	for k, val := range m {
		out[k] = val
	}
	sortBy := func(list any, key string) any {
		l, ok := list.([]any)
		if !ok {
			return list
		}
		c := append([]any(nil), l...)
		sort.Slice(c, func(i, j int) bool {
			if key == "" {
				return fmt.Sprint(c[i]) < fmt.Sprint(c[j])
			}
			return fmt.Sprint(c[i].(map[string]any)[key]) < fmt.Sprint(c[j].(map[string]any)[key])
		})
		return c
	}
	if l, ok := out["Members"]; ok {
		out["Members"] = sortBy(l, "Key")
	}
	if l, ok := out["Grants"]; ok {
		out["Grants"] = sortBy(l, "")
	}
	if net, ok := out["Net"].(map[string]any); ok {
		n := map[string]any{}
		for k, v := range net {
			n[k] = v
		}
		if l, ok := n["Rules"]; ok {
			n["Rules"] = sortBy(l, "Id")
		}
		out["Net"] = n
	}
	return out
}

var digestPattern = regexp.MustCompile(`[0-9a-f]{64}`)

var fixCases, fixPlanned, fixTodayWrong atomic.Int64

func TestPatchModeFixSimulation_RealPipeline(t *testing.T) {
	fixCases.Store(0)
	fixPlanned.Store(0)
	fixTodayWrong.Store(0)
	rapid.Check(t, func(t *rapid.T) {
		fixCases.Add(1)
		schema := simFixSchema()
		prior := simGenerate(t, "prior", false)
		declared := simGenerate(t, "declared", true)

		plain := pkgmodel.Resource{Label: "sim", Type: "Sim::Patch::Resource", Stack: "s", Target: "t", Schema: schema,
			Properties: mustJSON(prior.envelope)}
		storedRes, _, err := transformations.NewPersistValueTransformer().ApplyToResource(&plain)
		if err != nil {
			t.Fatalf("persist transform: %v", err)
		}
		existing := *storedRes
		existing.NativeID = "native-sim"
		existing.Ksuid = "2Zsimexisting0000000000000"
		existing.Managed = true
		if len(prior.owned) > 0 {
			existing.OwnedMembers = pkgmodel.OwnedMembers{"Grants": {Rule: pkgmodel.IdentityRule(schema.Hints["Grants"]), Members: sorted(prior.owned)}}
		}
		desired := pkgmodel.Resource{Label: "sim", Type: existing.Type, Stack: "s", Target: "t", Schema: schema,
			Properties: mustJSON(declared.envelope), Managed: true}
		target := pkgmodel.Target{Label: "t", Namespace: "Sim", Config: json.RawMessage(`{}`)}

		updates, err := NewResourceUpdateForExisting(resolver.ResolvableProperties{}, nil, existing, desired,
			target, target, pkgmodel.FormaApplyModePatch, FormaCommandSourceUser, false, false)
		if err != nil {
			t.Skipf("planner refused the declaration: %v", err)
		}
		if len(updates) != 1 || updates[0].Operation != OperationUpdate || updates[0].RecordOnly {
			t.Skip("no provider update planned")
		}
		ru := updates[0]
		fixPlanned.Add(1)
		ctx := fmt.Sprintf("\nstored prior %s\ndeclared     %s\nlive         %s\npatch        %s",
			existing.Properties, desired.Properties, mustJSON(prior.live), ru.DesiredState.PatchDocument)

		// What a plugin applying the patch document to the live cloud ends with.
		truthAny, err := applyOpsSim(deepCopyAny(prior.live), ru.DesiredState.PatchDocument)
		if err != nil {
			t.Fatalf("the patch does not apply to the live document: %v%s", err, ctx)
		}
		truth := truthAny.(map[string]any)

		// The fix as update() runs it: the production patch-mode document, then
		// update()'s transforms.
		mergedJSON, err := patch.PatchModeDesiredForWrite(ru.DesiredState.Properties, ru.PriorState.Properties,
			ru.DesiredState.PatchDocument, ru.DesiredState.Schema)
		if err != nil {
			t.Fatalf("the patch-mode document cannot be built: %v%s", err, ctx)
		}
		candidateJSON, err := toPlugin(ru, mergedJSON)
		if err != nil {
			t.Fatalf("candidate transforms failed: %v%s", err, ctx)
		}
		todayJSON, err := toPlugin(ru, ru.DesiredState.Properties)
		if err != nil {
			t.Fatalf("today's transforms failed: %v%s", err, ctx)
		}
		ctx += fmt.Sprintf("\ntruth        %s\ncandidate    %s\ntoday        %s", mustJSON(truth), candidateJSON, todayJSON)

		if strings.Contains(string(candidateJSON), "$hashed") || digestPattern.Match(candidateJSON) {
			t.Fatalf("a stored secret digest would reach the plugin%s", ctx)
		}
		var candidate map[string]any
		if err := json.Unmarshal(candidateJSON, &candidate); err != nil {
			t.Fatalf("candidate is not an object: %v%s", err, ctx)
		}

		for _, field := range []string{"Plain", "Once", "Ref", "Labels", "Members", "Grants", "Steps"} {
			tv, tHas := truth[field]
			cv, cHas := candidate[field]
			if !reflect.DeepEqual(dropEmpty(canonicalSim(withField(field, tHas, tv))), dropEmpty(canonicalSim(withField(field, cHas, cv)))) {
				t.Fatalf("field %s: candidate differs from the patch-applying plugin's result%s", field, ctx)
			}
		}
		// Net's keyed rules match the patch-applying plugin; its nested secret is
		// checked with the other secrets below.
		truthRules := gjson.Get(string(mustJSON(truth)), "Net.Rules").Raw
		candidateRules := gjson.GetBytes(candidateJSON, "Net.Rules").Raw
		var tr, cr any
		_ = json.Unmarshal([]byte(orEmpty(truthRules)), &tr)
		_ = json.Unmarshal([]byte(orEmpty(candidateRules)), &cr)
		if !reflect.DeepEqual(dropEmpty(canonicalSim(map[string]any{"Net": map[string]any{"Rules": tr}})),
			dropEmpty(canonicalSim(map[string]any{"Net": map[string]any{"Rules": cr}}))) {
			t.Fatalf("Net.Rules: candidate differs from the patch-applying plugin's result%s", ctx)
		}

		// Secrets: a declared one carries the declared plaintext; an undeclared one
		// stays present in the preserved-but-unusable form, never a digest.
		checkSecret := func(path string, priorValue, declaredValue gjson.Result) {
			if !priorValue.Exists() && !declaredValue.Exists() {
				return
			}
			sv := gjson.GetBytes(candidateJSON, path)
			if !sv.Exists() {
				t.Fatalf("secret %s missing from the candidate: a whole-document plugin would delete it%s", path, ctx)
			}
			if declaredValue.Exists() {
				if sv.String() != declaredValue.String() {
					t.Fatalf("declared secret %s not carried as declared%s", path, ctx)
				}
			} else if !isOpaquePreservedSentinel(sv) {
				t.Fatalf("undeclared secret %s not in the preserved form: %s%s", path, sv.Raw, ctx)
			}
		}
		priorLive, declaredLive := string(mustJSON(prior.live)), string(mustJSON(declared.live))
		checkSecret("Secret", gjson.Get(priorLive, "Secret"), gjson.Get(declaredLive, "Secret"))
		checkSecret("Net.Key", gjson.Get(priorLive, "Net.Key"), gjson.Get(declaredLive, "Net.Key"))

		var todayAny, truthCanon any
		_ = json.Unmarshal(todayJSON, &todayAny)
		truthCanon = dropEmpty(canonicalSim(truth))
		truthCanon = withoutKey(truthCanon.(map[string]any), "Secret")
		if tm, ok := todayAny.(map[string]any); ok {
			if !reflect.DeepEqual(dropEmpty(canonicalSim(withoutKey(tm, "Secret"))), truthCanon) {
				fixTodayWrong.Add(1)
			}
		}
	})
	t.Logf("cases %d, provider updates planned %d, today's document differs from the patch result (secrets aside) %d",
		fixCases.Load(), fixPlanned.Load(), fixTodayWrong.Load())
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// withoutKey returns a copy of m without key (this package's own delete
// function shadows the builtin).
func withoutKey(m map[string]any, key string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k != key {
			out[k] = v
		}
	}
	return out
}

func withField(field string, has bool, v any) map[string]any {
	if !has {
		return map[string]any{}
	}
	return map[string]any{field: v}
}

func orEmpty(raw string) string {
	if raw == "" {
		return "null"
	}
	return raw
}
