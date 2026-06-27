package cockpit

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

const (
	tabFleet  = 0
	tabLeases = 1
	tabBus    = 2
	tabFiles  = 3

	busCap = 200 // max lines kept in the Bus tab

	pollInterval = 500 * time.Millisecond
)

type mode int

const (
	modeInsert mode = iota // compose bar focused; type commands, Enter submits
	modeNormal             // single-key shortcuts (vim-like): n/k/q/Tab/digits
)

// Model is the bubbletea model for the cockpit. It is constructed once via
// NewModel; bubbletea copies it per Update, so fields mutated in Update must be
// reassigned on the returned model (maps/slices are ref types and mutate in
// place, but value fields like mode/tab/selected must be set on the copy).
type Model struct {
	client    *Client
	addr      string
	repo      string
	panesPath string

	tab      int
	mode     mode
	selected int

	agents    []Agent
	leases    []Lease
	waiters   map[string][]string
	bus       []string
	panes     paneMap
	protected []string     // MG #8: protected-path policy patterns (for display)
	fileHist  *FileHistory // M9 #9: last-requested per-file timeline (Files tab)

	input  textinput.Model
	status string

	width  int
	height int

	busCh   chan string
	busStop context.CancelFunc
}

// NewModel builds the cockpit model, loads the persisted panes map, and starts
// the bus-tail goroutine. addr is the coordinator "host:port"; repo is the repo
// root (where .agentic/ lives). The caller runs this with tea.NewProgram.
func NewModel(addr, repo string) Model {
	c := NewClient(addr)
	m := Model{
		client:    c,
		addr:      addr,
		repo:      repo,
		panesPath: filepath.Join(repo, ".agentic", "panes.json"),
		panes:     loadPanes(filepath.Join(repo, ".agentic", "panes.json")),
		busCh:     make(chan string, 64),
	}
	m.input = textinput.Model{}
	m.input.Placeholder = "add claude <task>  /  kill <id>  /  attach <id>  /  q"
	m.input.Prompt = "> "
	m.input.Focus()
	ctx, cancel := context.WithCancel(context.Background())
	m.busStop = cancel
	go tailBus(ctx, filepath.Join(repo, ".agentic", "bus.jsonl"), func(line string) {
		// ctx-aware send: on quit (m.busStop()) the channel stops being drained,
		// so an unguarded send would park this goroutine forever. Fall through on
		// ctx.Done so the tail exits cleanly instead of leaking.
		select {
		case m.busCh <- line:
		case <-ctx.Done():
		}
	})
	return m
}

// Init kicks off the polling tick and the bus-line waiter.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.tick(), waitForBusLine(m.busCh))
}

// --- messages -------------------------------------------------------------

type tickMsg time.Time

type dataMsg struct {
	agents    []Agent
	leases    []Lease
	waiters   map[string][]string
	protected []string
	err       error
}

type busLineMsg string
type statusMsg string

// fileHistoryMsg carries the result of a `file <path>` lookup for the Files tab
// (M9 #9). fh is nil on error, with err set; the Files tab shows the error.
type fileHistoryMsg struct {
	fh  *FileHistory
	err error
}

// --- commands (tea.Cmd factories) -----------------------------------------

func (m Model) tick() tea.Cmd {
	return tea.Tick(pollInterval, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func fetchDataCmd(client *Client) tea.Cmd {
	return func() tea.Msg {
		a, prot, err := client.Agents()
		if err != nil {
			return dataMsg{err: err}
		}
		l, w, err := client.Leases()
		if err != nil {
			return dataMsg{agents: a, protected: prot, err: err}
		}
		return dataMsg{agents: a, leases: l, waiters: w, protected: prot}
	}
}

// --- MG guardrail command factories (pause/resume/kill-switch) ------------

// runPauseCmd / runResumeCmd / runPauseAllCmd / runResumeAllCmd return the
// outcome of an operator-guardrail action as a statusMsg so Update can set the
// status line; the statusMsg handler also triggers a fleet refresh so the new
// paused/running state shows immediately.
func runPauseCmd(client *Client, agentID string) tea.Cmd {
	return func() tea.Msg {
		if err := client.Pause(agentID); err != nil {
			return statusMsg("pause " + shortID(agentID) + ": " + err.Error())
		}
		return statusMsg("paused " + shortID(agentID))
	}
}

func runResumeCmd(client *Client, agentID string) tea.Cmd {
	return func() tea.Msg {
		if err := client.Resume(agentID); err != nil {
			return statusMsg("resume " + shortID(agentID) + ": " + err.Error())
		}
		return statusMsg("resumed " + shortID(agentID))
	}
}

func runPauseAllCmd(client *Client) tea.Cmd {
	return func() tea.Msg {
		if err := client.PauseAll(); err != nil {
			return statusMsg("pause-all: " + err.Error())
		}
		return statusMsg("paused all agents (kill-switch)")
	}
}

func runResumeAllCmd(client *Client) tea.Cmd {
	return func() tea.Msg {
		if err := client.ResumeAll(); err != nil {
			return statusMsg("resume-all: " + err.Error())
		}
		return statusMsg("resumed all agents")
	}
}

// runFileHistoryCmd fetches the per-file timeline for path (M9 #9 time-travel)
// so the Files tab can render it. Read-only.
func runFileHistoryCmd(client *Client, path string) tea.Cmd {
	return func() tea.Msg {
		fh, err := client.FileHistory(path)
		if err != nil {
			return fileHistoryMsg{err: err}
		}
		return fileHistoryMsg{fh: fh}
	}
}

// waitForBusLine blocks on the bus channel and returns the next line as a
// busLineMsg. When the channel is closed (bus tail stopped) it returns nil,
// which bubbletea ignores — the cockpit keeps running, just no new bus lines.
func waitForBusLine(ch <-chan string) tea.Cmd {
	return func() tea.Msg {
		line, ok := <-ch
		if !ok {
			return nil
		}
		return busLineMsg(line)
	}
}

// --- Update ---------------------------------------------------------------

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case tickMsg:
		return m, tea.Batch(m.tick(), fetchDataCmd(m.client))

	case dataMsg:
		if msg.err != nil {
			m.status = "coordinator unreachable: " + msg.err.Error()
			return m, nil
		}
		m.agents = msg.agents
		m.leases = msg.leases
		m.waiters = msg.waiters
		m.protected = msg.protected
		// Clamp the cursor to the (possibly shrunk) fleet. When an agent is
		// killed/reaped, the list shrinks below m.selected and the cursor would
		// otherwise point past the end — fleetView never reaches i==selected,
		// selectedID() returns false, and p/r say "no agent selected" until the
		// operator arrows back. Mirror the inline clamp the k handler does.
		if m.selected >= len(msg.agents) {
			m.selected = len(msg.agents) - 1
		}
		if m.selected < 0 {
			m.selected = 0
		}
		// Drop panes entries for agents the coordinator no longer knows about.
		// tmux reuses window indices, so a stale panes[A→3] mapping would make a
		// later `kill A` close window 3 — which by then belongs to a different
		// agent. Prune to the live set so kills always target the right window.
		live := make(map[string]struct{}, len(msg.agents))
		for _, a := range msg.agents {
			live[a.ID] = struct{}{}
		}
		pruned := false
		for id := range m.panes {
			if _, ok := live[id]; !ok {
				delete(m.panes, id)
				pruned = true
			}
		}
		if pruned {
			_ = m.panes.save(m.panesPath)
		}
		// Don't blank a just-set action status (e.g. "started X in window Y") on
		// a successful poll — the fetch is a fast loopback call that would erase
		// the confirmation in a few ms. Errors are set explicitly above.
		return m, nil

	case busLineMsg:
		line := string(msg)
		m.bus = append(m.bus, line)
		if len(m.bus) > busCap {
			m.bus = m.bus[len(m.bus)-busCap:]
		}
		return m, waitForBusLine(m.busCh)

	case addResultMsg:
		if msg.ok {
			m.panes[msg.agentID] = msg.window
			_ = m.panes.save(m.panesPath)
		}
		m.status = msg.status
		return m, fetchDataCmd(m.client) // refresh fleet immediately

	case killResultMsg:
		delete(m.panes, msg.agentID)
		_ = m.panes.save(m.panesPath)
		m.status = msg.status
		return m, fetchDataCmd(m.client)

	case attachResultMsg:
		m.status = msg.status
		return m, nil

	case statusMsg:
		m.status = string(msg)
		// A status change from a guardrail action (pause/resume/kill-switch)
		// should refresh the fleet immediately so the new state is visible.
		return m, fetchDataCmd(m.client)

	case fileHistoryMsg:
		if msg.err != nil {
			m.status = "file: " + msg.err.Error()
			// Keep any prior timeline rather than blanking the tab on a retry hiccup.
			return m, nil
		}
		m.fileHist = msg.fh
		m.tab = tabFiles
		m.status = "timeline: " + msg.fh.Path
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Tab always cycles to the next tmux window, regardless of mode (it is not
	// needed inside a short command line). This is the one-key "talk to agent"
	// path from the cockpit.
	if msg.Type == tea.KeyTab {
		return m, func() tea.Msg {
			_, err := runTmux(tmuxNextWindowArgs())
			if err != nil {
				return statusMsg("next window: " + err.Error())
			}
			return statusMsg("switched window (Ctrl-b 0 to return)")
		}
	}
	// Ctrl-C quits from either mode (standard).
	if msg.Type == tea.KeyCtrlC {
		if m.busStop != nil {
			m.busStop()
		}
		return m, tea.Quit
	}

	if m.mode == modeNormal {
		return m.handleNormal(msg)
	}
	return m.handleInsert(msg)
}

func (m Model) handleNormal(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "i", "enter":
		m.mode = modeInsert
		m.input.Focus()
		return m, nil
	case "q":
		if m.busStop != nil {
			m.busStop()
		}
		return m, tea.Quit
	case "n":
		m.mode = modeInsert
		m.input.SetValue("add claude ")
		m.input.Focus()
		return m, nil
	case "k":
		if len(m.agents) == 0 {
			m.status = "no agents to kill"
			return m, nil
		}
		if m.selected >= len(m.agents) {
			m.selected = len(m.agents) - 1
		}
		a := m.agents[m.selected]
		win := m.panes[a.ID]
		if _, ok := m.panes[a.ID]; !ok {
			win = -1
		}
		return m, runKillCmd(m.client, m.repo, a.ID, win)
	case "1":
		m.tab = tabFleet
		return m, nil
	case "2":
		m.tab = tabLeases
		return m, nil
	case "3":
		m.tab = tabBus
		return m, nil
	case "4":
		m.tab = tabFiles
		return m, nil
	case "p": // MG: pause the selected agent
		if id, ok := m.selectedID(); ok {
			return m, runPauseCmd(m.client, id)
		}
		m.status = "no agent selected"
		return m, nil
	case "r": // MG: resume the selected agent
		if id, ok := m.selectedID(); ok {
			return m, runResumeCmd(m.client, id)
		}
		m.status = "no agent selected"
		return m, nil
	case "P": // MG: kill-switch — pause all
		return m, runPauseAllCmd(m.client)
	case "R": // MG: kill-switch — resume all
		return m, runResumeAllCmd(m.client)
	case "up":
		if m.selected > 0 {
			m.selected--
		}
		return m, nil
	case "down":
		if m.selected < len(m.agents)-1 {
			m.selected++
		}
		return m, nil
	}
	return m, nil
}

func (m Model) handleInsert(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		m.mode = modeNormal
		m.input.Blur()
		return m, nil
	case tea.KeyEnter:
		line := strings.TrimSpace(m.input.Value())
		m.input.SetValue("")
		if line == "" {
			return m, nil
		}
		return m.dispatchCommand(line)
	}
	// Forward all other keys to the text input.
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// dispatchCommand parses a compose-bar line and returns the command to run.
// Commands:
//
//	add <vendor> <task...>   spawn an agent (default vendor claude if bare 'add <task>')
//	kill <id>                end + remove an agent; 'kill' alone kills the selected agent
//	attach <id>              focus an agent's tmux window
//	1 | 2 | 3                switch to Fleet/Leases/Bus tab
//	tab                      cycle to the next tmux window
//	q | quit | exit          quit the cockpit
//	help | ?                 show usage
func (m Model) dispatchCommand(line string) (tea.Model, tea.Cmd) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return m, nil
	}
	switch fields[0] {
	case "q", "quit", "exit":
		if m.busStop != nil {
			m.busStop()
		}
		return m, tea.Quit
	case "1":
		m.tab = tabFleet
		return m, nil
	case "2":
		m.tab = tabLeases
		return m, nil
	case "3":
		m.tab = tabBus
		return m, nil
	case "4":
		m.tab = tabFiles
		return m, nil
	case "tab":
		return m, func() tea.Msg {
			_, err := runTmux(tmuxNextWindowArgs())
			if err != nil {
				return statusMsg("next window: " + err.Error())
			}
			return statusMsg("switched window (Ctrl-b 0 to return)")
		}
	case "pause-all", "pauseall":
		return m, runPauseAllCmd(m.client)
	case "resume-all", "resumeall":
		return m, runResumeAllCmd(m.client)
	case "pause", "p":
		if len(fields) >= 2 {
			return m, runPauseCmd(m.client, fields[1])
		}
		if id, ok := m.selectedID(); ok {
			return m, runPauseCmd(m.client, id)
		}
		m.status = "no agent selected"
		return m, nil
	case "resume", "r":
		if len(fields) >= 2 {
			return m, runResumeCmd(m.client, fields[1])
		}
		if id, ok := m.selectedID(); ok {
			return m, runResumeCmd(m.client, id)
		}
		m.status = "no agent selected"
		return m, nil
	case "help", "?":
		m.status = usage
		return m, nil
	case "file", "files":
		// M9 #9: per-file timeline (time-travel). `file <path>` fetches the
		// per-agent checkpoint snapshots + bus events for a path and switches
		// to the Files tab to render them.
		if len(fields) < 2 {
			m.status = "usage: file <path>"
			return m, nil
		}
		path := strings.Join(fields[1:], " ")
		m.status = "timeline: loading " + path
		return m, runFileHistoryCmd(m.client, path)
	case "add":
		vendor := "claude"
		task := strings.Join(fields[1:], " ")
		if len(fields) >= 3 {
			// `add <vendor> <task...>`: treat the second token as a vendor only
			// if it is one of the known vendors; otherwise the whole tail is the
			// task with the default (claude) vendor.
			switch fields[1] {
			case "claude", "opencode", "codex", "gemini":
				vendor = fields[1]
				task = strings.Join(fields[2:], " ")
			}
		}
		if task == "" {
			m.status = "usage: add <vendor> <task...>"
			return m, nil
		}
		return m, runAddCmd(m.client, m.addr, m.repo, vendor, task)
	case "kill":
		if len(fields) == 1 {
			// kill the selected agent
			if len(m.agents) == 0 || m.selected >= len(m.agents) {
				m.status = "no agent selected"
				return m, nil
			}
			a := m.agents[m.selected]
			win, ok := m.panes[a.ID]
			if !ok {
				win = -1
			}
			return m, runKillCmd(m.client, m.repo, a.ID, win)
		}
		id := fields[1]
		win, ok := m.panes[id]
		if !ok {
			win = -1
		}
		return m, runKillCmd(m.client, m.repo, id, win)
	case "attach", "a":
		if len(fields) < 2 {
			m.status = "usage: attach <agent_id>"
			return m, nil
		}
		id := fields[1]
		win, ok := m.panes[id]
		if !ok {
			m.status = "no tmux window recorded for " + id
			return m, nil
		}
		return m, runAttachCmd(id, win)
	}
	m.status = "unknown command: " + fields[0] + " (type 'help')"
	return m, nil
}

const usage = "commands: add <vendor> <task> | kill <id> | attach <id> | pause <id> | resume <id> | pause-all | resume-all | file <path> | 1/2/3/4 tabs | tab next window | q quit\nkeys (normal): p=pause  r=resume  P=pause-all  R=resume-all  k=kill  n=new  Tab=window"

// --- helpers --------------------------------------------------------------

// aliveCount returns the number of live agents in the current snapshot.
func (m Model) aliveCount() int {
	n := 0
	for _, a := range m.agents {
		if a.Alive {
			n++
		}
	}
	return n
}

// selectedID returns the agent_id of the cursor-selected fleet row, if any.
func (m Model) selectedID() (string, bool) {
	if len(m.agents) == 0 || m.selected < 0 || m.selected >= len(m.agents) {
		return "", false
	}
	return m.agents[m.selected].ID, true
}
