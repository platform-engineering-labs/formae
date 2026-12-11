// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package simview

import (
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/cli/tui/theme"
	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
)

// The apply confirmation is one decision: y in the simulation, then an
// optional message where enter applies and esc returns to the simulation.

func messageModel(t *testing.T, width int, message *string, simulateOnly bool) Model {
	t.Helper()
	m := New(theme.New("formae"), makeFixtureSim(), Options{Kind: KindApply, Mode: "reconcile", Message: message, SimulateOnly: simulateOnly})
	mm, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 32})
	return mm.(Model)
}

func press(t *testing.T, m Model, msgs ...tea.KeyMsg) (Model, tea.Cmd) {
	t.Helper()
	var cmd tea.Cmd
	for _, msg := range msgs {
		var mm tea.Model
		mm, cmd = m.Update(msg)
		m = mm.(Model)
	}
	return m, cmd
}

func runes(s string) []tea.KeyMsg {
	var keys []tea.KeyMsg
	for _, r := range s {
		keys = append(keys, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return keys
}

// isQuit reports whether cmd is tea.Quit without running it, so a cursor
// blink command is never executed (it waits on a real timer).
func isQuit(cmd tea.Cmd) bool {
	return cmd != nil && reflect.ValueOf(cmd).Pointer() == reflect.ValueOf(tea.Quit).Pointer()
}

func TestMessageStep_YOpensMessageThenEnterApplies(t *testing.T) {
	message := "Apply reconcile changes"
	m := messageModel(t, 100, &message, false)

	m, cmd := press(t, m, runes("y")...)
	assert.True(t, m.messageStep, "y opens the message step")
	assert.False(t, isQuit(cmd), "y does not apply yet")
	assert.Equal(t, DecisionAborted, m.Decision())

	m, cmd = press(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	assert.True(t, isQuit(cmd), "enter applies")
	assert.Equal(t, DecisionConfirmed, m.Decision())
	assert.Equal(t, "Apply reconcile changes", message, "the suggested message is kept")
}

func TestMessageStep_KeysAreTextInTheMessage(t *testing.T) {
	message := ""
	m := messageModel(t, 100, &message, false)
	m, _ = press(t, m, runes("y")...)

	for _, key := range runes("yes, no? q") {
		var cmd tea.Cmd
		m, cmd = press(t, m, key)
		assert.False(t, isQuit(cmd), "%q is text in the message, not an action", key.String())
		assert.True(t, m.messageStep, "%q keeps the message step open", key.String())
		assert.False(t, m.showHelp, "%q does not open help", key.String())
	}
	assert.Equal(t, DecisionAborted, m.Decision())

	m, _ = press(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	assert.Equal(t, DecisionConfirmed, m.Decision())
	assert.Equal(t, "yes, no? q", message)
}

func TestMessageStep_EscReturnsToTheSimulation(t *testing.T) {
	message := "suggested"
	m := messageModel(t, 100, &message, false)
	m, _ = press(t, m, runes("y")...)
	m, _ = press(t, m, runes(" edited")...)

	m, cmd := press(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	assert.False(t, m.messageStep, "esc leaves the message step")
	assert.False(t, isQuit(cmd), "esc does not abort")
	assert.Equal(t, "suggested", message, "nothing is recorded on esc")

	m, cmd = press(t, m, runes("n")...)
	assert.True(t, isQuit(cmd), "n in the simulation aborts")
	assert.Equal(t, DecisionAborted, m.Decision())
}

func TestMessageStep_ClearedMessageAppliesWithoutOne(t *testing.T) {
	message := "suggested"
	m := messageModel(t, 100, &message, false)
	m, _ = press(t, m, runes("y")...)
	m, _ = press(t, m, tea.KeyMsg{Type: tea.KeyCtrlU})
	m, _ = press(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	assert.Equal(t, DecisionConfirmed, m.Decision())
	assert.Empty(t, message)
}

func TestMessageStep_WithoutMessageYApplies(t *testing.T) {
	m := messageModel(t, 100, nil, false)
	m, cmd := press(t, m, runes("y")...)
	assert.False(t, m.messageStep, "no message step when the message came with --message")
	assert.True(t, isQuit(cmd))
	assert.Equal(t, DecisionConfirmed, m.Decision())
}

func TestMessageStep_SimulateOnlyIgnoresY(t *testing.T) {
	message := "suggested"
	m := messageModel(t, 100, &message, true)
	m, cmd := press(t, m, runes("y")...)
	assert.False(t, m.messageStep)
	assert.False(t, isQuit(cmd))
}

func TestMessageStep_ShowsTheFullSummary(t *testing.T) {
	message := "suggested"
	m := messageModel(t, 40, &message, false)
	summary := m.planSummary()
	require.Greater(t, len(summary), 40, "the fixture summary is wider than the terminal")

	m, _ = press(t, m, runes("y")...)
	view := ansiRe.ReplaceAllString(m.View(), "")
	flat := strings.Join(strings.Fields(view), " ")
	assert.Contains(t, flat, strings.Join(strings.Fields(summary), " "), "the summary is wrapped, never cut")
	assert.Contains(t, view, "Message: suggested")
	assert.Contains(t, view, "enter")
	assert.Contains(t, view, "esc")
	assert.NotContains(t, view, "help", "? is text in the message, so no help hint is offered")
	assert.Equal(t, 32, len(strings.Split(m.View(), "\n")), "the view still fills the terminal exactly")
}

func TestMessageStep_LongMessageStaysInsideTheTerminal(t *testing.T) {
	message := ""
	m := messageModel(t, 60, &message, false)
	m, _ = press(t, m, runes("y")...)
	m, _ = press(t, m, runes(strings.Repeat("a long reason for this change ", 6))...)
	assert.LessOrEqual(t, lipgloss.Width(messageLine(t, m)), 60, "the message field scrolls inside the terminal")
	mm, _ := m.Update(tea.WindowSizeMsg{Width: 40, Height: 32})
	assert.LessOrEqual(t, lipgloss.Width(messageLine(t, mm.(Model))), 40, "and still after shrinking the terminal")
	mm, _ = mm.Update(tea.WindowSizeMsg{Width: 20, Height: 32})
	assert.LessOrEqual(t, lipgloss.Width(messageLine(t, mm.(Model))), 20, "and on a very narrow terminal")
}

func TestMessageStep_ShortTerminalKeepsFieldAndKeys(t *testing.T) {
	message := "suggested"
	m := New(theme.New("formae"), makeFixtureSim(), Options{Kind: KindApply, Mode: "reconcile", Message: &message})
	mm, _ := m.Update(tea.WindowSizeMsg{Width: 30, Height: 6})
	m, _ = press(t, mm.(Model), runes("y")...)
	view := ansiRe.ReplaceAllString(m.View(), "")
	assert.Equal(t, 6, len(strings.Split(view, "\n")))
	assert.Contains(t, view, "Message:")
	assert.Contains(t, view, "esc")
}

func messageLine(t *testing.T, m Model) string {
	t.Helper()
	for _, line := range strings.Split(m.View(), "\n") {
		if strings.Contains(ansiRe.ReplaceAllString(line, ""), "Message:") {
			return line
		}
	}
	t.Fatal("no message line in the view")
	return ""
}

func TestMessageStep_LongSuggestionFitsWhenTheStepOpens(t *testing.T) {
	message := strings.Repeat("Resolve production drift: absorb 3, revert 2 ", 4)
	m := messageModel(t, 60, &message, false)
	m, _ = press(t, m, runes("y")...)
	assert.LessOrEqual(t, lipgloss.Width(messageLine(t, m)), 60, "a long suggestion fits as soon as the step opens")
}

func TestMessageStep_TinyTerminalShowsTheStartOfTheSummary(t *testing.T) {
	message := "suggested"
	m := New(theme.New("formae"), makeFixtureSim(), Options{Kind: KindApply, Mode: "reconcile", Message: &message})
	mm, _ := m.Update(tea.WindowSizeMsg{Width: 30, Height: 5})
	m, _ = press(t, mm.(Model), runes("y")...)
	summary := m.planSummary()
	view := ansiRe.ReplaceAllString(m.View(), "")
	firstWord := strings.Fields(summary)[0]
	assert.Contains(t, view, firstWord, "the summary starts at its beginning")
	assert.Contains(t, view, "…", "a cut summary is marked as continuing")
	assert.Contains(t, view, "Message:")
	assert.Contains(t, view, "esc")
	assert.Equal(t, 5, len(strings.Split(view, "\n")))
}

func TestMessageStep_CtrlCAbortsWithoutRecording(t *testing.T) {
	message := "suggested"
	m := messageModel(t, 100, &message, false)
	m, _ = press(t, m, runes("y")...)
	m, _ = press(t, m, runes(" edited")...)
	m, cmd := press(t, m, tea.KeyMsg{Type: tea.KeyCtrlC})
	assert.True(t, isQuit(cmd), "ctrl+c quits from the message step")
	assert.Equal(t, DecisionAborted, m.Decision())
	assert.Equal(t, "suggested", message, "nothing is recorded on ctrl+c")
}

func TestMessageStep_YDoesNotOpenFromAckScreenOrHelp(t *testing.T) {
	message := "suggested"
	sim := makeFixtureSim()

	ack := New(theme.New("formae"), sim, Options{Kind: KindApply, Message: &message, Description: apimodel.Description{Text: "read me", Confirm: true}})
	mm, _ := ack.Update(tea.WindowSizeMsg{Width: 100, Height: 32})
	m, cmd := press(t, mm.(Model), runes("y")...)
	assert.False(t, m.messageStep, "y on the acknowledgment screen does nothing")
	assert.False(t, isQuit(cmd))

	m = messageModel(t, 100, &message, false)
	m, _ = press(t, m, runes("?")...)
	require.True(t, m.showHelp)
	m, _ = press(t, m, runes("y")...)
	assert.False(t, m.messageStep, "y while help is open does nothing")
}

func TestMessageStep_BlinkGoesToTheField(t *testing.T) {
	message := "suggested"
	m := messageModel(t, 100, &message, false)
	m, focus := press(t, m, runes("y")...)
	require.NotNil(t, focus, "opening the step starts the cursor blink")
	mm, next := m.Update(cursorBlinkMsg(t, focus))
	assert.True(t, mm.(Model).messageStep, "a blink message keeps the step open")
	assert.NotNil(t, next, "the field answers a blink with its next blink, so the message reached it")

	m, _ = press(t, mm.(Model), tea.KeyMsg{Type: tea.KeyEsc})
	mm, cmd := m.Update(cursorBlinkMsg(t, focus))
	assert.False(t, mm.(Model).messageStep)
	assert.Nil(t, cmd, "after esc a late blink message is ignored")
}

// cursorBlinkMsg runs the blink command once to obtain the message the field
// expects; it waits on the cursor's blink timer.
func cursorBlinkMsg(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	msg := cmd()
	require.NotNil(t, msg)
	return msg
}

func TestMessageStep_ResizeWithCursorInsideTheMessage(t *testing.T) {
	message := strings.Repeat("reason ", 9) // 63 characters
	m := messageModel(t, 100, &message, false)
	m, _ = press(t, m, runes("y")...)
	m, _ = press(t, m, tea.KeyMsg{Type: tea.KeyHome})
	m, _ = press(t, m, runes("x")...)

	mm, _ := m.Update(tea.WindowSizeMsg{Width: 40, Height: 32})
	m = mm.(Model)
	assert.LessOrEqual(t, lipgloss.Width(messageLine(t, m)), 40, "shrinking with the cursor mid-message keeps the field inside")
	assert.Equal(t, 1, m.message.Position(), "the cursor stays where it was")
	assert.Equal(t, "x"+message, m.message.Value(), "the text is kept")

	m, _ = press(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	assert.Equal(t, "x"+strings.Repeat("reason ", 9), message)
}

func TestMessageStep_NarrowShortTerminalKeepsTheSummaryStart(t *testing.T) {
	message := "suggested"
	m := New(theme.New("formae"), makeFixtureSim(), Options{Kind: KindApply, Mode: "reconcile", Message: &message})
	mm, _ := m.Update(tea.WindowSizeMsg{Width: 20, Height: 5})
	m, _ = press(t, mm.(Model), runes("y")...)
	view := ansiRe.ReplaceAllString(m.View(), "")
	assert.Contains(t, view, strings.Fields(m.planSummary())[0], "the summary still starts at its beginning")
	for _, line := range strings.Split(m.View(), "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), 20, "no step line wraps on a 20-column terminal")
	}
}

func TestMessageStep_NarrowTerminalShowsEveryCharacterOfTheSummary(t *testing.T) {
	// At 13 columns words such as "resource(s)," are longer than a row; they
	// wrap across rows rather than being cut.
	message := "suggested"
	m := New(theme.New("formae"), makeFixtureSim(), Options{Kind: KindApply, Mode: "reconcile", Message: &message})
	mm, _ := m.Update(tea.WindowSizeMsg{Width: 13, Height: 60})
	m, _ = press(t, mm.(Model), runes("y")...)
	got := m.renderMessageStep()
	for _, line := range strings.Split(got, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), 13, "every row fits")
	}
	shown := strings.ReplaceAll(strings.ReplaceAll(ansiRe.ReplaceAllString(got, ""), " ", ""), "\n", "")
	assert.Contains(t, shown, strings.ReplaceAll(m.planSummary(), " ", ""), "no character of the summary is lost")
}
