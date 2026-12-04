// © 2025 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package banner

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/platform-engineering-labs/formae"
	"github.com/platform-engineering-labs/formae/internal/cli/tui/logo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureStdout redirects os.Stdout to a buffer for the duration of f, then
// restores it and returns what was written.
func captureStdout(f func()) string {
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	orig := os.Stdout
	os.Stdout = w
	f()
	w.Close()
	os.Stdout = orig
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String()
}

// TestPrintBanner_SuppressedNonTTY verifies that PrintBanner produces NO output
// when stdout is not a TTY (piped output, CI, machine consumers).
func TestPrintBanner_SuppressedNonTTY(t *testing.T) {
	origIsTerminal := isTerminal
	origDetect := detect
	t.Cleanup(func() {
		isTerminal = origIsTerminal
		detect = origDetect
	})

	// Stub: stdout is not a TTY.
	isTerminal = func(_ io.Writer) bool { return false }
	// Stub detect to confirm it is never called (suppression happens before it).
	detectCalled := false
	detect = func() logo.Capability {
		detectCalled = true
		return logo.CapText
	}

	out := captureStdout(func() { PrintBanner() })

	assert.Empty(t, out, "PrintBanner must produce no output when stdout is not a TTY")
	assert.False(t, detectCalled, "detect should not be called when suppressed")
}

// TestPrintBanner_SuppressedByEnv verifies that PEL_NO_BANNER suppresses both
// banner variants on a TTY, and that an empty value does not.
func TestPrintBanner_SuppressedByEnv(t *testing.T) {
	origIsTerminal := isTerminal
	origDetect := detect
	t.Cleanup(func() {
		isTerminal = origIsTerminal
		detect = origDetect
	})

	isTerminal = func(_ io.Writer) bool { return true }
	detect = func() logo.Capability { return logo.CapText }

	t.Run("set", func(t *testing.T) {
		t.Setenv(NoBannerEnv, "1")
		assert.Empty(t, captureStdout(func() { PrintBanner() }))
		assert.Empty(t, captureStdout(func() { PrintTextBanner() }))
	})

	t.Run("empty", func(t *testing.T) {
		t.Setenv(NoBannerEnv, "")
		assert.NotEmpty(t, captureStdout(func() { PrintBanner() }))
	})
}

// TestPrintBanner_LeadingBlankLine verifies that PrintBanner separates the logo
// from the previous shell line with a blank line above it — for both the
// text/braille branch and the graphics branch. Without it the logo renders
// flush against the prior command line.
func TestPrintBanner_LeadingBlankLine(t *testing.T) {
	origIsTerminal := isTerminal
	origDetect := detect
	t.Cleanup(func() {
		isTerminal = origIsTerminal
		detect = origDetect
	})

	isTerminal = func(_ io.Writer) bool { return true }

	for _, cap := range []logo.Capability{logo.CapText, logo.CapBraille, logo.CapKitty} {
		t.Run(strings.TrimPrefix(capName(cap), "Cap"), func(t *testing.T) {
			detect = func() logo.Capability { return cap }

			out := captureStdout(func() { PrintBanner() })

			require.NotEmpty(t, out, "PrintBanner must produce output on a TTY")
			assert.True(t, strings.HasPrefix(out, "\n"),
				"output must begin with a blank line to separate the logo from the prior line; got %q", out)
		})
	}
}

// capName maps a capability to a stable subtest name.
func capName(c logo.Capability) string {
	switch c {
	case logo.CapText:
		return "CapText"
	case logo.CapBraille:
		return "CapBraille"
	case logo.CapKitty:
		return "CapKitty"
	default:
		return "CapUnknown"
	}
}

// TestPrintBanner_TextFallback verifies that when the terminal is a TTY and
// capability is CapText the banner contains "formae v{version}".
func TestPrintBanner_TextFallback(t *testing.T) {
	origIsTerminal := isTerminal
	origDetect := detect
	t.Cleanup(func() {
		isTerminal = origIsTerminal
		detect = origDetect
	})

	isTerminal = func(_ io.Writer) bool { return true }
	detect = func() logo.Capability { return logo.CapText }

	out := captureStdout(func() { PrintBanner() })

	want := "formae v" + formae.Version
	require.NotEmpty(t, out, "PrintBanner must produce output for CapText on a TTY")
	assert.True(t, strings.Contains(out, want),
		"output %q must contain %q", out, want)
}

// TestPrintTextBanner_NeverDrawsGraphics verifies that the banner used by
// self-redrawing screens (the agent status --watch loop) falls back to the
// braille logo where PrintBanner would send a Kitty graphics image.
func TestPrintTextBanner_NeverDrawsGraphics(t *testing.T) {
	origIsTerminal, origDetect := isTerminal, detect
	t.Cleanup(func() { isTerminal, detect = origIsTerminal, origDetect })
	isTerminal = func(_ io.Writer) bool { return true }
	detect = func() logo.Capability { return logo.CapKitty }

	full := captureStdout(func() { PrintBanner() })
	require.Contains(t, full, "\x1b_G", "PrintBanner must still draw the Kitty image on a Kitty terminal")

	text := captureStdout(func() { PrintTextBanner() })
	assert.NotContains(t, text, "\x1b_G", "PrintTextBanner must not send a graphics image")
	assert.Contains(t, text, "v"+formae.Version, "PrintTextBanner must still show the version")
	assert.True(t, strings.ContainsRune(text, '⣿') || strings.ContainsAny(text, "⠀⠁⠂⠃⠄⡀⢀⣀"), "PrintTextBanner must draw the braille logo")
}

// TestSuppress verifies that Suppress sets PEL_NO_BANNER so that this process
// and anything it execs stop printing the banner.
func TestSuppress(t *testing.T) {
	origIsTerminal := isTerminal
	origDetect := detect
	t.Cleanup(func() {
		isTerminal = origIsTerminal
		detect = origDetect
	})

	isTerminal = func(_ io.Writer) bool { return true }
	detect = func() logo.Capability { return logo.CapText }

	// Registers the restore of the variable Suppress is about to set.
	t.Setenv(NoBannerEnv, "")
	require.NotEmpty(t, captureStdout(func() { PrintBanner() }))

	Suppress()

	assert.Equal(t, "true", os.Getenv(NoBannerEnv))
	assert.Empty(t, captureStdout(func() { PrintBanner() }))
}
