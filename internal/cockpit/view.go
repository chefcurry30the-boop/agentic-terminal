package cockpit

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

var (
	titleStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("63"))
	activeTab    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15")).Background(lipgloss.Color("62"))
	dimTab       = lipgloss.NewStyle().Foreground(lipgloss.Color("250"))
	selStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	aliveStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	deadStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	warnStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("214")) // amber: operator-paused
	blockedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("203")) // red-ish: conflict-paused
	dimStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	statusStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("230"))
	modeStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("111"))
	busTypeStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("39"))
)

// View renders the cockpit. Kept free of logic — it only formats the model's
// fields. The layout: header (title + tabs + summary), the active tab body, a
// status line, the compose bar, and a footer of keybind hints.
func (m Model) View() string {
	var b strings.Builder
	b.WriteString(m.header())
	b.WriteString("\n")
	b.WriteString(strings.Repeat("─", maxLine(m.width, 1)))
	b.WriteString("\n")
	b.WriteString(m.body())
	b.WriteString("\n")
	b.WriteString(strings.Repeat("─", maxLine(m.width, 1)))
	b.WriteString("\n")
	b.WriteString(m.statusLine())
	b.WriteString("\n")
	b.WriteString(m.composeBar())
	b.WriteString("\n")
	b.WriteString(m.footer())
	return b.String()
}

func (m Model) header() string {
	tabs := []string{"Fleet", "Leases", "Bus", "Files"}
	var parts []string
	for i, t := range tabs {
		if i == m.tab {
			parts = append(parts, activeTab.Render(" "+t+" "))
		} else {
			parts = append(parts, dimTab.Render(" "+t+" "))
		}
	}
	summary := dimStyle.Render(fmt.Sprintf(" alive:%d  leases:%d  agents:%d ", m.aliveCount(), len(m.leases), len(m.agents)))
	mode := modeStyle.Render(modeLabel(m.mode))
	return strings.Join([]string{titleStyle.Render("agentic"), strings.Join(parts, ""), summary, mode}, "  ")
}

func modeLabel(m mode) string {
	if m == modeInsert {
		return "[INSERT]"
	}
	return "[NORMAL]"
}

func (m Model) body() string {
	switch m.tab {
	case tabFleet:
		return m.fleetView()
	case tabLeases:
		return m.leasesView()
	case tabBus:
		return m.busView()
	case tabFiles:
		return m.filesView()
	}
	return ""
}

func (m Model) fleetView() string {
	if len(m.agents) == 0 {
		return dimStyle.Render("  no agents — press i, then: add claude <task>") + "\n"
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("  %-10s %-8s %-9s %-4s %-8s %s\n", "ID", "VENDOR", "STAGE", "STAT", "$COST", "TASK"))
	for i, a := range m.agents {
		cur := " "
		if i == m.selected && m.mode == modeNormal {
			cur = "▶"
		}
		row := fmt.Sprintf("%s %-10s %-8s %-9s %-4s %-8s %s",
			cur, shortID(a.ID), a.Vendor, a.Stage, statusMark(a), costStr(a.CostUSD), trunc(a.TaskTitle, 32))
		switch {
		case !a.Alive:
			b.WriteString(deadStyle.Render(row))
		case a.Paused:
			b.WriteString(warnStyle.Render(row)) // operator-paused: amber
		case a.ConflictPausedOn != "":
			b.WriteString(blockedStyle.Render(row)) // conflict-paused: red
		case i == m.selected && m.mode == modeNormal:
			b.WriteString(selStyle.Render(row))
		default:
			b.WriteString(aliveStyle.Render(row))
		}
		b.WriteString("\n")
	}
	// Protected-path policy line (MG #8): one line under the fleet so the
	// operator can see what's denied at the gate.
	if len(m.protected) > 0 {
		b.WriteString("\n")
		b.WriteString(dimStyle.Render("  protected: " + strings.Join(m.protected, "  ")))
		b.WriteString("\n")
	}
	return b.String()
}

func (m Model) leasesView() string {
	if len(m.leases) == 0 {
		return dimStyle.Render("  no active leases") + "\n"
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("  %-32s %s\n", "PATH", "HOLDER"))
	for _, l := range m.leases {
		waiters := ""
		if w, ok := m.waiters[l.Path]; ok && len(w) > 0 {
			waiters = dimStyle.Render(fmt.Sprintf("  blocked: %s", strings.Join(w, ", ")))
		}
		b.WriteString(fmt.Sprintf("  %-32s %s%s\n", trunc(l.Path, 32), shortID(l.AgentID), waiters))
	}
	return b.String()
}

func (m Model) busView() string {
	if len(m.bus) == 0 {
		return dimStyle.Render("  no bus events yet") + "\n"
	}
	var b strings.Builder
	n := len(m.bus)
	start := 0
	if n > busCap {
		start = n - busCap
	}
	for _, line := range m.bus[start:] {
		b.WriteString("  ")
		b.WriteString(prettyBusLine(line))
		b.WriteString("\n")
	}
	return b.String()
}

// prettyBusLine renders one JSONL bus line as "TYPE  agent  path/detail",
// falling back to the raw line if it is not valid bus JSON.
func prettyBusLine(line string) string {
	if line == "" {
		return ""
	}
	if line[0] != '{' {
		return line // synthetic note line (e.g. "(!) bus log not available")
	}
	var ev struct {
		Type    string `json:"type"`
		AgentID string `json:"agent_id"`
		Path    string `json:"path"`
		Detail  string `json:"detail"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return line
	}
	parts := []string{busTypeStyle.Render(pad(ev.Type, 12))}
	if ev.AgentID != "" {
		parts = append(parts, shortID(ev.AgentID))
	}
	if ev.Path != "" {
		parts = append(parts, ev.Path)
	}
	if ev.Detail != "" {
		parts = append(parts, dimStyle.Render(ev.Detail))
	}
	return strings.Join(parts, "  ")
}

// filesView renders the M9 #9 time-travel tab: the per-file timeline the
// operator requested via `file <path>` — a per-agent snapshot table (who holds
// the path at their last checkpoint, and at which blob) followed by the
// chronological bus-event timeline for that path. Read-only.
func (m Model) filesView() string {
	if m.fileHist == nil {
		return dimStyle.Render("  no file timeline yet — press i, then: file <path>") + "\n"
	}
	fh := m.fileHist
	var b strings.Builder
	b.WriteString(fmt.Sprintf("  %s  %s\n", titleStyle.Render("file timeline"), dimStyle.Render(fh.Path)))
	if len(fh.Snapshots) == 0 {
		b.WriteString(dimStyle.Render("  no checkpoints — nothing to time-travel yet") + "\n")
	} else {
		b.WriteString(fmt.Sprintf("  snapshots (%d agents):\n", len(fh.Snapshots)))
		for _, s := range fh.Snapshots {
			mark := deadStyle.Render("✗")
			blob := dimStyle.Render("-")
			if s.Present {
				mark = aliveStyle.Render("✓")
				if s.BlobSHA != "" {
					blob = dimStyle.Render(shortSHA(s.BlobSHA))
				}
			}
			b.WriteString(fmt.Sprintf("    %s %-14s ckpt %s  blob %s\n",
				mark, shortID(s.AgentID), shortSHA(s.Checkpoint), blob))
		}
	}
	if len(fh.Events) == 0 {
		b.WriteString(dimStyle.Render("  no bus events for this path") + "\n")
		return b.String()
	}
	b.WriteString(fmt.Sprintf("  timeline (%d events):\n", len(fh.Events)))
	for _, ev := range fh.Events {
		parts := []string{busTypeStyle.Render(pad(ev.Type, 13)), shortID(ev.AgentID)}
		if ev.Holder != "" {
			parts = append(parts, dimStyle.Render("held by "+shortID(ev.Holder)))
		}
		if ev.Detail != "" {
			parts = append(parts, dimStyle.Render(ev.Detail))
		}
		b.WriteString("    " + strings.Join(parts, "  ") + "\n")
	}
	return b.String()
}

func (m Model) statusLine() string {
	s := m.status
	if s == "" {
		s = "ready"
	}
	return statusStyle.Render(" " + s)
}

func (m Model) composeBar() string {
	if m.mode == modeNormal {
		return dimStyle.Render(" [NORMAL]  i=type  n=new  k=kill  p=pause  r=resume  P=pause-all  R=resume-all  1/2/3/4=tabs  Tab=window  q=quit")
	}
	return " " + m.input.View()
}

func (m Model) footer() string {
	return dimStyle.Render(" Enter=submit  Esc=normal  Tab=next window  Ctrl-C=quit  | add <vendor> <task>  kill <id>  attach <id>  pause <id>  resume <id>  pause-all  resume-all  file <path>")
}

// --- small format helpers --------------------------------------------------

func aliveMark(alive bool) string {
	if alive {
		return "●"
	}
	return "○"
}

// statusMark renders the per-agent state glyph for the STAT column (MG).
// Order of precedence: dead > operator-paused > conflict-paused > alive.
//   - ○  dead (not alive)
//   - ⏸  operator-paused (kill-switch or per-agent pause; resumes manually)
//   - ⚠  conflict-paused (auto-paused on a held path; resumes when released)
//   - ●  running
func statusMark(a Agent) string {
	if !a.Alive {
		return "○"
	}
	if a.Paused {
		return "⏸"
	}
	if a.ConflictPausedOn != "" {
		return "⚠"
	}
	return "●"
}

// costStr renders the live running cost as a fixed-width dollar string (MG #6).
// Sub-dollar spend shows two decimals; larger spend rounds to keep the column
// narrow. Empty when cost is zero/unknown so a fresh agent doesn't show "$0.00".
func costStr(usd float64) string {
	if usd <= 0 {
		return "-"
	}
	return fmt.Sprintf("$%.2f", usd)
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// shortSHA trims a git sha to 12 chars for a narrow column (M9 #9 Files tab).
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func pad(s string, n int) string {
	if len(s) >= n {
		return s[:n]
	}
	return s + strings.Repeat(" ", n-len(s))
}

func maxLine(a, b int) int {
	if a > b {
		return a
	}
	return b
}
