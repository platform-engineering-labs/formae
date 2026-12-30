// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package components

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/platform-engineering-labs/formae/internal/cli/tui/theme"
	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
)

// The live status view runs on the terminal's alternate screen, so text
// printed before it is still on the normal screen when it closes. A session
// prints SessionStarted before the view and SessionOutcome after it, so the
// terminal keeps what was submitted and how it ended.

// SessionStarted describes a submitted command: its ID and what it does, in
// the words of the simulation summary.
func SessionStarted(th *theme.Theme, commandID string, cmd *apimodel.Command) string {
	accent := lipgloss.NewStyle().Foreground(th.Palette.PrimaryAccent)
	line := "Command " + accent.Render(CommandMessageText(commandID)) + " started on the formae agent."
	if summary := operationSummary(th, analyzeCommands(cmd)); summary != "" {
		line += "\n" + summary
	}
	return line
}

// SessionOutcome is the one-line result of a finished command, followed by
// each resource update that did not succeed, with its reason.
func SessionOutcome(th *theme.Theme, cmd *apimodel.Command) string {
	p := th.Palette
	took := ""
	if !cmd.StartTs.IsZero() && !cmd.EndTs.IsZero() && cmd.EndTs.After(cmd.StartTs) {
		took = " in " + cmd.EndTs.Sub(cmd.StartTs).Round(time.Second).String()
	}

	var unfinished []apimodel.ResourceUpdate
	for _, ru := range cmd.ResourceUpdates {
		switch ru.State {
		case "Failed", "Rejected", "Canceled":
			unfinished = append(unfinished, ru)
		}
	}

	color := p.Done
	switch cmd.State {
	case "Failed":
		color = p.Error
	case "Canceled":
		color = p.Warning
	}
	line := lipgloss.NewStyle().Foreground(color).Bold(true).Render("→ "+strings.ToLower(CommandMessageText(cmd.State))) + took
	if len(unfinished) > 0 {
		line += fmt.Sprintf(": %d of %d resource update(s) did not succeed", len(unfinished), len(cmd.ResourceUpdates))
	}

	subtle := lipgloss.NewStyle().Foreground(p.TextSubtle)
	for _, ru := range unfinished {
		reason := ru.ErrorMessage
		if reason == "" {
			reason = ru.StatusMessage
		}
		parts := []string{OperationGlyph(th.Glyphs, ru.Operation), CommandMessageText(ru.ResourceLabel)}
		if ru.ResourceType != "" {
			parts = append(parts, subtle.Render(CommandMessageText(ru.ResourceType)))
		}
		parts = append(parts, fmt.Sprintf("(%s, %s)", CommandMessageText(ru.Operation), strings.ToLower(CommandMessageText(ru.State))))
		line += "\n  " + strings.Join(parts, " ")
		if reason != "" {
			line += "\n    " + subtle.Render(CommandMessageText(reason))
		}
	}
	return line
}
