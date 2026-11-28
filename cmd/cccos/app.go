package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

// ---------- styles ----------
//
// Legend (see README / help):
//   ★ chief  orange     ⚙ worker  blue      ◇ plain session  grey
//   ● running yellow    ○ stopped grey      ◆ needs you magenta
//   task: · todo  ◐ doing  ⏸ blocked  ✓ done  ✗ dropped

var (
	accent   = lipgloss.Color("#D97757")
	dim      = lipgloss.Color("244")
	green    = lipgloss.Color("42")
	yellow   = lipgloss.Color("214")
	red      = lipgloss.Color("203")
	blue     = lipgloss.Color("75")
	magenta  = lipgloss.Color("213")
	cyan     = lipgloss.Color("80")
	sTitle   = lipgloss.NewStyle().Bold(true).Foreground(accent)
	sDim     = lipgloss.NewStyle().Foreground(dim)
	sSel     = lipgloss.NewStyle().Background(lipgloss.Color("236")).Bold(true)
	sProj    = lipgloss.NewStyle().Foreground(blue)
	sBranch  = lipgloss.NewStyle().Foreground(lipgloss.Color("140"))
	sLive    = lipgloss.NewStyle().Foreground(green)
	sBusy    = lipgloss.NewStyle().Foreground(yellow)
	sRed     = lipgloss.NewStyle().Foreground(red)
	sWorker  = lipgloss.NewStyle().Foreground(blue)
	sNeedYou = lipgloss.NewStyle().Foreground(magenta).Bold(true)
	sMsg     = lipgloss.NewStyle().Foreground(cyan)
	sLabel   = lipgloss.NewStyle().Foreground(dim).Width(10)
	sBorder  = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	sStatus  = lipgloss.NewStyle().Foreground(yellow)
	sKey     = lipgloss.NewStyle().Foreground(accent)
	sBold    = lipgloss.NewStyle().Bold(true)
)

const (
	viewBoard = iota
	viewSessions
	viewInbox
	viewLog
	viewLessons
)

// ---------- model ----------

type sessionsMsg struct {
	ss  []*Session
	err error
}
type tickMsg time.Time

type model struct {
	// sessions view
	all       []*Session
	view      []*Session
	cursor    int
	offset    int
	loading   bool
	err       error
	filter    textinput.Model
	filtering bool
	sortMode  int
	liveOnly  bool
	hereOnly  bool
	preview   bool

	// board view
	store *Store
	bcur  int
	boff  int

	// shared
	tab    int
	width  int // left column width
	height int
	fullW  int
	here   string
	home   string
	exe    string // absolute path of this cccos binary, given to agents
	status string
	armed  string // action armed for confirm-by-pressing-again
	ask    *askState

	live       map[string]*liveState // hook-fed state per session id
	seen       map[string]time.Time  // when you last looked at a session
	dismissed  map[string]bool       // dismissed inbox items
	started    time.Time
	icur       int // inbox cursor
	msgSeq     int
	chiefTried bool
	events     []Event // log view
	lcur       int     // log scroll (0 = newest)
	logAll     bool
	queue      map[string][]*message // undelivered messages per recipient session
	mail       []*message            // messages to the user

	waiting      []*waitItem      // workers queued for a busy folder
	byRepo       bool             // board grouped by repo instead of stream
	lessonUndo   []lessonChange   // recent lesson edits, for u (undo)
	lcur2        int              // lessons view cursor
	newLessons   int              // lessons added since you last looked
	retroAsked   map[string]bool  // tasks whose worker was asked for lessons
	showArchived bool             // Z: show archived streams and tasks
	showHidden   bool             // Z in sessions: show hidden and worker sessions
	unfolded     map[string]bool  // tasks whose older workers are shown
	panes        map[string]*pane // claude sessions running inside cccos, by session id
	active       *pane            // pane shown on the right
	focusPane    bool             // keys go to the active pane
	hidePane     bool             // right panel hidden (sessions keep running)
}

func newModel(st *Store) model {
	ti := textinput.New()
	ti.Prompt = "/ "
	ti.Placeholder = "filter: title, project, prompt, branch, id"
	ti.CharLimit = 200
	here, _ := os.Getwd()
	exe, _ := os.Executable()
	if exe != "" {
		paneSettings = hookSettings(exe)
	}
	return model{loading: true, filter: ti, preview: true, here: here, home: home(), exe: exe,
		store: st, panes: map[string]*pane{}, live: map[string]*liveState{},
		seen: map[string]time.Time{}, dismissed: map[string]bool{}, started: time.Now(),
		queue: map[string][]*message{}, retroAsked: map[string]bool{}, unfolded: map[string]bool{}}
}

func loadCmd() tea.Msg {
	ss, err := ScanSessions()
	return sessionsMsg{ss, err}
}

func tick() tea.Cmd {
	return tea.Tick(3*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m model) Init() tea.Cmd { return tea.Batch(loadCmd, tick(), tea.SetWindowTitle("cccos")) }

// ---------- update ----------

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.fullW, m.height = msg.Width, msg.Height
		m.layout()
		if !m.chiefTried {
			m.chiefTried = true
			if !noChief {
				if err := m.ensureChief(); err != nil {
					m.status = "chief failed to start: " + err.Error()
				}
			}
			m.resumeAgents()
			return m, m.historyCmd()
		}
		return m, nil

	case paneOutputMsg:
		for _, p := range m.panes {
			p.dirty.Store(false)
		}
		return m, nil

	case paneExitMsg:
		// a /rename that never got typed in: write it to the transcript instead
		var keep []*message
		for _, q := range m.queue[msg.id] {
			if q.Kind == "cmd" && strings.HasPrefix(q.Text, "/rename ") {
				_ = appendTitle(msg.id, strings.TrimPrefix(q.Text, "/rename "))
				continue
			}
			keep = append(keep, q)
		}
		m.queue[msg.id] = keep
		if p, ok := m.panes[msg.id]; ok {
			delete(m.panes, msg.id)
			if m.active == p {
				m.active, m.focusPane = nil, false
				m.layout()
			}
			m.status = "ended: " + p.s.DisplayTitle()
		}
		m.startWaiting() // its folder may be free now
		return m, nil

	case rpcMsg:
		msg.reply <- handle(&rpcCtx{store: m.store, m: &m}, msg.req)
		return m, nil

	case sessionsMsg:
		m.loading = false
		m.err = msg.err
		m.all = msg.ss
		m.refilter()
		return m, nil

	case historyMsg:
		n := 0
		for _, c := range msg.cands {
			if out, err := m.learnCandidate(c); err == nil && strings.HasPrefix(out, "learned") {
				n++
			}
		}
		msg.h.save()
		m.refreshLessonCount()
		if n > 0 {
			m.status = fmt.Sprintf("learned %d lessons from your past sessions · 5 to review", n)
		}
		return m, nil

	case editorDoneMsg:
		if msg.err != nil {
			m.status = "editor: " + msg.err.Error()
		}
		m.refreshLessonCount()
		return m, nil

	case tickMsg:
		m.refreshLessonCount()
		m.restPMs()
		if n := m.autoArchive(); n > 0 {
			m.bclamp()
		}
		m.deliver()
		m.startWaiting()
		m.spotTrustDialogs()
		if m.tab == viewLog {
			m.events = readEvents(2000)
		}
		if !m.loading {
			applyLive(m.all)
			if m.liveOnly {
				m.refilter()
			}
		}
		return m, tick()

	case tea.KeyMsg, tea.MouseMsg:
		var nm tea.Model
		var cmd tea.Cmd
		if k, ok := msg.(tea.KeyMsg); ok {
			nm, cmd = m.key(k)
		} else {
			nm, cmd = m.mouse(msg.(tea.MouseMsg))
		}
		mm := nm.(model)
		// opening or focusing a session brings the panel back
		if mm.focusPane && mm.hidePane {
			mm.hidePane = false
			mm.layout()
		}
		// looking at a session clears its inbox item
		if mm.focusPane && mm.active != nil {
			mm.markSeen(mm.active.s.ID)
		}
		mm.deliver() // focus may have left a pane with queued messages
		return mm, cmd
	}
	return m, nil
}

func (m model) key(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.focusPane && m.active != nil {
		if msg.String() == "ctrl+]" {
			m.focusPane = false
			return m, nil
		}
		m.active.sendKey(msg)
		return m, nil
	}
	if m.ask != nil {
		return m.askKey(msg)
	}
	if m.tab == viewSessions && m.filtering {
		if cmd, done := m.filterKey(msg); done {
			return m, cmd
		}
	}

	key := msg.String()
	armed := m.armed
	m.armed = ""
	m.status = ""
	switch key {
	case "q", "ctrl+c":
		return m.quit(armed)
	case "1":
		m.tab = viewBoard
		return m, nil
	case "2":
		m.tab = viewSessions
		return m, nil
	case "3":
		m.tab = viewInbox
		return m, nil
	case "4":
		m.tab = viewLog
		m.events = readEvents(2000)
		return m, nil
	case "5":
		m.openLessons()
		return m, nil
	case "tab", "ctrl+]":
		if m.active != nil {
			m.focusPane = true
		}
		return m, nil
	case "\\":
		if m.active == nil {
			m.status = "no session open on the right"
			return m, nil
		}
		m.hidePane = !m.hidePane
		m.layout()
		return m, nil
	}
	var cmd tea.Cmd
	switch m.tab {
	case viewBoard:
		cmd = m.boardKey(key, armed)
	case viewInbox:
		cmd = m.inboxKey(key)
	case viewLog:
		cmd = m.logKey(key)
	case viewLessons:
		cmd = m.lessonsKey(key, armed)
	default:
		cmd = m.sessionsKey(key, armed)
	}
	return m, cmd
}

func (m model) quit(armed string) (tea.Model, tea.Cmd) {
	n := len(m.panes)
	if c := m.chief(); c != nil {
		if _, ok := m.panes[c.ID]; ok {
			n-- // the chief is resumed next time, no need to confirm
		}
	}
	if n > 0 && armed != "quit" {
		m.armed = "quit"
		m.status = fmt.Sprintf("%d session(s) running: they stop now and resume when you start cccos again. press again to quit", n)
		return m, nil
	}
	return m, tea.Quit
}

// ---------- ask: small multi-step input prompt ----------

type askField struct{ label, def string }

type askState struct {
	title  string
	fields []askField
	i      int
	vals   []string
	input  textinput.Model
	done   func(m *model, vals []string) error
}

func (m *model) startAsk(title string, fields []askField, done func(m *model, vals []string) error) tea.Cmd {
	a := &askState{title: title, fields: fields, done: done, input: textinput.New()}
	a.input.CharLimit = 2000
	a.load()
	m.ask = a
	return textinput.Blink
}

func (a *askState) load() {
	f := a.fields[a.i]
	a.input.Prompt = f.label + ": "
	a.input.SetValue(f.def)
	a.input.CursorEnd()
	a.input.Focus()
}

func (m model) askKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	a := m.ask
	switch msg.String() {
	case "esc", "ctrl+c":
		m.ask = nil
		m.status = "cancelled"
		return m, nil
	case "enter":
		a.vals = append(a.vals, strings.TrimSpace(a.input.Value()))
		a.i++
		if a.i < len(a.fields) {
			a.load()
			return m, nil
		}
		m.ask = nil
		if err := a.done(&m, a.vals); err != nil {
			m.status = "error: " + err.Error()
		}
		return m, nil
	}
	var cmd tea.Cmd
	a.input, cmd = a.input.Update(msg)
	return m, cmd
}

func (m model) askView() string {
	a := m.ask
	return sTitle.Render(a.title) + sDim.Render(fmt.Sprintf(" (%d/%d · enter next · esc cancel)", a.i+1, len(a.fields))) +
		"\n" + a.input.View()
}

// ---------- agents ----------

func (m *model) cosCmd() string {
	if m.exe != "" {
		return m.exe
	}
	return "cccos"
}

func workerPrompt(cccos string, a *Agent, t *Task, st *Stream) string {
	goal := ""
	if st.Goal != "" {
		goal = " — " + st.Goal
	}
	brief := t.Brief
	if brief == "" {
		brief = "(no brief beyond the title)"
	}
	return fmt.Sprintf(`You are worker %[1]s, run by cccos, the user's chief-of-staff tool. You were started to do one task.

Stream: %[2]s%[3]s
Task %[4]s: %[5]s
Brief: %[6]s

Rules:
- Work only on this task, in %[7]s.
- Use the cccos MCP tools to coordinate:
    report(status=progress|blocked|done, summary): keep the board current; call it at milestones,
      when blocked, and when finished (summary = what you did and how to verify it)
    ask_chief(question): when you need a decision or information you cannot find yourself
      (it goes to your stream's PM if it has one, else to the chief; they escalate to the user)
    message(to, text): talk to another agent, the chief, or the user
    board(): see all streams, tasks and agents
- learn(text, why, scope): keep a lesson for future workers when you find a durable fact others would hit again:
      how to build or test, a gotcha, where something lives, a rule the user gave you. Scope "repo" (default; add
      repo=<name> if your task has several), "stream", or "user" for the user's preferences. Not for task progress.
- If your stream has a PM, report(done) puts your task in review: the PM checks it and may send changes.
- After report(blocked), ask_chief or report(done), stop and wait: answers and new
  instructions arrive as messages starting with "[cccos] Message from ...".
- Messages from the user or the chief take priority over your original plan.
- If the cccos tools are missing, use the CLI instead: %[8]s task set %[4]s <doing|blocked|done> -note "...".`,
		a.Label(), st.Name, goal, t.ID, t.Title, brief, a.Dir, cccos)
}

// startWorker creates a new worker agent for a task and runs it in a pane.
// From the UI the pane is shown and focused; from RPC (the chief) it runs
// in the background so it doesn't steal your screen.
func (m *model) startWorker(taskID string, show bool) (*Agent, error) {
	t := m.store.Task(taskID)
	if t == nil {
		return nil, fmt.Errorf("no task %q", taskID)
	}
	if m.store.Stream(t.Stream) == nil {
		return nil, fmt.Errorf("task %s has no stream", t.ID)
	}
	repos := m.store.TaskRepos(t)
	for _, r := range repos {
		if fi, err := os.Stat(r.Path); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("repo folder missing: %s", r.Path)
		}
	}
	a := &Agent{ID: newUUID(), Role: "worker", Task: t.ID}
	if len(repos) == 0 {
		// no repo (e.g. a one-off): a scratch folder of its own
		a.Dir = filepath.Join(cosHome(), "scratch", t.ID)
		if err := os.MkdirAll(a.Dir, 0o755); err != nil {
			return nil, err
		}
	} else {
		pl, err := m.place(a, repos)
		if err != nil {
			return nil, err
		}
		if pl.waitFor != "" {
			m.enqueue(t.ID, show, pl.waitFor)
			return nil, errQueued{pl.waitFor}
		}
		a.Repo, a.Dir, a.Worktree, a.Branch, a.Extra, a.Locks = repos[0].ID, pl.dir, pl.worktree, pl.branch, pl.extra, pl.locks
	}
	if err := m.store.AddAgentRec(a); err != nil {
		return nil, err
	}
	m.dequeue(t.ID)
	if _, err := m.openAgent(a, true, show); err != nil {
		return a, err
	}
	return a, nil
}

// errQueued means the worker waits for a busy folder; it starts by itself.
type errQueued struct{ repo string }

func (e errQueued) Error() string {
	return "queued: waiting for " + e.repo + " (another worker uses it in place)"
}

type waitItem struct {
	task, repo string
	show       bool
	since      time.Time
}

func (m *model) enqueue(task string, show bool, repo string) {
	for _, w := range m.waiting {
		if w.task == task {
			w.repo = repo
			return
		}
	}
	m.waiting = append(m.waiting, &waitItem{task: task, repo: repo, show: show, since: time.Now()})
	m.store.Log("task.wait", task, "waiting for "+repo)
}

func (m *model) dequeue(task string) {
	var keep []*waitItem
	for _, w := range m.waiting {
		if w.task != task {
			keep = append(keep, w)
		}
	}
	m.waiting = keep
}

// waitingFor is the folder a task's worker is queued on, or "".
func (m *model) waitingFor(task string) string {
	for _, w := range m.waiting {
		if w.task == task {
			return w.repo
		}
	}
	return ""
}

// startWaiting retries queued workers whose folder is free now.
func (m *model) startWaiting() {
	for _, w := range append([]*waitItem(nil), m.waiting...) {
		t := m.store.Task(w.task)
		if t == nil || t.Status == "done" || t.Status == "dropped" {
			m.dequeue(w.task)
			continue
		}
		if a, err := m.startWorker(w.task, false); err == nil && a != nil {
			m.status = a.Label() + " started on " + w.task + " (" + w.repo + " is free now)"
		}
	}
}

// openAgent shows the agent's pane, starting (fresh) or resuming claude.
func (m *model) openAgent(a *Agent, fresh, show bool) (*pane, error) {
	if p, ok := m.panes[a.ID]; ok {
		if show {
			m.active, m.focusPane = p, true
			m.layout()
		}
		return p, nil
	}
	if !fresh && !sessionExists(a.ID) {
		fresh = true // never saved (e.g. quit before the first turn): start it again
	}
	if !fresh {
		m.syncNameFromClaude(a) // keep a /rename done inside Claude
	}
	title, args := m.agentArgs(a, fresh)
	m.store.SetLastTitle(a.ID, m.claudeName(a))
	cwd := a.Dir
	if m.newWorktree(a, fresh) {
		// Claude creates the worktree itself, from the repo root
		cwd = m.store.Repo(a.Repo).Root
	}
	pw, ph := m.paneSize()
	p, err := paneStarter(&Session{ID: a.ID, Cwd: a.Dir, Title: title}, cwd, pw, ph, "claude", args...)
	if err != nil {
		return nil, err
	}
	m.panes[a.ID] = p
	if show || m.active == nil {
		m.active = p
		m.focusPane = show
		m.layout()
	}
	return p, nil
}

// ---------- view ----------

func (m model) View() string {
	if m.fullW == 0 {
		return ""
	}
	var left string
	switch m.tab {
	case viewBoard:
		left = m.boardView()
	case viewInbox:
		left = m.inboxView()
	case viewLog:
		left = m.logView()
	case viewLessons:
		left = m.lessonsView()
	default:
		left = m.listView()
	}
	if !m.showPane() {
		return left
	}
	ll := strings.Split(left, "\n")
	sep := sBorder.Render("│")
	if m.focusPane {
		sep = sKey.Render("│")
	}
	right := append([]string{m.paneHeader()}, m.active.render(m.focusPane)...)
	var b strings.Builder
	for i := 0; i < m.height; i++ {
		l, r := "", ""
		if i < len(ll) {
			l = ll[i]
		}
		if i < len(right) {
			r = right[i]
		}
		b.WriteString(fit(l, m.width) + sep + r)
		if i < m.height-1 {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// tabs renders the view switcher shown at the top left.
func (m model) tabs() string {
	inbox := "3 inbox"
	if n := m.needsYouCount(); n > 0 {
		inbox = "3 inbox " + sNeedYou.Render(fmt.Sprintf("◆%d", n))
	} else if n := len(m.inbox()); n > 0 {
		inbox = fmt.Sprintf("3 inbox %d", n)
	}
	names := m.tabNames()
	names[2] = inbox
	var parts []string
	for i, n := range names {
		if i == m.tab {
			parts = append(parts, sTitle.Render(n))
		} else {
			parts = append(parts, sDim.Render(n))
		}
	}
	return sTitle.Render("cccos") + "  " + strings.Join(parts, sDim.Render(" │ "))
}

func (m model) tabNames() []string {
	return []string{"1 board", "2 sessions", "3 inbox", "4 log", "5 lessons"}
}

// tabAt is the view tab under column x of the header line, or -1.
func (m model) tabAt(x int) int {
	const prefix = "cccos  "
	col := lipgloss.Width(prefix)
	for i, label := range strings.Split(strings.TrimPrefix(stripANSI(m.tabs()), prefix), " │ ") {
		w := lipgloss.Width(label)
		if x >= col && x < col+w {
			return i
		}
		col += w + lipgloss.Width(" │ ")
	}
	return -1
}

// header joins the tab line and info parts, adding parts in order while
// they fit, so the most important ones survive a narrow screen.
func (m model) header(parts ...string) string {
	out := m.tabs()
	for _, p := range parts {
		if lipgloss.Width(out)+lipgloss.Width(p) > m.width {
			break
		}
		out += p
	}
	return out
}

// footer is the status line, the ask prompt, or the given help.
func (m model) footer(help string) string {
	switch {
	case m.ask != nil:
		return m.askView()
	case m.status != "":
		return sStatus.Render(m.status)
	}
	return help
}

func (m model) paneHeader() string {
	pw, _ := m.paneSize()
	badge := stateBadge(m.stateOf(m.active.s.ID).State) + " "
	if m.active.scroll > 0 {
		badge = sMsg.Render(fmt.Sprintf("↑%d lines · wheel down to return ", m.active.scroll)) + badge
	}
	if n := len(m.queue[m.active.s.ID]); n > 0 {
		badge = sMsg.Render(fmt.Sprintf("✉%d queued ", n)) + badge
	}
	bw := runewidth.StringWidth(stripANSI(badge))
	hint := "ctrl+] back "
	st := sDim
	if m.focusPane {
		st = sTitle
	} else {
		hint = "tab focus "
	}
	return st.Render(pad(" "+m.active.s.DisplayTitle(), pw-len(hint)-bw-1)) + " " + badge + sDim.Render(hint)
}

// fit pads or cuts an ANSI string to exactly w cells.
func fit(s string, w int) string {
	if sw := lipgloss.Width(s); sw > w {
		return ansi.Truncate(s, w, "")
	} else {
		return s + strings.Repeat(" ", w-sw)
	}
}

func (m *model) paneSize() (int, int) {
	lw := m.fullW / 2
	return m.fullW - lw - 1, m.height - 1
}

// showPane reports whether the right panel is on screen.
func (m model) showPane() bool { return m.active != nil && !m.hidePane }

// layout sets the left column width and resizes panes.
func (m *model) layout() {
	m.width = m.fullW
	if m.showPane() {
		m.width = m.fullW / 2
		pw, ph := m.paneSize()
		for _, p := range m.panes {
			p.resize(pw, ph)
		}
	}
	m.clamp()
	m.bclamp()
}

func helpLine(w int, items [][2]string) string {
	var parts []string
	used := 0
	for _, it := range items {
		p := sKey.Render(it[0]) + " " + sDim.Render(it[1])
		pw := lipgloss.Width(p) + 3
		if used+pw > w {
			break
		}
		used += pw
		parts = append(parts, p)
	}
	return strings.Join(parts, sDim.Render(" · "))
}

// openLessons shows the lessons view and marks lessons as seen.
func (m *model) openLessons() {
	m.tab = viewLessons
	m.store.SetLessonsSeen(time.Now())
	m.refreshLessonCount()
}
