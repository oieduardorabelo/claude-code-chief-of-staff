package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

const boardDetailH = 6

type brow struct {
	kind string // stream, task, agent
	st   *Stream
	t    *Task
	a    *Agent
}

func (r brow) id() string {
	switch r.kind {
	case "stream":
		return "s:" + r.st.ID
	case "task":
		return "t:" + r.t.ID
	case "chief":
		return "chief"
	default:
		return "a:" + r.a.ID
	}
}

// rows flattens the board into a tree: stream > task > agent.
func (m *model) rows() []brow {
	streams := append([]*Stream(nil), m.store.Streams...)
	sort.SliceStable(streams, func(i, j int) bool { return streams[i].Priority < streams[j].Priority })
	var out []brow
	if c := m.chief(); c != nil {
		out = append(out, brow{kind: "chief", a: c})
	}
	for _, st := range streams {
		out = append(out, brow{kind: "stream", st: st})
		if st.Collapsed {
			continue
		}
		for _, t := range m.store.TasksOf(st.ID) {
			out = append(out, brow{kind: "task", st: st, t: t})
			for _, id := range t.Agents {
				if a := m.store.Agent(id); a != nil {
					out = append(out, brow{kind: "agent", st: st, t: t, a: a})
				}
			}
		}
	}
	return out
}

func (m *model) bListH() int {
	h := m.height - 2 - 1 - boardDetailH - 1 // tabs+blank, divider, detail, footer
	if m.ask != nil {
		h--
	}
	if h < 3 {
		h = 3
	}
	return h
}

func (m *model) bclamp() {
	n := len(m.rows())
	if m.bcur >= n {
		m.bcur = n - 1
	}
	if m.bcur < 0 {
		m.bcur = 0
	}
	lh := m.bListH()
	if m.bcur < m.boff {
		m.boff = m.bcur
	}
	if m.bcur >= m.boff+lh {
		m.boff = m.bcur - lh + 1
	}
	if m.boff < 0 {
		m.boff = 0
	}
}

func (m *model) bsel() (brow, bool) {
	rs := m.rows()
	if m.bcur >= 0 && m.bcur < len(rs) {
		return rs[m.bcur], true
	}
	return brow{}, false
}

// moveTo puts the board cursor on the row with the given id.
func (m *model) moveTo(id string) {
	for i, r := range m.rows() {
		if r.id() == id {
			m.bcur = i
			break
		}
	}
	m.bclamp()
}

// latestAgent is the newest agent of a task, preferring one that is running.
func (m *model) latestAgent(t *Task) *Agent {
	var last *Agent
	for _, id := range t.Agents {
		if a := m.store.Agent(id); a != nil {
			if _, ok := m.panes[a.ID]; ok {
				return a
			}
			last = a
		}
	}
	return last
}

func (m *model) boardKey(key, armed string) tea.Cmd {
	r, ok := m.bsel()
	switch key {
	case "up", "k", "ctrl+p":
		m.bcur--
	case "down", "j", "ctrl+n":
		m.bcur++
	case "pgup", "ctrl+u":
		m.bcur -= m.bListH()
	case "pgdown", "ctrl+d":
		m.bcur += m.bListH()
	case "home", "g":
		m.bcur = 0
	case "end", "G":
		m.bcur = len(m.rows()) - 1
	case "c":
		if c := m.chief(); c != nil {
			m.openOrResume(c)
		} else if err := m.ensureChief(); err != nil {
			m.status = "chief failed to start: " + err.Error()
		}
	case "left", "h":
		if ok && r.st != nil {
			m.store.SetCollapsed(r.st.ID, true)
			m.moveTo("s:" + r.st.ID)
		}
	case "right", "l":
		if ok && r.kind == "stream" {
			m.store.SetCollapsed(r.st.ID, false)
		}

	case "n":
		return m.startAsk("new stream", []askField{
			{"name", ""}, {"dir", m.here}, {"goal", ""}, {"priority 1-3", "2"},
		}, func(m *model, v []string) error {
			dir, err := absDir(v[1])
			if err != nil {
				return err
			}
			prio, _ := strconv.Atoi(v[3])
			st, err := m.store.AddStream(v[0], dir, v[2], prio)
			if err != nil {
				return err
			}
			m.moveTo("s:" + st.ID)
			m.status = "stream " + st.ID + " created · a to add a task"
			return nil
		})

	case "a":
		if !ok || r.st == nil {
			m.status = "create a stream first (n)"
			break
		}
		stID := r.st.ID
		return m.startAsk("new task in "+r.st.Name, []askField{{"title", ""}, {"brief", ""}},
			func(m *model, v []string) error {
				t, err := m.store.AddTask(stID, v[0], v[1])
				if err != nil {
					return err
				}
				m.store.SetCollapsed(stID, false)
				m.moveTo("t:" + t.ID)
				m.status = "task " + t.ID + " added · w to start a worker"
				return nil
			})

	case "w":
		if !ok || r.t == nil {
			m.status = "select a task to start a worker on"
			break
		}
		a, err := m.startWorker(r.t.ID, true)
		if err != nil {
			m.status = "start failed: " + err.Error()
			break
		}
		m.moveTo("a:" + a.ID)

	case "enter":
		if !ok {
			break
		}
		switch r.kind {
		case "stream":
			m.store.SetCollapsed(r.st.ID, !r.st.Collapsed)
		case "task":
			if a := m.latestAgent(r.t); a != nil {
				m.openOrResume(a)
			} else if a, err := m.startWorker(r.t.ID, true); err != nil {
				m.status = "start failed: " + err.Error()
			} else {
				m.moveTo("a:" + a.ID)
			}
		case "agent", "chief":
			m.openOrResume(r.a)
		}

	case " ":
		if ok && r.kind == "task" {
			next := taskStatuses[0]
			for i, s := range taskStatuses {
				if s == r.t.Status {
					next = taskStatuses[(i+1)%len(taskStatuses)]
				}
			}
			if _, err := m.store.SetTask(r.t.ID, next, ""); err != nil {
				m.status = err.Error()
			}
		}

	case "r":
		if !ok {
			break
		}
		switch r.kind {
		case "agent", "chief":
			return m.askRename(r.a.ID, r.a.Label())
		case "task":
			return m.askRenameTask(r.t)
		case "stream":
			return m.askRenameStream(r.st)
		}

	case "m":
		var a *Agent
		if ok && (r.kind == "agent" || r.kind == "chief") {
			a = r.a
		} else if ok && r.t != nil {
			a = m.latestAgent(r.t)
		}
		if a == nil {
			m.status = "select a worker to message"
			break
		}
		return m.askMessage(a.ID)

	case "x":
		var a *Agent
		if ok && r.kind == "agent" {
			a = r.a
		} else if ok && r.t != nil {
			a = m.latestAgent(r.t)
		}
		if a == nil {
			break
		}
		p, running := m.panes[a.ID]
		if !running {
			m.status = a.Label() + " is not running"
			break
		}
		if armed != "x"+a.ID {
			m.armed = "x" + a.ID
			m.status = "x again to stop " + a.Label()
			break
		}
		p.close()
		m.status = "stopping " + a.Label() + "…"

	case "D":
		if !ok || r.kind == "agent" || r.kind == "chief" {
			break
		}
		kind, id, name := "task", "", ""
		if r.kind == "stream" {
			kind, id, name = "stream", r.st.ID, "stream "+r.st.Name+" and its tasks"
		} else {
			id, name = r.t.ID, "task "+r.t.ID
		}
		if armed != "D"+id {
			m.armed = "D" + id
			m.status = "D again to delete " + name
			break
		}
		if err := m.store.Delete(kind, id); err != nil {
			m.status = err.Error()
		} else {
			m.status = "deleted " + name
		}
	}
	m.bclamp()
	return nil
}

func (m *model) openOrResume(a *Agent) {
	if _, err := os.Stat(a.Dir); err != nil {
		m.status = "dir gone: " + a.Dir
		return
	}
	if _, err := m.openAgent(a, false, true); err != nil {
		m.status = "open failed: " + err.Error()
	}
}

func absDir(d string) (string, error) {
	if strings.HasPrefix(d, "~") {
		d = home() + d[1:]
	}
	d, err := filepath.Abs(d)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("not a dir: %s", d)
	}
	return d, nil
}

// ---------- render ----------

func taskIcon(status string) string {
	switch status {
	case "doing":
		return sBusy.Render("◐")
	case "blocked":
		return sRed.Render("⏸")
	case "done":
		return sLive.Faint(true).Render("✓")
	case "dropped":
		return sDim.Render("✗")
	}
	return sDim.Render("·")
}

func prioStyle(p int) string {
	switch p {
	case 1:
		return sRed.Render("P1")
	case 3:
		return sDim.Render("P3")
	}
	return sBusy.Render("P2")
}

func (m model) agentState(a *Agent) string {
	return stateBadge(m.stateOf(a.ID).State)
}

func (m model) boardView() string {
	var b strings.Builder
	w := m.width
	rs := m.rows()

	running, open := 0, 0
	for _, t := range m.store.Tasks {
		if t.Status != "done" && t.Status != "dropped" {
			open++
		}
	}
	for _, a := range m.store.Agents {
		if _, ok := m.panes[a.ID]; ok {
			running++
		}
	}
	info := sDim.Render(fmt.Sprintf("  %d streams · %d open tasks · ", len(m.store.Streams), open)) +
		sBusy.Render(fmt.Sprintf("%d running", running))
	b.WriteString(m.header(info) + "\n\n")

	lh := m.bListH()
	n := 0
	for i := m.boff; i < len(rs) && n < lh; i++ {
		b.WriteString(m.boardRow(rs[i], i == m.bcur, w) + "\n")
		n++
	}
	if len(rs) == 0 {
		b.WriteString(sDim.Render("  empty board · press ") + sKey.Render("n") + sDim.Render(" to create a stream") + "\n")
		n++
	}
	for ; n < lh; n++ {
		b.WriteString("\n")
	}

	b.WriteString(sBorder.Render(strings.Repeat("─", w)) + "\n")
	b.WriteString(m.boardDetail(w))
	help := [][2]string{{"↑↓", "move"}, {"enter", "open"}, {"c", "chief"}, {"n", "stream"}, {"a", "task"},
		{"w", "worker"}, {"m", "message"}, {"r", "rename"}, {"space", "status"}}
	if m.active != nil {
		help = append(help, [2]string{"tab", "to pane"}, [2]string{"\\", "hide/show pane"})
	}
	help = append(help, [][2]string{{"x", "stop"}, {"D", "delete"}, {"3", "inbox"}, {"q", "quit"}}...)
	b.WriteString(m.footer(helpLine(w, help)))
	return b.String()
}

func (m model) boardRow(r brow, sel bool, w int) string {
	var left, right string
	switch r.kind {
	case "chief":
		left = sTitle.Render("★ chief")
		if q := len(m.queue[r.a.ID]); q > 0 {
			left += sMsg.Render(fmt.Sprintf("  ✉%d", q))
		}
		right = m.agentState(r.a)
	case "stream":
		arrow := "▾"
		if r.st.Collapsed {
			arrow = "▸"
		}
		ts := m.store.TasksOf(r.st.ID)
		done := 0
		for _, t := range ts {
			if t.Status == "done" || t.Status == "dropped" {
				done++
			}
		}
		left = sDim.Render(arrow) + " " + sBold.Render(r.st.Name) + " " + prioStyle(r.st.Priority)
		right = sDim.Render(fmt.Sprintf("%d/%d  %s", done, len(ts), m.tildify(r.st.Dir)))
	case "task":
		left = "  " + taskIcon(r.t.Status) + " " + sDim.Render(r.t.ID) + " " + r.t.Title
		right = sDim.Render(r.t.Status)
	case "agent":
		left = "      " + sWorker.Render("⚙ "+r.a.Label())
		right = m.agentState(r.a) + sDim.Render(" "+ago(r.a.Created))
	}
	rw := runewidth.StringWidth(stripANSI(right))
	if need := lipgloss.Width(left); w-rw-2 < need {
		// keep the left part (name, priority, status) whole; cut the right
		maxR := w - need - 2
		if maxR < 6 {
			maxR = 6
		}
		right = ansi.Truncate(right, maxR, "…")
		rw = runewidth.StringWidth(stripANSI(right))
	}
	lw := w - rw - 2
	line := fit(left, lw) + " " + right + " "
	if sel {
		return sSel.Render(fit(stripANSI(line), w))
	}
	return line
}

func (m model) boardDetail(w int) string {
	lines := make([]string, 0, boardDetailH)
	vw := w - 11
	row := func(label, val string) {
		lines = append(lines, sLabel.Render(label)+" "+runewidth.Truncate(val, vw, "…"))
	}
	if r, ok := m.bsel(); ok {
		switch r.kind {
		case "chief":
			row("chief", "plans work, starts workers, answers them, escalates to you")
			row("talk", "c or enter: open the chief · type to it like any session")
			row("session", r.a.ID+"  "+stripANSI(m.agentState(r.a)))
		case "stream":
			row("stream", r.st.Name+"  ("+r.st.ID+")")
			row("goal", r.st.Goal)
			row("dir", m.tildify(r.st.Dir))
			row("priority", fmt.Sprintf("P%d", r.st.Priority))
		case "task", "agent":
			row("task", r.t.ID+" · "+r.t.Title)
			row("status", r.t.Status+"  updated "+agoText(r.t.Updated))
			for i, l := range wrap(r.t.Brief, vw, 2) {
				label := ""
				if i == 0 {
					label = "brief"
				}
				lines = append(lines, sLabel.Render(label)+" "+l)
			}
			if r.t.Note != "" {
				row("note", r.t.Note)
			}
			if r.kind == "agent" {
				row("agent", r.a.Label()+"  "+r.a.ID+"  "+stripANSI(m.agentState(r.a)))
			}
		}
	}
	for len(lines) < boardDetailH {
		lines = append(lines, "")
	}
	return strings.Join(lines[:boardDetailH], "\n") + "\n"
}

func agoText(t time.Time) string {
	if a := ago(t); a != "now" {
		return a + " ago"
	}
	return "just now"
}
