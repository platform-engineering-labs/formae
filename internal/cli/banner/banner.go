// © 2025 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

// Package banner provides the formae banner, constants, and related
// terminal helpers. It is a leaf package with no import cycles.
package banner

import (
	"fmt"
	"io"
	"os"

	"github.com/charmbracelet/lipgloss"
	"github.com/platform-engineering-labs/formae"
	"github.com/platform-engineering-labs/formae/internal/cli/tui"
	"github.com/platform-engineering-labs/formae/internal/cli/tui/logo"
	"github.com/platform-engineering-labs/formae/internal/cli/tui/theme"
)

const (
	// Tool is the canonical CLI tool name.
	Tool = "formae"

	// DocRoot is the root URL for online documentation.
	DocRoot = "https://docs.formae.io/en/latest"

	// NoBannerEnv is the environment variable that suppresses the banner when
	// set to any non-empty value.
	NoBannerEnv = "PEL_NO_BANNER"
)

var (
	th          = theme.New("formae")
	accentStyle = lipgloss.NewStyle().Foreground(th.Palette.SecondaryAccent)
)

// SetTheme points the banner at the active CLI theme so the logo wordmark and
// link accents follow it. Called from (*app.App).PrintBanner once config is
// loaded; the default ("formae") applies before that (e.g. the root help).
func SetTheme(t *theme.Theme) {
	if t == nil {
		return
	}
	th = t
	accentStyle = lipgloss.NewStyle().Foreground(th.Palette.SecondaryAccent)
}

// detect is a seam for tests: it wraps logo.Detect so tests can stub capability
// detection without performing real terminal I/O.
//
//nolint:gochecknoglobals
var detect = logo.Detect

// isTerminal is a seam for tests: it wraps tui.IsTerminal so tests can simulate
// a non-TTY environment.
//
//nolint:gochecknoglobals
var isTerminal = func(w io.Writer) bool {
	return tui.IsTerminal(w)
}

// Suppress sets PEL_NO_BANNER for the rest of this process and anything it
// execs. Commands that build a package manager call it once their own banner
// is out: when the install tree is root-owned the manager re-execs the CLI
// under sudo, and the second run would otherwise print the banner again.
func Suppress() {
	_ = os.Setenv(NoBannerEnv, "true")
}

// ClearScreen clears the terminal screen.
func ClearScreen() {
	_, _ = fmt.Print("\033[2J")   // Clear screen
	_, _ = fmt.Print("\033[2;1H") // Move cursor to top left
}

// PrintBanner prints the formae logo banner.
//
// Suppression: when stdout is not a TTY (piped output, CI, machine consumers)
// the banner is silently suppressed — scripts and machine-readable output stay
// clean. This uses IsTerminal(os.Stdout), NOT IsInteractive, because the banner
// never reads stdin.
//
// The banner is also suppressed when PEL_NO_BANNER is set to a non-empty value,
// for people who want a TTY session without the logo.
//
// For CapText the art is already "formae v{version}" — just print it.
// For braille/graphics, rows is a countRows estimate. Graphics art includes the
// wordmark as plain newline-separated lines below the image — no cursor escapes.
// One blank line above the art separates the logo from the prior shell line, and
// one blank line after the art separates it from subsequent output.
//
// TODO(D2): exact graphics spacing needs live tuning once real Kitty row
// heights are measured.
func PrintBanner() {
	printBanner(true)
}

// PrintTextBanner prints the banner like PrintBanner but never as a graphics
// image: where the terminal would get the Kitty image it gets the braille logo.
// Screens that clear and redraw themselves (the `agent status --watch` loop)
// use it, because a graphics image is a separate object in the terminal that a
// clear does not reliably remove: redrawing it every refresh piles up images
// (iTerm2 keeps each one in scrollback, never pruned) instead of replacing one.
func PrintTextBanner() {
	printBanner(false)
}

func printBanner(allowGraphics bool) {
	// Suppression gate: never print a banner when stdout is not a TTY.
	if !isTerminal(os.Stdout) {
		return
	}
	// Opt-out gate: the user asked for no banner.
	if os.Getenv(NoBannerEnv) != "" {
		return
	}

	cap := detect()
	if !allowGraphics && cap == logo.CapKitty {
		cap = logo.CapBraille
	}
	var opts []logo.RenderOption
	// A theme may color the "formae" wordmark (e.g. rich → blue letters). This
	// applies to the braille renderer and, by tinting the letter pixels, to the
	// Kitty graphics image.
	if wm := th.Palette.LogoWordmark; wm.Light != "" || wm.Dark != "" {
		opts = append(opts, logo.WithWordmarkColor(wm))
	}
	art, rows := logo.Render(cap, logo.SizeFull, formae.Version, opts...)

	// Blank line above the art so the logo doesn't render flush against the
	// prior shell line. A plain newline is safe before both the braille/text art
	// and the Kitty APC image escape.
	_, _ = fmt.Println()

	switch cap {
	case logo.CapKitty:
		// Graphics art: image + wordmark. The art already advances the cursor
		// below the image; add a single blank line to separate the logo from
		// subsequent output.
		_, _ = fmt.Print(art)
		_, _ = fmt.Println()
	default:
		// CapText and CapBraille: rows is exact; print the art then one blank line.
		_, _ = fmt.Println(art)
		_, _ = fmt.Println()
	}
	_ = rows
}

// DefaultLinks returns the formatted links block used in help templates.
func DefaultLinks() string {
	return "\n" + accentStyle.Render("Code: ") + "https://github.com/platform-engineering-labs/formae" +
		"\n" + accentStyle.Render("Docs: ") + DocRoot +
		"\n" + accentStyle.Render("Bugs: ") + "https://github.com/platform-engineering-labs/formae/issues"
}
