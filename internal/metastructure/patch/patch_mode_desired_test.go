// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package patch

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
)

func TestApplyJSONPatch_AppliesInOrder(t *testing.T) {
	var doc any
	require.NoError(t, json.Unmarshal([]byte(`{"A":"a","L":["x"],"M":{"k":"v"},"Gone":1}`), &doc))
	out, err := ApplyJSONPatch(doc, json.RawMessage(`[
		{"op":"replace","path":"/A","value":"b"},
		{"op":"add","path":"/L/1","value":"y"},
		{"op":"add","path":"/L/-","value":"z"},
		{"op":"add","path":"/M/a~1b","value":"slash"},
		{"op":"remove","path":"/Gone"}
	]`))
	require.NoError(t, err)
	b, _ := json.Marshal(out)
	assert.JSONEq(t, `{"A":"b","L":["x","y","z"],"M":{"k":"v","a/b":"slash"}}`, string(b))
}

func TestApplyJSONPatch_RejectsInvalidPositionsAndPaths(t *testing.T) {
	for _, p := range []string{
		`[{"op":"add","path":"/L/3","value":"y"}]`,
		`[{"op":"replace","path":"/L/1","value":"y"}]`,
		`[{"op":"replace","path":"/Missing","value":"y"}]`,
		`[{"op":"add","path":"/Missing/x","value":"y"}]`,
		`[{"op":"remove","path":"/Missing"}]`,
		`[{"op":"move","path":"/A","from":"/L"}]`,
		`[{"op":"add","path":"","value":"y"}]`,
	} {
		var doc any
		require.NoError(t, json.Unmarshal([]byte(`{"A":"a","L":["x"]}`), &doc))
		_, err := ApplyJSONPatch(doc, json.RawMessage(p))
		assert.Error(t, err, p)
	}
}

func patchModeSchema() pkgmodel.Schema {
	return pkgmodel.Schema{
		Fields: []string{"Name", "Secret", "Tags", "Rules", "Steps", "Set"},
		Hints: map[string]pkgmodel.FieldHint{
			"Rules": {UpdateMethod: pkgmodel.FieldUpdateMethodEntitySet, IndexField: "Id"},
			"Steps": {UpdateMethod: pkgmodel.FieldUpdateMethodArray},
		},
	}
}

// Undeclared fields, map keys and members survive; declared values win.
func TestPatchModeDesiredForWrite_KeepsWhatThePatchKeeps(t *testing.T) {
	prior := `{"Name":"n","Tags":{"env":"dev","team":"core"},"Rules":[{"Id":"r1","Port":"80"},{"Id":"r2","Port":"81"}],"Other":"keep"}`
	declared := `{"Name":"n","Tags":{"team":"platform"},"Rules":[{"Id":"r2","Port":"443"}]}`
	patchDoc := `[{"op":"replace","path":"/Tags/team","value":"platform"},{"op":"replace","path":"/Rules/1/Port","value":"443"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Tags":{"env":"dev","team":"platform"},"Rules":[{"Id":"r1","Port":"80"},{"Id":"r2","Port":"443"}],"Other":"keep"}`, string(out))
}

// An unchanged declared secret is suppressed from the patch; the declared
// envelope goes back in place of the stored digest. Declared envelopes inside
// keyed and ordered lists go back by key and by position.
func TestPatchModeDesiredForWrite_PutsDeclaredEnvelopesBack(t *testing.T) {
	hashed := `{"$hashed":true,"$strategy":"Update","$value":"0000000000000000000000000000000000000000000000000000000000000000","$visibility":"Opaque"}`
	prior := `{"Name":"n","Secret":` + hashed + `,"Rules":[{"Id":"r1","Key":` + hashed + `},{"Id":"r2","Key":` + hashed + `}],"Steps":[{"Key":` + hashed + `}],"Set":["a"]}`
	secret := `{"$value":"pw","$visibility":"Opaque"}`
	declared := `{"Name":"n","Secret":` + secret + `,"Rules":[{"Id":"r2","Key":` + secret + `}],"Steps":[{"Key":` + secret + `}],"Set":["b"]}`
	patchDoc := `[{"op":"add","path":"/Set/1","value":"b"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Secret":`+secret+`,"Rules":[{"Id":"r1","Key":{"$opaque":"preserved"}},{"Id":"r2","Key":`+secret+`}],"Steps":[{"Key":`+secret+`}],"Set":["a","b"]}`, string(out),
		"r1 is undeclared: its stored secret is sent as the preserved placeholder")
}

// A declared envelope for a field the prior lacks and the patch did not add
// (a stable generator binding, for instance) is carried as declared.
func TestPatchModeDesiredForWrite_CarriesDeclaredEnvelopeMissingFromMerge(t *testing.T) {
	declared := `{"Name":"n","Secret":{"$gen":"gen-ksuid","$visibility":"Opaque"}}`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(`{"Name":"n","Other":"keep"}`), json.RawMessage(`[]`), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Other":"keep","Secret":{"$gen":"gen-ksuid","$visibility":"Opaque"}}`, string(out))
}

// A patch that does not apply to the prior is an error, never a silent
// fallback to the declared-only document.
func TestPatchModeDesiredForWrite_FailsWhenThePatchDoesNotApply(t *testing.T) {
	_, err := PatchModeDesiredForWrite(json.RawMessage(`{"Name":"n"}`), json.RawMessage(`{"Name":"n","L":[]}`),
		json.RawMessage(`[{"op":"replace","path":"/L/0","value":"x"}]`), patchModeSchema())
	assert.Error(t, err)
}

// A stored map or list inside a value envelope (a reference to a collection, a
// set-once collection): the plain-value patch applies inside the envelope, and
// a plain declaration sends the result as a literal, as reconcile would.
func TestPatchModeDesiredForWrite_PatchAppliesInsideStoredCollectionEnvelopes(t *testing.T) {
	prior := `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"env":"dev","team":"core"}},"Set":{"$strategy":"SetOnce","$value":["a"]}}`
	declared := `{"Name":"n","Tags":{"team":"platform"},"Set":["b"]}`
	patchDoc := `[{"op":"replace","path":"/Tags/team","value":"platform"},{"op":"add","path":"/Set/1","value":"b"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Tags":{"env":"dev","team":"platform"},"Set":["a","b"]}`, string(out))
}

// A declared envelope around a partial map or list carries the merged
// collection, so the undeclared members the patch keeps are not dropped.
func TestPatchModeDesiredForWrite_DeclaredCollectionEnvelopeKeepsUndeclaredMembers(t *testing.T) {
	prior := `{"Name":"n","Tags":{"env":"dev","team":"core"},"Set":["a","b"]}`
	declared := `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"team":"platform"}},"Set":{"$ref":"formae://other#/Set","$value":["c"]}}`
	patchDoc := `[{"op":"replace","path":"/Tags/team","value":"platform"},{"op":"add","path":"/Set/2","value":"c"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"env":"dev","team":"platform"}},"Set":{"$ref":"formae://other#/Set","$value":["a","b","c"]}}`, string(out))
}

// A patch descending into an envelope whose value is no collection (a stored
// secret digest) fails loudly rather than writing beside the envelope.
func TestPatchModeDesiredForWrite_FailsDescendingIntoAScalarEnvelope(t *testing.T) {
	prior := `{"Name":"n","Secret":{"$hashed":true,"$value":"0000","$visibility":"Opaque"}}`
	_, err := PatchModeDesiredForWrite(json.RawMessage(`{"Name":"n"}`), json.RawMessage(prior),
		json.RawMessage(`[{"op":"add","path":"/Secret/x","value":"y"}]`), patchModeSchema())
	assert.Error(t, err)
}

// A plain declared map or list over a stored collection envelope declares a
// literal: the envelope goes, and the declared secrets go back in its value.
func TestPatchModeDesiredForWrite_PlainDeclarationOverStoredCollectionEnvelope(t *testing.T) {
	hashed := `{"$hashed":true,"$value":"0000","$visibility":"Opaque"}`
	secret := `{"$value":"pw","$visibility":"Opaque"}`
	prior := `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"env":"dev","secret":` + hashed + `}},"Steps":{"$strategy":"SetOnce","$value":[{"Key":` + hashed + `}]}}`
	declared := `{"Name":"n","Tags":{"secret":` + secret + `},"Steps":[{"Key":` + secret + `}]}`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(`[]`), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Tags":{"env":"dev","secret":`+secret+`},"Steps":[{"Key":`+secret+`}]}`, string(out))
}

// A keyed member wrapped whole in an envelope is matched by its value's key.
// Without the match its declared secret would stay a stored digest.
func TestPatchModeDesiredForWrite_EnvelopedEntityMemberMatchesByKey(t *testing.T) {
	hashed := `{"$hashed":true,"$value":"0000","$visibility":"Opaque"}`
	member := `{"$ref":"formae://other#/Rule","$value":{"Id":"r1","Key":{"$value":"pw","$visibility":"Opaque"}}}`
	prior := `{"Name":"n","Rules":[{"Id":"r0","Port":"79"},{"Id":"r1","Key":` + hashed + `,"Port":"80"}]}`
	out, err := PatchModeDesiredForWrite(json.RawMessage(`{"Name":"n","Rules":[`+member+`]}`), json.RawMessage(prior), json.RawMessage(`[]`), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Rules":[{"Id":"r0","Port":"79"},{"$ref":"formae://other#/Rule","$value":{"Id":"r1","Key":{"$value":"pw","$visibility":"Opaque"},"Port":"80"}}]}`, string(out),
		"the declared member's envelope carries the merged member: its secret as declared, its undeclared Port kept")
}

// A secret declared as a plain value and unchanged is suppressed from the
// patch; the declared value is sent, not the preserved placeholder, whether
// the secret is a scalar or a whole map.
func TestPatchModeDesiredForWrite_BareDeclaredSecretIsSent(t *testing.T) {
	hashed := `{"$hashed":true,"$strategy":"Update","$value":"0000","$visibility":"Opaque"}`
	prior := `{"Name":"n","Labels":{"env":"dev"},"Password":` + hashed + `,"Data":` + hashed + `}`
	declared := `{"Name":"n","Labels":{"env":"prod"},"Password":"pw1","Data":{"pass":"pw1"}}`
	patchDoc := `[{"op":"replace","path":"/Labels/env","value":"prod"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Labels":{"env":"prod"},"Password":"pw1","Data":{"pass":"pw1"}}`, string(out))
}

// A declared collection envelope over a plain stored collection keeps an
// undeclared stored secret as the preserved placeholder, so no digest reaches
// the plugin whatever path the envelope moves it to.
func TestPatchModeDesiredForWrite_DeclaredEnvelopeOverStoredSecretSendsNoDigest(t *testing.T) {
	hashed := `{"$hashed":true,"$strategy":"Update","$value":"0000","$visibility":"Opaque"}`
	prior := `{"Name":"n","Tags":{"env":"dev","secret":` + hashed + `}}`
	declared := `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"env":"prod"}}}`
	patchDoc := `[{"op":"replace","path":"/Tags/env","value":"prod"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.NotContains(t, string(out), "$hashed")
	assert.JSONEq(t, `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"env":"prod","secret":{"$opaque":"preserved"}}}}`, string(out))
}

// An unset declared field (null, "", an empty collection) over a stored secret
// declares nothing: the secret stays the preserved placeholder.
func TestPatchModeDesiredForWrite_UnsetDeclarationKeepsStoredSecret(t *testing.T) {
	hashed := `{"$hashed":true,"$strategy":"Update","$value":"0000","$visibility":"Opaque"}`
	prior := `{"Name":"n","Plain":"old","Password":` + hashed + `,"Token":` + hashed + `,"Config":{"Mode":"a","Data":` + hashed + `}}`
	declared := `{"Name":"n","Plain":"new","Password":"","Token":null,"Config":{"Mode":"a","Data":{}}}`
	patchDoc := `[{"op":"replace","path":"/Plain","value":"new"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	p := `{"$opaque":"preserved"}`
	assert.JSONEq(t, `{"Name":"n","Plain":"new","Password":`+p+`,"Token":`+p+`,"Config":{"Mode":"a","Data":`+p+`}}`, string(out))
}

// A declared collection envelope carries the merged collection; stored
// envelopes inside it go in as plain values, since the plugin conversion
// unwraps only the outer envelope.
func TestPatchModeDesiredForWrite_DeclaredEnvelopeCarriesPlainStoredValues(t *testing.T) {
	prior := `{"Name":"n","Tags":{"env":{"$ref":"formae://other1#/Env","$value":"dev"},"tier":{"$strategy":"SetOnce","$value":"gold"},"team":"core"}}`
	declared := `{"Name":"n","Tags":{"$ref":"formae://other2#/Tags","$value":{"team":"platform"}}}`
	patchDoc := `[{"op":"replace","path":"/Tags/team","value":"platform"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Tags":{"$ref":"formae://other2#/Tags","$value":{"env":"dev","tier":"gold","team":"platform"}}}`, string(out))
}

// A stored embedded template inside the merged collection is assembled too.
func TestPatchModeDesiredForWrite_DeclaredEnvelopeAssemblesStoredEmbeds(t *testing.T) {
	embed := `{"$embed":true,"$template":"https://\u001eeyIkcmVmIjoiZm9ybWFlOi8vb3RoZXIjL0hvc3QiLCIkdmFsdWUiOiJkYi5sb2NhbCJ9\u001f"}`
	prior := `{"Name":"n","Tags":{"env":"dev","url":` + embed + `}}`
	declared := `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"env":"prod"}}}`
	patchDoc := `[{"op":"replace","path":"/Tags/env","value":"prod"}]`
	out, err := PatchModeDesiredForWrite(json.RawMessage(declared), json.RawMessage(prior), json.RawMessage(patchDoc), patchModeSchema())
	require.NoError(t, err)
	assert.JSONEq(t, `{"Name":"n","Tags":{"$ref":"formae://other#/Tags","$value":{"env":"prod","url":"https://db.local"}}}`, string(out))
}
