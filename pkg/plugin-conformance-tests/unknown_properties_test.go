// © 2025 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package conformance

import (
	"fmt"
	"strings"
	"testing"
)

// warningReporter records errors and warnings so a test can assert on both.
type warningReporter struct {
	errors   []string
	warnings []string
}

func (r *warningReporter) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *warningReporter) Logf(format string, args ...any) {
	if msg := fmt.Sprintf(format, args...); strings.HasPrefix(msg, "WARNING: ") {
		r.warnings = append(r.warnings, msg)
	}
}

// iamUserResource mirrors the shape of an evaluated AWS::IAM::User: a schema
// with a structured LoginProfile, a Mapping-like leaf, and one provider default.
func iamUserResource() map[string]any {
	return map[string]any{
		"Schema": map[string]any{
			"Fields": []any{
				"UserName", "Path", "Arn", "Labels",
				"LoginProfile", "LoginProfile.Password", "LoginProfile.PasswordResetRequired",
			},
			"Hints": map[string]any{
				"UserName":                           map[string]any{},
				"Path":                               map[string]any{},
				"Arn":                                map[string]any{"HasProviderDefault": true},
				"Labels":                             map[string]any{},
				"LoginProfile":                       map[string]any{},
				"LoginProfile.Password":              map[string]any{},
				"LoginProfile.PasswordResetRequired": map[string]any{},
			},
		},
	}
}

func TestExtractProviderDefaultPaths_RecordsSchemaOnlyFields(t *testing.T) {
	paths := extractProviderDefaultPaths(iamUserResource())

	if pd, ok := paths["Arn"]; !ok || pd.SchemaOnly {
		t.Errorf("Arn should be a provider default, got %+v (present: %v)", pd, ok)
	}
	if pd, ok := paths["LoginProfile.Password"]; !ok || !pd.SchemaOnly {
		t.Errorf("LoginProfile.Password should be a schema-only field, got %+v (present: %v)", pd, ok)
	}
	if paths["LoginProfile"].IsCollection {
		t.Error("LoginProfile has declared children and should not be a collection")
	}
	if !paths["Labels"].IsCollection {
		t.Error("Labels has no declared children and should be a collection")
	}
}

func TestIsProviderDefault_IgnoresSchemaOnlyFields(t *testing.T) {
	paths := extractProviderDefaultPaths(iamUserResource())

	if isProviderDefault("Path", paths) {
		t.Error("a schema field without a provider default must not be tolerated as one")
	}
	if isProviderDefault("Labels.team", paths) {
		t.Error("a key under a schema-only leaf field must not be tolerated as a provider default")
	}
	if !isProviderDefault("Arn", paths) {
		t.Error("Arn should still be a provider default")
	}
}

func TestIsUnknownToSchema(t *testing.T) {
	paths := extractProviderDefaultPaths(iamUserResource())

	tests := []struct {
		path string
		want bool
	}{
		{"LoginProfile.MaxSigninSessionDuration", true}, // new key in a structured field
		{"PermissionsBoundaryDetails", true},            // new top-level property
		{"Path", false},                                 // declared field
		{"LoginProfile.PasswordResetRequired", false},   // declared nested field
		{"Labels.team", false},                          // data under a leaf field
		{"Arn", false},                                  // provider default
	}
	for _, tt := range tests {
		if got := isUnknownToSchema(tt.path, paths); got != tt.want {
			t.Errorf("isUnknownToSchema(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestIsUnknownToSchema_StrictWithoutSchemaFields(t *testing.T) {
	// Only provider defaults are known, so nothing says what the schema declares.
	paths := map[string]providerDefault{"Arn": {}}

	if isUnknownToSchema("Anything", paths) {
		t.Error("without schema field paths no property may be classed as unknown")
	}
	if isUnknownToSchema("Anything", map[string]providerDefault{}) {
		t.Error("with no hints at all no property may be classed as unknown")
	}
}

func TestCompareProperties_UnknownNestedPropertyWarns(t *testing.T) {
	expected := map[string]any{
		"UserName":     "test-user",
		"LoginProfile": map[string]any{"PasswordResetRequired": false},
	}
	actual := map[string]any{"Properties": map[string]any{
		"UserName": "test-user",
		"LoginProfile": map[string]any{
			"PasswordResetRequired":    false,
			"MaxSigninSessionDuration": float64(43200),
		},
	}}
	r := &warningReporter{}

	if !compareProperties(r, expected, actual, "after create", extractProviderDefaultPaths(iamUserResource())) {
		t.Errorf("a property unknown to the schema should not fail the comparison: %v", r.errors)
	}
	if len(r.warnings) != 1 || !strings.Contains(r.warnings[0], "LoginProfile.MaxSigninSessionDuration") {
		t.Errorf("expected one warning naming the unknown property, got %v", r.warnings)
	}
}

func TestCompareProperties_UnknownTopLevelPropertyWarns(t *testing.T) {
	expected := map[string]any{"UserName": "test-user"}
	actual := map[string]any{"Properties": map[string]any{
		"UserName":                   "test-user",
		"PermissionsBoundaryDetails": "x",
	}}
	r := &warningReporter{}

	if !compareProperties(r, expected, actual, "after sync", extractProviderDefaultPaths(iamUserResource())) {
		t.Errorf("a property unknown to the schema should not fail the comparison: %v", r.errors)
	}
	if len(r.warnings) != 1 || !strings.Contains(r.warnings[0], "PermissionsBoundaryDetails") {
		t.Errorf("expected one warning naming the unknown property, got %v", r.warnings)
	}
}

func TestCompareProperties_UnexpectedSchemaFieldStillFails(t *testing.T) {
	// Path is declared in the schema without a provider default, so a value
	// the forma did not ask for is the plugin's to explain.
	expected := map[string]any{"UserName": "test-user"}
	actual := map[string]any{"Properties": map[string]any{
		"UserName": "test-user",
		"Path":     "/surprise/",
	}}
	r := &warningReporter{}

	if compareProperties(r, expected, actual, "after create", extractProviderDefaultPaths(iamUserResource())) {
		t.Error("an unexpected value in a declared schema field should still fail")
	}
	if len(r.warnings) != 0 {
		t.Errorf("a declared schema field should not be reported as unknown: %v", r.warnings)
	}
}

func TestCompareProperties_ExtraKeyInLeafFieldStillFails(t *testing.T) {
	expected := map[string]any{
		"UserName": "test-user",
		"Labels":   map[string]any{"team": "a"},
	}
	actual := map[string]any{"Properties": map[string]any{
		"UserName": "test-user",
		"Labels":   map[string]any{"team": "a", "added": "b"},
	}}
	r := &warningReporter{}

	if compareProperties(r, expected, actual, "after create", extractProviderDefaultPaths(iamUserResource())) {
		t.Error("an extra key in a declared leaf field should still fail")
	}
}
