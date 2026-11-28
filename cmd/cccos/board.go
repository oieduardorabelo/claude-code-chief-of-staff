package main

import (
	"errors"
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
	kind string // chief, stream, pm, repo, task, agent, more
	st   *Stream
	rp   *Repo
	t    *Task
	a    *Agent
	n    int // for "more": how many older workers are folded
}

func (r brow) id() string {
	switch r.kind {
	case "stream":
		return "s:" + r.st.ID
	case "task":
		return "t:" + r.t.ID
	case "chief":
		return "chief"
	case "repo":
		return "r:" + r.rp.ID
	case "pm":
		return "pm:" + r.st.ID
	case "more":
		return "more:" + r.t.ID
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
	if m.byRepo {
		return append(out, m.repoRows()...)
	}
	for _, st := range streams {
		if st.Archived && !m.showArchived {
			continue
		}
		out = append(out, brow{kind: "stream", st: st})
		if st.Collapsed {
			continue
		}
		if pm := m.pmOf(st.ID); pm != nil {
			out = append(out, brow{kind: "pm", st: st, a: pm})
		}
		for _, t := range m.store.TasksOf(st.ID) {
			if t.Archived && !m.showArchived {
				continue
			}
			out = append(out, brow{kind: "task", st: st, t: t})
			out = append(out, m.agentRows(st, t)...)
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

	case "z":
		target, on := "", true
		switch {
		case ok && (r.kind == "task" || r.kind == "agent" || r.kind == "more") && r.t != nil:
			target, on = r.t.ID, !r.t.Archived
		case ok && r.st != nil:
			target, on = r.st.ID, !r.st.Archived
		}
		if target == "" {
			m.status = "select a task or stream to archive"
			break
		}
		if msg, err := m.store.SetArchived(target, on); err != nil {
			m.status = err.Error()
		} else {
			m.status = msg + " · Z shows archived"
		}

	case "Z":
		m.showArchived = !m.showArchived
		if m.showArchived {
			m.status = "showing archived · Z hides them"
		} else {
			m.status = "archived hidden · Z shows them"
		}

	case "M":
		if !ok || r.t == nil {
			m.status = "select a task to merge its worker's branch"
			break
		}
		if armed != "M"+r.t.ID {
			if a := m.mergeTarget(r.t); a != nil {
				m.armed = "M" + r.t.ID
				m.status = "M again to commit " + a.Label() + "'s worktree and merge " + a.Branch + " into your current branch"
			} else {
				m.status = r.t.ID + " has no worker branch to merge"
			}
			break
		}
		if msg, err := m.Merge(r.t.ID); err != nil {
			m.status = "merge: " + err.Error()
		} else {
			m.status = msg
		}

	case "v":
		m.byRepo = !m.byRepo
		m.bcur, m.boff = 0, 0
		if m.byRepo {
			m.status = "grouped by repo · v for streams"
		} else {
			m.status = "grouped by stream · v for repos"
		}

	case "L":
		target := ""
		switch {
		case ok && r.t != nil:
			target = r.t.ID
		case ok && r.st != nil:
			target = r.st.ID
		}
		if target == "" {
			m.status = "select a task or stream to link"
			break
		}
		return m.startAsk("link to "+target, []askField{{"ticket key or URL", ""}, {"label (optional)", ""}},
			func(m *model, v []string) error {
				_, err := m.store.LinkTo(target, v[0], v[1])
				return err
			})

	case "n":
		return m.startAsk("new stream", []askField{
			{"name", ""}, {"repos (folders or repo names, comma separated; empty = none)", m.here}, {"goal", ""}, {"priority 1-3", "2"},
		}, func(m *model, v []string) error {
			repos := splitList(v[1])
			for i, r := range repos {
				if strings.HasPrefix(r, "/") || strings.HasPrefix(r, "~") || strings.HasPrefix(r, ".") {
					d, err := absDir(r)
					if err != nil {
						return err
					}
					repos[i] = d
				}
			}
			prio, _ := strconv.Atoi(v[3])
			st, err := m.store.AddStreamRepos(v[0], repos, v[2], prio, nil)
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
			m.status = startErr(err)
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
				m.status = startErr(err)
			} else {
				m.moveTo("a:" + a.ID)
			}
		case "agent", "chief", "pm":
			m.openOrResume(r.a)
		case "more":
			m.unfolded[r.t.ID] = true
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
		case "agent", "chief", "pm":
			return m.askRename(r.a.ID, r.a.Label())
		case "task":
			return m.askRenameTask(r.t)
		case "stream":
			return m.askRenameStream(r.st)
		}

	case "m":
		var a *Agent
		if ok && (r.kind == "agent" || r.kind == "chief" || r.kind == "pm") {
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
		if ok && (r.kind == "agent" || r.kind == "pm") {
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
		if !ok || r.kind == "agent" || r.kind == "chief" || r.kind == "pm" {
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
	case "review":
		return sMsg.Render("◎")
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
	archived := 0
	for _, t := range m.store.Tasks {
		if t.Archived {
			archived++
		}
	}
	parts := []string{sDim.Render(fmt.Sprintf("  %d open", open)), sBusy.Render(fmt.Sprintf(" · %d running", running))}
	if archived > 0 && !m.showArchived {
		parts = append(parts, sDim.Render(fmt.Sprintf(" · %d archived (Z)", archived)))
	}
	b.WriteString(m.header(parts...) + "\n\n")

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
		{"w", "worker"}, {"m", "message"}, {"r", "rename"}, {"L", "link"}, {"v", "by repo"}, {"z/Z", "archive/show"}, {"space", "status"}}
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
		right = sDim.Render(fmt.Sprintf("%d/%d  %s", done, len(ts), m.streamWhere(r.st)))
		if r.st.Archived {
			left = sDim.Render(stripANSI(left))
			right = sDim.Render("archived")
		}
	case "more":
		left = "      " + sDim.Render(fmt.Sprintf("⋯ +%d older workers (enter shows them)", r.n))
	case "pm":
		left = "  " + sTitle.Render("▲ "+r.a.Label())
		if n := len(r.a.Streams); n > 1 {
			left += sDim.Render(fmt.Sprintf("  (%d streams)", n))
		}
		right = m.agentState(r.a)
	case "repo":
		left = sDim.Render("▣") + " " + sBold.Render(r.rp.Name)
		switch n := len(m.activeIn(r.rp.ID)); {
		case n > 1:
			right = sBusy.Render(fmt.Sprintf("⚠ %d active", n)) + sDim.Render("  "+m.tildify(r.rp.Path))
		case n == 1:
			right = sDim.Render("1 active  " + m.tildify(r.rp.Path))
		default:
			right = sDim.Render(m.tildify(r.rp.Path))
		}
	case "task":
		left = "  " + taskIcon(r.t.Status) + " " + sDim.Render(r.t.ID) + " " + r.t.Title
		if m.byRepo && r.st != nil {
			left += sDim.Render("  · " + r.st.Name)
		} else if tags := m.taskRepoTags(r.t, r.st); tags != "" {
			left += sDim.Render("  [" + tags + "]")
		}
		right = sDim.Render(r.t.Status)
		if r.t.Archived {
			left = sDim.Render(stripANSI(left))
			right = sDim.Render(r.t.Status + ", archived")
		}
		if w := m.waitingFor(r.t.ID); w != "" {
			right = sBusy.Render("⏳ waiting for " + w)
		}
	case "agent":
		left = "      " + sWorker.Render("⚙ "+r.a.Label())
		if r.a.Branch != "" {
			left += sDim.Render(" ⎇")
		}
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
		case "pm":
			var names []string
			for _, st := range m.streamsOf(r.a) {
				names = append(names, st.Name)
			}
			row("pm", r.a.Label()+"  "+stripANSI(m.agentState(r.a)))
			row("streams", strings.Join(names, ", "))
			row("open", fmt.Sprintf("%d tasks to do or review · rests when there are none", m.openWork(r.a)))
			row("works in", m.tildify(r.a.Dir))
		case "chief":
			row("chief", "plans work, starts workers, answers them, escalates to you")
			row("talk", "c or enter: open the chief · type to it like any session")
			row("session", r.a.ID+"  "+stripANSI(m.agentState(r.a)))
		case "stream":
			row("stream", fmt.Sprintf("%s  (%s)  P%d", r.st.Name, r.st.ID, r.st.Priority))
			row("goal", r.st.Goal)
			row("repos", m.streamWhere(r.st))
			if len(r.st.Links) > 0 {
				row("links", linksText(r.st.Links))
			}
		case "repo":
			row("repo", r.rp.Name+"  "+m.tildify(r.rp.Path))
			git := "not a git repo: one worker at a time, others wait"
			switch {
			case r.rp.Git() && explicitlyTrusted(r.rp.Root):
				git = "git: each worker gets its own worktree"
			case r.rp.Git():
				git = "git, not trusted by Claude yet: one worker at a time until you trust it"
			}
			row("workers", git)
			if r.rp.Remote != "" {
				row("remote", r.rp.Remote)
			}
			var names []string
			for _, a := range m.activeIn(r.rp.ID) {
				names = append(names, a.Label())
			}
			row("active", strings.Join(names, ", "))
		case "task", "agent":
			if a := m.mergeTarget(r.t); a != nil && r.t.Status == "done" {
				row("merge", "⎇ "+a.Branch+" is ready · M M commits its worktree and merges it into your current branch")
			}
			row("task", r.t.ID+" · "+r.t.Title)
			where := []string{r.t.Status + ", updated " + agoText(r.t.Updated)}
			if rs := m.store.TaskRepos(r.t); len(rs) > 0 {
				where = append(where, "repos: "+repoNames(rs))
			}
			if rq := m.store.Request(r.t.Request); rq != nil {
				where = append(where, "from "+rq.ID+" "+rq.Title)
			}
			row("status", strings.Join(where, " · "))
			if len(r.t.Links) > 0 {
				row("links", linksText(r.t.Links))
			}
			if r.kind == "agent" {
				at := "in place: " + m.tildify(r.a.Dir)
				if r.a.Branch != "" {
					at = "worktree, branch " + r.a.Branch
				} else if r.a.Repo == "" {
					at = "scratch folder"
				}
				row("agent", r.a.Label()+"  "+stripANSI(m.agentState(r.a))+"  "+at)
			}
			if r.t.Note != "" {
				row("note", r.t.Note)
			}
			row("brief", r.t.Brief)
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

// repoRows groups the board by repo: repo > tasks touching it (from any
// stream) > agents. Tasks without a repo come last.
func (m *model) repoRows() []brow {
	var out []brow
	repos := append([]*Repo(nil), m.store.Repos...)
	sort.SliceStable(repos, func(i, j int) bool { return repos[i].Name < repos[j].Name })
	add := func(t *Task) {
		if t.Archived && !m.showArchived {
			return
		}
		st := m.store.Stream(t.Stream)
		out = append(out, brow{kind: "task", st: st, t: t})
		out = append(out, m.agentRows(st, t)...)
	}
	for _, rp := range repos {
		var ts []*Task
		for _, t := range m.store.Tasks {
			for _, r := range m.store.TaskRepos(t) {
				if r.ID == rp.ID {
					ts = append(ts, t)
					break
				}
			}
		}
		if len(ts) == 0 {
			continue
		}
		out = append(out, brow{kind: "repo", rp: rp})
		for _, t := range ts {
			add(t)
		}
	}
	var loose []*Task
	for _, t := range m.store.Tasks {
		if len(m.store.TaskRepos(t)) == 0 {
			loose = append(loose, t)
		}
	}
	if len(loose) > 0 {
		out = append(out, brow{kind: "repo", rp: &Repo{ID: "-", Name: "(no repo)"}})
		for _, t := range loose {
			add(t)
		}
	}
	return out
}

// activeIn lists running agents working in a repo (main or extra).
func (m *model) activeIn(repoID string) []*Agent {
	var out []*Agent
	for _, a := range m.store.Agents {
		if _, ok := m.panes[a.ID]; !ok || a.Role != "worker" {
			continue
		}
		if t := m.store.Task(a.Task); t != nil && t.Status != "done" && t.Status != "dropped" {
			for _, r := range m.store.TaskRepos(t) {
				if r.ID == repoID {
					out = append(out, a)
					break
				}
			}
		}
	}
	return out
}

// streamWhere says where a stream works, for its row.
func (m model) streamWhere(st *Stream) string {
	switch len(st.Repos) {
	case 0:
		return "no repo"
	case 1:
		if r := m.store.Repo(st.Repos[0]); r != nil {
			return m.tildify(r.Path)
		}
	}
	var n []string
	for _, id := range st.Repos {
		if r := m.store.Repo(id); r != nil {
			n = append(n, r.Name)
		}
	}
	return "repos: " + strings.Join(n, ", ")
}

// taskRepoTags names a task's repos when they differ from its stream's
// single repo, so multi-repo work stands out.
func (m model) taskRepoTags(t *Task, st *Stream) string {
	if len(t.Repos) == 0 && (st == nil || len(st.Repos) <= 1) {
		return ""
	}
	return repoNames(m.store.TaskRepos(t))
}

func startErr(err error) string {
	var q errQueued
	if errors.As(err, &q) {
		return "queued: " + q.repo + " is busy; the worker starts by itself when it's free"
	}
	return "start failed: " + err.Error()
}

// agentRows lists a task's workers: the running ones and the latest. Older
// stopped workers fold into one "+N older" row; enter on it unfolds them.
func (m *model) agentRows(st *Stream, t *Task) []brow {
	var all []*Agent
	for _, id := range t.Agents {
		if a := m.store.Agent(id); a != nil {
			all = append(all, a)
		}
	}
	var out []brow
	folded := 0
	for i, a := range all {
		_, running := m.panes[a.ID]
		if running || i == len(all)-1 || m.unfolded[t.ID] {
			out = append(out, brow{kind: "agent", st: st, t: t, a: a})
		} else {
			folded++
		}
	}
	if folded > 0 {
		out = append([]brow{{kind: "more", st: st, t: t, n: folded}}, out...)
	}
	return out
}
