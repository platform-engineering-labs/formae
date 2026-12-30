// © 2025 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package simview

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	tui "github.com/platform-engineering-labs/formae/internal/cli/tui"
	"github.com/platform-engineering-labs/formae/internal/cli/tui/components"
	"github.com/platform-engineering-labs/formae/internal/cli/tui/theme"
	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
)

// ansiEscape matches ANSI SGR escape sequences for stripping display colors.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// Kind identifies the command kind for the simulation preview.
type Kind int

const (
	KindApply   Kind = iota
	KindDestroy Kind = iota
)

// Decision records the user's final choice.
type Decision int

const (
	DecisionAborted   Decision = iota
	DecisionConfirmed Decision = iota
)

// Options configures the simulation preview model.
type Options struct {
	// Message is the command message. When set, y opens the message step at the
	// bottom of the simulation: the full summary plus the editable message,
	// where enter applies and esc returns to the simulation. Nil means y
	// confirms directly (the message was given with --message, or none is
	// collected).
	Message      *string
	Kind         Kind
	Mode         string
	Source       string
	SimulateOnly bool
	Description  apimodel.Description
}

// screenKind identifies which screen is currently displayed.
type screenKind int

const (
	screenAck     screenKind = iota // description acknowledgment screen
	screenPreview screenKind = iota // main simulation preview
)

// navLineKind classifies a navigable line.
type navLineKind int

const (
	navRow navLineKind = iota
)

// navLine is one cursor position in the flat navigable list.
type navLine struct {
	kind    navLineKind
	rowKind rowKind
	rowKey  string
}

// simviewChromeLines is the total fixed lines consumed by header + summary + footer.
//
//	HeaderBar: 2 lines (content + bottom border)
//	Summary line: 1 line
//	FooterBar: 2 lines (top border + content)
const simviewChromeLines = 5

// Column index constants for simview sort highlighting.
const (
	colOp    = 0
	colLabel = 1
	colType  = 2
	colStack = 3
)

// Model is the bubbletea model for the interactive simulation preview table.
type Model struct {
	th       *theme.Theme
	opts     Options
	warnings []string
	cmd      apimodel.Command // stored for footer delegation to components.PromptForOperations
	groups   []simGroup
	cursor   int
	sortHi   map[rowKind]int
	sortCol  map[rowKind]int
	sortDir  map[rowKind]components.SortDirection
	keys     tui.KeyMap
	expanded map[string]bool // keyed by simRow.key

	screen   screenKind
	decision Decision
	vp       viewport.Model
	width    int
	height   int
	showHelp bool

	// messageStep is the confirm step entered with y when a message is
	// collected; message edits the command message there.
	messageStep bool
	message     textinput.Model
}

// New builds a simview Model from a Simulation and Options.
func New(th *theme.Theme, sim *apimodel.Simulation, opts Options) Model {
	groups := buildSimGroups(&sim.Command)
	vp := viewport.New(80, 20)

	// Start on ack screen if the description requires confirmation.
	initialScreen := screenPreview
	if opts.Description.Confirm && opts.Description.Text != "" {
		initialScreen = screenAck
	}

	return Model{
		th:       th,
		opts:     opts,
		cmd:      sim.Command,
		warnings: append([]string(nil), sim.Warnings...),
		groups:   groups,
		cursor:   0,
		sortHi: map[rowKind]int{
			kindTarget:   colOp,
			kindStack:    colOp,
			kindPolicy:   colOp,
			kindResource: colOp,
		},
		sortCol: map[rowKind]int{
			kindTarget:   colOp,
			kindStack:    colOp,
			kindPolicy:   colOp,
			kindResource: colOp,
		},
		sortDir: map[rowKind]components.SortDirection{
			kindTarget:   components.SortAsc,
			kindStack:    components.SortAsc,
			kindPolicy:   components.SortAsc,
			kindResource: components.SortAsc,
		},
		keys:     tui.DefaultKeyMap(),
		screen:   initialScreen,
		decision: DecisionAborted,
		vp:       vp,
		expanded: make(map[string]bool),
	}
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd {
	return nil
}

// Decision returns the user's final decision.
func (m Model) Decision() Decision {
	return m.decision
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		vpH := max(m.height-simviewChromeLines, 1)
		m.vp = viewport.New(m.width, vpH)
		if m.messageStep {
			// Rebuild the field at the new width, keeping its text and cursor.
			// The field only recomputes its visible window when the cursor
			// leaves it, so changing Width in place can leave the whole text
			// shown on a narrower terminal.
			value, pos := m.message.Value(), m.message.Position()
			m.message = newMessageInput(m.th, value, m.messageWidth())
			m.message.SetCursor(pos)
			focus := m.message.Focus()
			return m, focus
		}
		return m, nil

	case tea.KeyMsg:
		// ctrl+c is a global escape hatch — quits in all states.
		if msg.Type == tea.KeyCtrlC {
			m.decision = DecisionAborted
			return m, tea.Quit
		}

		// Message step: every key edits the message except enter (apply) and
		// esc (back to the simulation), so y, n, q and ? are plain text here.
		if m.messageStep {
			switch msg.Type {
			case tea.KeyEnter:
				*m.opts.Message = m.message.Value()
				m.decision = DecisionConfirmed
				return m, tea.Quit
			case tea.KeyEsc:
				m.messageStep = false
				m.message.Blur()
				return m, nil
			}
			var cmd tea.Cmd
			m.message, cmd = m.message.Update(msg)
			return m, cmd
		}

		// Ack screen: only enter (proceed) and q/esc (abort).
		if m.screen == screenAck {
			if msg.Type == tea.KeyEnter {
				m.screen = screenPreview
				return m, nil
			}
			if msg.String() == "q" || msg.Type == tea.KeyEsc {
				m.decision = DecisionAborted
				return m, tea.Quit
			}
			// All other keys ignored on ack screen.
			return m, nil
		}

		// Help overlay is modal: esc closes it, ? toggles it, all other keys are
		// swallowed (except ctrl+c handled above).
		if m.showHelp {
			if msg.Type == tea.KeyEsc || (msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && msg.Runes[0] == '?') {
				m.showHelp = false
			}
			// Swallow every key while overlay is open (including the close keys —
			// they only close the overlay, they do not act on the underlying view).
			return m, nil
		}

		// ? opens the help overlay.
		if msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && msg.Runes[0] == '?' {
			m.showHelp = true
			return m, nil
		}

		// Preview screen quit keys.
		if msg.String() == "q" || msg.Type == tea.KeyEsc {
			m.decision = DecisionAborted
			return m, tea.Quit
		}
		// n aborts — the other half of the y/n confirm pattern.
		if msg.String() == "n" {
			m.decision = DecisionAborted
			return m, tea.Quit
		}
		// y confirms — unless SimulateOnly (then y is a no-op). When a message is
		// collected, y opens the message step instead and enter there applies.
		if msg.String() == "y" {
			if !m.opts.SimulateOnly {
				if m.opts.Message != nil {
					m.message = newMessageInput(m.th, *m.opts.Message, m.messageWidth())
					m.messageStep = true
					focus := m.message.Focus()
					return m, focus
				}
				m.decision = DecisionConfirmed
				return m, tea.Quit
			}
			// SimulateOnly: y is silently ignored.
			return m, nil
		}

		nav := m.navLines()
		total := len(nav)

		switch {
		case key.Matches(msg, m.keys.Up):
			if m.cursor > 0 {
				m.cursor--
			}

		case key.Matches(msg, m.keys.Down):
			if m.cursor < total-1 {
				m.cursor++
			}

		case key.Matches(msg, m.keys.PageUp):
			m.cursor -= m.vp.Height
			if m.cursor < 0 {
				m.cursor = 0
			}

		case key.Matches(msg, m.keys.PageDown):
			m.cursor += m.vp.Height
			if m.cursor >= total {
				m.cursor = total - 1
			}
			if m.cursor < 0 {
				m.cursor = 0
			}

		case msg.Type == tea.KeyLeft || key.Matches(msg, m.keys.Left):
			rk := m.cursorRowKind()
			cols := validSimSortCols(rk)
			hi := m.sortHi[rk]
			idx := simSortColIndex(cols, hi)
			idx = (idx - 1 + len(cols)) % len(cols)
			m.sortHi[rk] = cols[idx]

		case msg.Type == tea.KeyRight || key.Matches(msg, m.keys.Right):
			rk := m.cursorRowKind()
			cols := validSimSortCols(rk)
			hi := m.sortHi[rk]
			idx := simSortColIndex(cols, hi)
			idx = (idx + 1) % len(cols)
			m.sortHi[rk] = cols[idx]

		case key.Matches(msg, m.keys.Sort):
			rk := m.cursorRowKind()
			hi := m.sortHi[rk]
			act := m.sortCol[rk]
			dir := m.sortDir[rk]
			if act == hi {
				if dir == components.SortAsc {
					m.sortDir[rk] = components.SortDesc
				} else {
					m.sortDir[rk] = components.SortAsc
				}
			} else {
				m.sortCol[rk] = hi
				m.sortDir[rk] = components.SortAsc
			}
			// Capture the selected row before re-sorting so the cursor can follow it
			// instead of snapping to the top of the list (the first target row).
			var selKey string
			if m.cursor >= 0 && m.cursor < len(nav) && nav[m.cursor].kind == navRow {
				selKey = nav[m.cursor].rowKey
			}
			g := m.groupForKind(rk)
			if g != nil {
				sortRows(g.rows, modelColToDataCol(m.sortCol[rk]), m.sortDir[rk])
			}
			// Re-find the previously-selected row in the re-sorted list; fall back to
			// the top only if it can no longer be found.
			m.cursor = 0
			if selKey != "" {
				for i, ln := range m.navLines() {
					if ln.kind == navRow && ln.rowKey == selKey {
						m.cursor = i
						break
					}
				}
			}

		case key.Matches(msg, m.keys.Enter) || msg.Type == tea.KeySpace:
			if m.cursor >= 0 && m.cursor < total {
				line := nav[m.cursor]
				if line.kind == navRow {
					// Toggle card expansion by row key.
					if m.expanded[line.rowKey] {
						delete(m.expanded, line.rowKey)
					} else {
						m.expanded[line.rowKey] = true
					}
				}
			}
		}

	default:
		// Cursor blink and other input messages belong to the message field.
		if m.messageStep {
			var cmd tea.Cmd
			m.message, cmd = m.message.Update(msg)
			return m, cmd
		}
	}

	return m, nil
}

// messageWidth is the visible width of the message field, kept on the model so
// the field scrolls long text instead of running past the terminal edge.
func (m Model) messageWidth() int {
	return max(m.width-lipgloss.Width("Message: ")-6, 1)
}

// newMessageInput builds the message field of the message step, prefilled with
// the current (suggested or previously edited) message.
func newMessageInput(th *theme.Theme, value string, width int) textinput.Model {
	ti := textinput.New()
	// Width first: SetValue and CursorEnd compute the visible window from it.
	ti.Width = width
	ti.Prompt = "Message: "
	ti.PromptStyle = lipgloss.NewStyle().Foreground(th.Palette.TextPrimary).Bold(true)
	ti.TextStyle = lipgloss.NewStyle().Foreground(th.Palette.TextPrimary)
	ti.Cursor.Style = lipgloss.NewStyle().Foreground(th.Palette.SecondaryAccent)
	ti.Placeholder = "optional"
	ti.PlaceholderStyle = lipgloss.NewStyle().Foreground(th.Palette.TextSubtle)
	ti.SetValue(value)
	ti.CursorEnd()
	return ti
}

// View implements tea.Model and produces exactly m.height lines.
func (m Model) View() string {
	if m.width == 0 || m.height == 0 {
		return ""
	}

	if m.screen == screenAck {
		return m.viewAck()
	}
	if m.showHelp {
		return components.HelpOverlay(m.th, m.width, m.height, simHelpGroups())
	}
	return m.viewPreview()
}

// viewAck renders the description acknowledgment screen (exactly m.height lines).
func (m Model) viewAck() string {
	header := components.HeaderBarBranded(m.th, m.headerCommand(), m.headerRight(), m.width)
	footer := components.FooterBar(m.th, m.width, ackFooterHints(), "")

	// The viewport body contains the description panel + enter prompt.
	vpH := max(m.height-simviewChromeLines, 1)
	m.vp.Width = m.width
	m.vp.Height = vpH

	p := m.th.Palette
	enterStyle := lipgloss.NewStyle().Foreground(p.TextPrimary)
	subtleStyle := lipgloss.NewStyle().Foreground(p.TextSubtle)

	// Word-wrap description text to panel inner width.
	// Panel: 2 outer indent + NormalBorder(1 left +1 right) + 1 padding each side = 6 total.
	innerW := m.width - 6
	if innerW < 20 {
		innerW = 20
	}
	wrapped := wrapText(m.opts.Description.Text, innerW)
	panelContent := wrapped
	panelW := m.width - 4 // total width minus 2 indent on each side
	if panelW < 24 {
		panelW = 24
	}
	panel := lipgloss.NewStyle().
		Foreground(p.TextPrimary). // description text: readable body color, not the border color
		Border(lipgloss.NormalBorder()).
		BorderForeground(p.Border). // Border role (bumped to a visible shade in the palette)
		Padding(0, 1).
		Width(panelW - 2). // -2 for borders
		Render(panelContent)

	var bodyBuf strings.Builder
	bodyBuf.WriteString("\n")
	// Indent panel by 2 spaces
	for _, pl := range strings.Split(panel, "\n") {
		bodyBuf.WriteString("  " + pl + "\n")
	}
	bodyBuf.WriteString("\n")
	bodyBuf.WriteString("  " + enterStyle.Render("Press enter to continue...") + "\n")
	bodyBuf.WriteString("\n")
	bodyBuf.WriteString("  " + subtleStyle.Render("(simulation output follows after acknowledgment)") + "\n")

	m.vp.SetContent(bodyBuf.String())

	// Use an empty string for the summary placeholder line to match chrome.
	summaryLine := ""

	parts := header + "\n" + summaryLine + "\n" + m.vp.View() + "\n" + footer
	lines := strings.Split(parts, "\n")
	for len(lines) < m.height {
		lines = append(lines, "")
	}
	if len(lines) > m.height {
		lines = lines[:m.height]
	}
	return strings.Join(lines, "\n")
}

// viewPreview renders the main simulation preview (exactly m.height lines).
func (m Model) viewPreview() string {
	header := components.HeaderBarBranded(m.th, m.headerCommand(), m.headerRight(), m.width)
	summaryLine := "  " + m.renderSummaryCounts()
	footer := m.renderFooter()

	// Compute chrome line count dynamically: header(2) + summary(1) + footer(variable).
	footerLines := strings.Count(footer, "\n") + 1
	chromeLines := 3 + footerLines // header(2) + summary(1) + footer
	vpH := max(m.height-chromeLines, 1)
	m.vp.Width = m.width
	m.vp.Height = vpH

	body, cursorLine := m.renderBody()
	m.vp.SetContent(body)

	// Scroll to keep cursor in view.
	if cursorLine < m.vp.YOffset {
		m.vp.YOffset = cursorLine
	}
	if cursorLine >= m.vp.YOffset+vpH {
		m.vp.YOffset = cursorLine - vpH + 1
	}

	parts := header + "\n" + summaryLine + "\n" + m.vp.View() + "\n" + footer
	lines := strings.Split(parts, "\n")
	for len(lines) < m.height {
		lines = append(lines, "")
	}
	if len(lines) > m.height {
		if m.messageStep {
			// The message step is the decision itself: on a terminal too short
			// for everything, keep the summary, field and keys, not the header.
			lines = lines[len(lines)-m.height:]
		} else {
			lines = lines[:m.height]
		}
	}
	return strings.Join(lines, "\n")
}

// headerCommand returns the command verb shown (in the brand accent) after the
// white "formae" wordmark in the header: "apply" or "destroy".
func (m Model) headerCommand() string {
	if m.opts.Kind == KindDestroy {
		return "destroy"
	}
	// Show the mode (reconcile/patch) next to the verb so it's visible at a
	// glance on the apply plan. Destroy has no mode.
	if m.opts.Mode != "" {
		return "apply (" + m.opts.Mode + ")"
	}
	return "apply"
}

// headerRight returns the header's right-side text: the source (file or origin)
// when set. The mode is shown next to the command verb (see headerCommand).
func (m Model) headerRight() string {
	return m.opts.Source
}

// navLines computes the flat navigable list given current pagination state.
func (m Model) navLines() []navLine {
	var lines []navLine
	for _, g := range m.groups {
		for _, r := range g.rows {
			lines = append(lines, navLine{
				kind:    navRow,
				rowKind: g.kind,
				rowKey:  r.key,
			})
		}
	}
	return lines
}

// groupForKind returns a pointer to the group with the given rowKind.
func (m Model) groupForKind(k rowKind) *simGroup {
	for i := range m.groups {
		if m.groups[i].kind == k {
			return &m.groups[i]
		}
	}
	return nil
}

// cursorRowKind returns the rowKind of the group the cursor is in.
func (m Model) cursorRowKind() rowKind {
	nav := m.navLines()
	if m.cursor >= 0 && m.cursor < len(nav) {
		return nav[m.cursor].rowKind
	}
	return kindResource
}

// simHelpGroups returns the per-view binding table for the HelpOverlay.
// Bindings reflect simview's actual key handling per the design spec.
func simHelpGroups() []components.HelpGroup {
	return []components.HelpGroup{
		{
			Title: "Navigate",
			Hints: []components.KeyHint{
				{Key: "↑↓", Desc: "select"},
				{Key: "→ ←", Desc: "column"},
				{Key: "PgUp/PgDn", Desc: "page"},
			},
		},
		{
			Title: "Actions",
			Hints: []components.KeyHint{
				{Key: "space", Desc: "expand"},
				{Key: "s", Desc: "sort"},
				{Key: "y", Desc: "confirm"},
				{Key: "n", Desc: "abort"},
			},
		},
		{
			Title: "General",
			Hints: []components.KeyHint{
				{Key: "q", Desc: "abort"},
				{Key: "?", Desc: "close help"},
			},
		},
	}
}

// footerHints returns the key hints for the preview footer bar (with y confirm).
func footerHints() []components.KeyHint {
	// No "y: confirm" or "q: abort" here — both actions live in the confirm bar
	// above the footer ("press y … · n to abort"), so repeating them (and showing
	// a second abort key) would be redundant and conflicting. q/esc still abort.
	// enter is the universal "open the selected item" key (it drills into a detail
	// screen in the list views and toggles inline expand here); space is an alias
	// that also expands, but the footer advertises enter for cross-view
	// consistency.
	return []components.KeyHint{
		{Key: "↑↓", Desc: "select"},
		{Key: "→←", Desc: "column"},
		{Key: "enter", Desc: "expand"},
		{Key: "s", Desc: "sort"},
	}
}

// simulateFooterHints returns the key hints for the simulate-only footer. Unlike
// the confirm case (where the attention bar itself shows "n to abort"), simulate
// mode has no y/n prompt, so the footer must advertise how to leave — hence the
// explicit "q: quit".
func simulateFooterHints() []components.KeyHint {
	return append(footerHints(), components.KeyHint{Key: "q", Desc: "quit"})
}

// ackFooterHints returns key hints for the ack screen.
func ackFooterHints() []components.KeyHint {
	return []components.KeyHint{
		{Key: "enter", Desc: "continue"},
		{Key: "q", Desc: "abort"},
	}
}

// renderFooter renders the footer with variant text based on Options.
// SimulateOnly → FooterBar with no action hints + "simulation only" right label (?: help present).
// KindDestroy with cascades → multi-line warning + confirm paragraph (border, no hint bar).
// Otherwise → FooterBar with action hints + PromptForOperations-style confirm right label.
func (m Model) renderFooter() string {
	if m.opts.SimulateOnly {
		// Reuse the prominent attention bar (like the confirm bar) so the
		// "simulation only" notice catches the eye instead of hiding as a subtle
		// line in the footer, and keep the standard nav key hints below it (the
		// simulate footer previously showed none).
		return m.renderSimulateBar() + "\n" + components.FooterBar(m.th, m.width, simulateFooterHints(), "")
	}

	if m.messageStep {
		return m.renderMessageStep()
	}

	// A confirm is required: draw a prominent, full-width confirm bar (attention
	// colour) directly above the standard key-hint footer. The bar carries the
	// operation summary and the y/n call to action; the footer keeps only
	// navigation hints (no redundant "y: confirm").
	return m.renderConfirmBar() + "\n" + components.FooterBar(m.th, m.width, footerHints(), "")
}

// renderMessageStep renders the bottom of the simulation after y when a message
// is collected: the full operation summary, wrapped rather than truncated so
// what the command will do is always readable, then the message field, then
// the keys that finish the decision.
func (m Model) renderMessageStep() string {
	bg := confirmBarBg(m.th, m.groups)
	barStyle := lipgloss.NewStyle().
		Background(bg).
		Foreground(lipgloss.AdaptiveColor{Light: "#1A1A1A", Dark: "#1A1A1A"}).
		Bold(true).
		Width(m.width)
	hints := []components.KeyHint{
		{Key: "enter", Desc: "apply"},
		{Key: "esc", Desc: "back"},
	}
	if m.opts.Kind == KindDestroy {
		hints[0].Desc = "destroy"
	}
	// No "?: help" here: every key but enter and esc is text in the message.
	footer := components.FooterBarWithoutHelp(m.th, m.width, hints)
	summaryLines := strings.Split(wrapBreakingWords(m.planSummary(), max(m.width-4, 1)), "\n")
	// The field and keys always stay visible. On a terminal too short for the
	// whole summary, show its beginning and mark that it continues rather than
	// cutting it silently.
	if room := max(m.height-1-(strings.Count(footer, "\n")+1), 1); len(summaryLines) > room {
		summaryLines = summaryLines[:room]
		summaryLines[room-1] = components.Truncate(summaryLines[room-1]+" …", max(m.width-4, 1))
	}
	var bar []string
	for _, line := range summaryLines {
		bar = append(bar, barStyle.Render("  "+line))
	}
	return strings.Join(bar, "\n") + "\n  " + m.message.View() + "\n" + footer
}

// confirmBarBg resolves the confirmation bar's background color from the
// theme's ConfirmationBar.Color behavior toggle. "brand" always uses the
// SecondaryAccent brand color; "severity" reflects the most severe operation
// present across groups (delete/replace > update > create-only).
func confirmBarBg(th *theme.Theme, groups []simGroup) lipgloss.AdaptiveColor {
	if th.ConfirmationBar.Color != "severity" {
		return th.Palette.SecondaryAccent // brand
	}
	counts := opCounts(groups)
	switch {
	case counts[opDelete] > 0 || counts[opReplace] > 0:
		return th.Palette.Error
	case counts[opUpdate] > 0:
		return th.Palette.OpUpdate
	default:
		return th.Palette.Done
	}
}

// renderConfirmBar renders the full-width, attention-drawing confirmation bar
// shown above the footer when the plan awaits a y/n decision. Its background
// follows the theme (brand or severity, see confirmBarBg) with bold white
// text for both apply and destroy — the verb in the message distinguishes
// them.
func (m Model) renderConfirmBar() string {
	verb := "apply"
	if m.opts.Kind == KindDestroy {
		verb = "destroy"
	}
	return m.attentionBar(confirmBarBg(m.th, m.groups), m.planSummary(), fmt.Sprintf("press y to %s · n to abort", verb))
}

// renderSimulateBar draws the same full-width attention bar as the confirm bar,
// but coloured with the theme Warning role and reading the simulation notice in
// place of the y/n prompt, so simulate mode stands out instead of hiding a
// subtle line in the footer.
func (m Model) renderSimulateBar() string {
	return m.attentionBar(m.th.Palette.Warning, m.planSummary(), "simulation only — command will not continue")
}

// planSummary is the one-line operation summary shown on the left of the
// attention bar, shared by the confirm and simulate bars. PromptForOperations
// labels targets/stacks/policies correctly and joins with "and"; we strip its
// ANSI and trailing "Do you want to continue?" framing down to one line. For
// cascading destroys the cascade count is made explicit (the full "why" stays
// in the body warning panel).
func (m Model) planSummary() string {
	summary := "Review the simulation above"
	if raw := components.PromptForOperations(m.th, &m.cmd); raw != "" {
		stripped := ansiEscape.ReplaceAllString(raw, "")
		s := strings.SplitN(stripped, "\n\n", 2)[0]
		s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
		if s != "" {
			summary = s
		}
	}
	if m.opts.Kind == KindDestroy {
		if total, cascade := countDestroyResources(m.groups); cascade > 0 {
			summary = fmt.Sprintf("Deleting %d resource(s), %d by cascade (dependents)", total, cascade)
		}
	}
	return summary
}

// attentionBar renders a full-width, bold, background-coloured bar with a
// summary on the left and an action/notice on the right, truncated to fit one
// line at the current width.
func (m Model) attentionBar(bg lipgloss.AdaptiveColor, summary, action string) string {
	indent := "  "
	tail := action + "  "

	avail := m.width - lipgloss.Width(indent) - lipgloss.Width(tail) - 3
	if avail < 10 {
		avail = 10
	}
	summary = components.Truncate(summary, avail)

	left := indent + summary
	content := left + components.PadBetween(m.width, left, tail) + tail

	return lipgloss.NewStyle().
		Background(bg).
		Foreground(lipgloss.AdaptiveColor{Light: "#1A1A1A", Dark: "#1A1A1A"}).
		Bold(true).
		Render(content)
}

// countDestroyResources returns total delete count and cascade delete count
// across all resource groups.
func countDestroyResources(groups []simGroup) (total, cascades int) {
	for _, g := range groups {
		if g.kind != kindResource {
			continue
		}
		for _, r := range g.rows {
			if r.op == opDelete {
				total++
				if r.cascade {
					cascades++
				}
			}
		}
	}
	return
}

// wrapText wraps plain text to maxWidth runes per line, breaking at spaces.
func wrapText(text string, maxWidth int) string {
	if maxWidth <= 0 {
		return text
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return text
	}
	var lines []string
	line := ""
	for _, w := range words {
		if line == "" {
			line = w
			continue
		}
		candidate := line + " " + w
		if len([]rune(candidate)) <= maxWidth {
			line = candidate
		} else {
			lines = append(lines, line)
			line = w
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// validSimSortCols returns the valid sort column indexes for a rowKind.
func validSimSortCols(k rowKind) []int {
	switch k {
	case kindPolicy:
		return []int{colOp, colLabel, colType, colStack}
	case kindResource:
		return []int{colOp, colLabel, colType}
	default:
		return []int{colOp, colLabel}
	}
}

// simSortColIndex returns the index of col in cols, or 0 if not found.
func simSortColIndex(cols []int, col int) int {
	for i, c := range cols {
		if c == col {
			return i
		}
	}
	return 0
}

// modelColToDataCol maps model column constants to data.go sortRows column indexes.
// Model: colOp=0, colLabel=1, colType=2, colStack=3
// Data:  0=label, 1=op(word), 2=type, 3=stack
func modelColToDataCol(col int) int {
	switch col {
	case colOp:
		return 1
	case colLabel:
		return 0
	case colType:
		return 2
	case colStack:
		return 3
	}
	return 0
}

// wrapBreakingWords wraps like wrapText but also splits a word longer than a
// row across rows, so every row fits and nothing of the text is cut.
func wrapBreakingWords(text string, maxWidth int) string {
	var words []string
	for _, w := range strings.Fields(text) {
		r := []rune(w)
		for len(r) > maxWidth {
			words = append(words, string(r[:maxWidth]))
			r = r[maxWidth:]
		}
		words = append(words, string(r))
	}
	return wrapText(strings.Join(words, " "), maxWidth)
}
