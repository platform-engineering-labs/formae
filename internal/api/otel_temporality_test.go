//go:build unit

// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package api

import (
	"testing"

	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The config default is "delta", and the exporter has to be told so: the SDK's
// own default is cumulative, and a delta-only backend drops every cumulative
// counter and histogram while the gauges keep arriving.
func TestTemporalitySelector(t *testing.T) {
	delta := metricdata.DeltaTemporality
	cumulative := metricdata.CumulativeTemporality

	tests := []struct {
		name        string
		temporality string
		kind        metric.InstrumentKind
		want        metricdata.Temporality
	}{
		{"delta counter", "delta", metric.InstrumentKindCounter, delta},
		{"delta observable counter", "delta", metric.InstrumentKindObservableCounter, delta},
		{"delta histogram", "delta", metric.InstrumentKindHistogram, delta},
		// An up-down counter stays cumulative under the delta preference.
		{"delta up-down counter", "delta", metric.InstrumentKindUpDownCounter, cumulative},
		{"cumulative counter", "cumulative", metric.InstrumentKindCounter, cumulative},
		{"cumulative observable counter", "cumulative", metric.InstrumentKindObservableCounter, cumulative},
		{"cumulative histogram", "cumulative", metric.InstrumentKindHistogram, cumulative},
		// The schema defaults the field to "delta"; a config built in code
		// without it gets the same.
		{"unset counter", "", metric.InstrumentKindCounter, delta},
		{"unset histogram", "", metric.InstrumentKindHistogram, delta},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := temporalitySelector(tt.temporality)(tt.kind); got != tt.want {
				t.Errorf("temporalitySelector(%q)(%v) = %v, want %v", tt.temporality, tt.kind, got, tt.want)
			}
		})
	}
}
