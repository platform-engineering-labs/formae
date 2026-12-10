// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The agent tells a plugin which temporality to export with. Every plugin
// operation metric is a counter or a histogram, and a delta-only backend drops
// those when they arrive cumulative.
func TestReadOTelConfigFromEnvTemporality(t *testing.T) {
	tests := []struct {
		name string
		env  string
		set  bool
		want string
	}{
		{"delta from the agent", "delta", true, "delta"},
		{"cumulative from the agent", "cumulative", true, "cumulative"},
		// Absent means the config default.
		{"absent", "", false, "delta"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FORMAE_OTEL_ENABLED", "true")
			if tt.set {
				t.Setenv("FORMAE_OTEL_TEMPORALITY", tt.env)
			}
			if got := readOTelConfigFromEnv().OTLP.Temporality; got != tt.want {
				t.Errorf("Temporality = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPluginTemporalitySelector(t *testing.T) {
	delta := metricdata.DeltaTemporality
	cumulative := metricdata.CumulativeTemporality

	tests := []struct {
		name        string
		temporality string
		kind        metric.InstrumentKind
		want        metricdata.Temporality
	}{
		{"delta counter", "delta", metric.InstrumentKindCounter, delta},
		{"delta histogram", "delta", metric.InstrumentKindHistogram, delta},
		{"delta up-down counter", "delta", metric.InstrumentKindUpDownCounter, cumulative},
		{"cumulative counter", "cumulative", metric.InstrumentKindCounter, cumulative},
		{"cumulative histogram", "cumulative", metric.InstrumentKindHistogram, cumulative},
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

func TestWaitForShutdownSignalCompletesBeforeStop(t *testing.T) {
	signals := make(chan os.Signal, 1)
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	stopped := make(chan struct{})
	done := make(chan struct{})
	var callbackCalls atomic.Int32
	var stopCalls atomic.Int32

	go func() {
		waitForShutdownSignal(signals, func() {
			callbackCalls.Add(1)
			close(callbackStarted)
			<-releaseCallback
		}, func() {
			stopCalls.Add(1)
			close(stopped)
		})
		close(done)
	}()

	signals <- syscall.SIGTERM
	waitForTestSignal(t, callbackStarted, "pre-stop callback to start")

	select {
	case <-stopped:
		t.Fatal("stop ran before the pre-stop callback completed")
	default:
	}

	close(releaseCallback)
	waitForTestSignal(t, stopped, "stop after callback completion")
	waitForTestSignal(t, done, "shutdown sequence to return")

	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("pre-stop callback called %d times, want 1", got)
	}
	if got := stopCalls.Load(); got != 1 {
		t.Fatalf("stop called %d times, want 1", got)
	}
}

func TestWaitForShutdownSignalAllowsNilBeforeStop(t *testing.T) {
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGINT

	stopCalls := 0
	waitForShutdownSignal(signals, nil, func() {
		stopCalls++
	})

	if stopCalls != 1 {
		t.Fatalf("stop called %d times, want 1", stopCalls)
	}
}

func waitForTestSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}
