// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package resource_persister

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/metastructure/resource_update"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
	"github.com/platform-engineering-labs/formae/pkg/plugin"
	pkgresource "github.com/platform-engineering-labs/formae/pkg/plugin/resource"
)

func TestStoreResourceUpdate_RequiredFieldValidationReturnsError(t *testing.T) {
	rp := &ResourcePersister{}
	ru := &resource_update.ResourceUpdate{
		DesiredState: pkgmodel.Resource{
			Label:      "test-cs",
			Type:       "AWS::SES::ConfigurationSet",
			Stack:      "test-stack",
			Properties: json.RawMessage(`{}`),
			Schema: pkgmodel.Schema{
				Hints: map[string]pkgmodel.FieldHint{
					"DeliveryOptions.TlsPolicy": {Required: true},
				},
			},
		},
		StackLabel: "test-stack",
		ProgressResult: []plugin.TrackedProgress{{
			ProgressResult: pkgresource.ProgressResult{
				Operation:       pkgresource.OperationCreate,
				OperationStatus: pkgresource.OperationStatusSuccess,
				NativeID:        "cs-1",
			},
		}},
	}

	version, err := rp.storeResourceUpdate(
		"cmd-validation",
		resource_update.OperationCreate,
		pkgresource.OperationCreate,
		ru,
	)

	require.Error(t, err)
	assert.Empty(t, version)
	assert.Contains(t, err.Error(), "test-cs")
	assert.Contains(t, err.Error(), "AWS::SES::ConfigurationSet")
	assert.Contains(t, err.Error(), "DeliveryOptions.TlsPolicy")
}
