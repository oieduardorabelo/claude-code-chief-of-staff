package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

var (
	detailH   = 10
	sortNames = []string{"updated", "created", "project", "prompts", "size"}
)

func (m *model) refilter() {
	var selID string
	if m.cursor < len(m.view) {
		selID = m.view[m.cursor].ID
	}
	terms := strings.Fields(strings.ToLower(m.filter.Value()))
	m.view = m.view[:0]
	for _, s := range m.all {
		if m.liveOnly && !s.Live {
			continue
		}
		if !m.showHidden && m.sessionHidden(s) {
			continue
		}
		if m.hereOnly && s.Cwd != m.here {
			continue
		}
		if len(terms) > 0 {
			hay := strings.ToLower(strings.Join([]string{
				s.Title, s.FirstPrompt, s.LastPrompt, s.Cwd, s.Branch, s.ID, s.LiveName, s.Model,
			}, " "))
			ok := true
			for _, t := range terms {
				if !strings.Contains(hay, t) {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		m.view = append(m.view, s)
	}
	less := map[int]func(a, b *Session) bool{
		0: func(a, b *Session) bool { return a.Updated().After(b.Updated()) },
		1: func(a, b *Session) bool { return a.Created().After(b.Created()) },
		2: func(a, b *Session) bool {
			if a.Cwd != b.Cwd {
				return a.Cwd < b.Cwd
			}
			return a.Updated().After(b.Updated())
		},
		3: func(a, b *Session) bool { return a.Prompts > b.Prompts },
		4: func(a, b *Session) bool { return a.Size > b.Size },
	}[m.sortMode]
	sort.SliceStable(m.view, func(i, j int) bool { return less(m.view[i], m.view[j]) })

	m.cursor = 0
	for i, s := range m.view {
		if s.ID == selID {
			m.cursor = i
			break
		}
	}
	m.clamp()
}

func (m *model) listHeight() int {
	h := m.height - 4 // header, filter line, footer, spacing
	if m.preview {
		h -= detailH + 1
	}
	if h < 3 {
		h = 3
	}
	return h
}

func (m *model) clamp() {
	if m.cursor >= len(m.view) {
		m.cursor = len(m.view) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	lh := m.listHeight()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+lh {
		m.offset = m.cursor - lh + 1
	}
	if m.offset < 0 {
		m.offset = 0
	}
}

func (m model) selected() *Session {
	if m.cursor >= 0 && m.cursor < len(m.view) {
		return m.view[m.cursor]
	}
	return nil
}

// filterKey handles typing in the filter box. done=false means the key
// should fall through to normal list handling (e.g. moving while typing).
func (m *model) filterKey(msg tea.KeyMsg) (tea.Cmd, bool) {
	switch msg.String() {
	case "esc":
		m.filtering = false
		m.filter.Blur()
		m.filter.SetValue("")
		m.refilter()
		return nil, true
	case "enter":
		m.filtering = false
		m.filter.Blur()
		return nil, true
	case "up", "down", "ctrl+p", "ctrl+n":
		return nil, false
	case "ctrl+c":
		return tea.Quit, true
	}
	var cmd tea.Cmd
	m.filter, cmd = m.filter.Update(msg)
	m.refilter()
	return cmd, true
}

func (m *model) sessionsKey(key, armed string) tea.Cmd {
	switch key {
	case "esc":
		if m.filter.Value() != "" {
			m.filter.SetValue("")
			m.refilter()
		}
	case "x":
		if s := m.selected(); s != nil {
			if p, ok := m.panes[s.ID]; ok {
				if armed != "x"+s.ID {
					m.armed = "x" + s.ID
					m.status = "x again to stop this session"
					break
				}
				p.close()
				m.status = "stopping session…"
			}
		}
	case "A":
		if s := m.selected(); s != nil {
			return m.askAdopt(s)
		}
	case "z":
		if s := m.selected(); s != nil {
			on := !m.store.Hidden[s.ID]
			m.store.HideSession(s.ID, on)
			if on {
				m.status = "hidden from this list (Claude's transcript is untouched) · Z shows hidden"
			} else {
				m.status = "shown again"
			}
			m.refilter()
		}
	case "Z":
		m.showHidden = !m.showHidden
		m.refilter()
	case "m":
		if s := m.selected(); s != nil {
			if _, ok := m.panes[s.ID]; ok || m.store.Agent(s.ID) != nil {
				return m.askMessage(s.ID)
			}
			m.status = "open the session first (enter) to message it"
		}
	case "/":
		m.filtering = true
		m.filter.Focus()
		return textinput.Blink
	case "up", "k", "ctrl+p":
		m.cursor--
	case "down", "j", "ctrl+n":
		m.cursor++
	case "pgup", "ctrl+u":
		m.cursor -= m.listHeight()
	case "pgdown", "ctrl+d":
		m.cursor += m.listHeight()
	case "home", "g":
		m.cursor = 0
	case "end", "G":
		m.cursor = len(m.view) - 1
	case "s":
		m.sortMode = (m.sortMode + 1) % len(sortNames)
		m.refilter()
	case "l":
		m.liveOnly = !m.liveOnly
		m.refilter()
	case "c":
		m.hereOnly = !m.hereOnly
		m.refilter()
	case "p":
		m.preview = !m.preview
	case "R":
		m.loading = true
		return loadCmd
	case "r":
		if s := m.selected(); s != nil {
			cur := s.Title
			if a := m.store.Agent(s.ID); a != nil {
				cur = a.Label()
			}
			return m.askRename(s.ID, cur)
		}
	case "y":
		if s := m.selected(); s != nil {
			if err := copyText(s.ID); err != nil {
				m.status = "copy failed: " + err.Error()
			} else {
				m.status = "copied " + s.ID
			}
		}
	case "Y":
		if s := m.selected(); s != nil {
			cmd := fmt.Sprintf("cd %s && claude --resume %s", shellQuote(s.Cwd), s.ID)
			if err := copyText(cmd); err != nil {
				m.status = "copy failed: " + err.Error()
			} else {
				m.status = "copied resume command"
			}
		}
	case "enter":
		s := m.selected()
		if s == nil {
			break
		}
		if a := m.store.Agent(s.ID); a != nil {
			m.openOrResume(a)
			break
		}
		if s.Cwd == "" {
			m.status = "no cwd recorded for this session"
			break
		}
		if _, err := os.Stat(s.Cwd); err != nil {
			m.status = "dir gone: " + s.Cwd
			break
		}
		if p, ok := m.panes[s.ID]; ok {
			m.active, m.focusPane = p, true
			m.layout()
			break
		}
		if s.Live && armed != s.ID {
			m.armed = s.ID
			m.status = fmt.Sprintf("running elsewhere (pid %d). enter again to open anyway", s.PID)
			break
		}
		pw, ph := m.paneSize()
		p, err := startPane(s, pw, ph)
		if err != nil {
			m.status = "start failed: " + err.Error()
			break
		}
		m.panes[s.ID] = p
		m.active, m.focusPane = p, true
		m.layout()
	}
	m.clamp()
	return nil
}

func (m model) listView() string {
	var b strings.Builder

	// header
	live := 0
	for _, s := range m.all {
		if s.Live {
			live++
		}
	}
	hdr := ""
	info := fmt.Sprintf("  %d/%d shown · %s live · sort: %s", len(m.view), len(m.all),
		sLive.Render(fmt.Sprint(live)), sortNames[m.sortMode])
	if !m.showHidden {
		hidden := 0
		for _, x := range m.all {
			if m.sessionHidden(x) {
				hidden++
			}
		}
		if hidden > 0 {
			info += fmt.Sprintf(" · %d hidden (Z)", hidden)
		}
	}
	if m.liveOnly {
		info += " · live only"
	}
	if m.hereOnly {
		info += " · this dir"
	}
	if m.loading {
		info += " · scanning…"
	}
	b.WriteString(hdr + m.header(sDim.Render(info)) + "\n")

	// filter line
	if m.filtering || m.filter.Value() != "" {
		b.WriteString(m.filter.View())
	}
	b.WriteString("\n")

	lh := m.listHeight()
	if m.err != nil {
		b.WriteString(sStatus.Render("error: "+m.err.Error()) + "\n")
		lh--
	}

	// list
	rows := 0
	for i := m.offset; i < len(m.view) && rows < lh; i++ {
		b.WriteString(m.renderRow(m.view[i], i == m.cursor) + "\n")
		rows++
	}
	if len(m.view) == 0 && !m.loading {
		b.WriteString(sDim.Render("  no sessions match") + "\n")
		rows++
	}
	for ; rows < lh; rows++ {
		b.WriteString("\n")
	}

	// detail
	if m.preview {
		b.WriteString(sBorder.Render(strings.Repeat("─", m.width)) + "\n")
		b.WriteString(m.renderDetail())
	}

	b.WriteString(m.footer(m.sessionsHelp()))
	return b.String()
}

func (m model) sessionsHelp() string {
	items := [][2]string{{"↑↓", "move"}, {"enter", "open"}}
	if m.active != nil {
		items = append(items, [2]string{"tab", "to pane"}, [2]string{"\\", "hide/show pane"}, [2]string{"x", "stop"})
	}
	items = append(items, [][2]string{
		{"/", "filter"}, {"s", "sort"}, {"l", "live"}, {"c", "this dir"}, {"p", "preview"},
		{"r", "rename"}, {"A", "adopt as worker"}, {"z/Z", "hide/show hidden"}, {"y/Y", "copy id/cmd"}, {"R", "reload"}, {"1", "board"}, {"q", "quit"},
	}...)
	return helpLine(m.width, items)
}

func (m model) renderRow(s *Session, sel bool) string {
	w := m.width
	marker := "  "
	if _, open := m.panes[s.ID]; open {
		marker = stateIcon(m.stateOf(s.ID).State) + " "
	} else if a := m.store.Agent(s.ID); a != nil {
		marker = sWorker.Render("⚙ ")
	} else if s.Live {
		if s.LiveStatus == "busy" {
			marker = sBusy.Render("● ")
		} else {
			marker = sLive.Render("● ")
		}
	}
	when := pad(ago(s.Updated()), 5)
	projW := 22
	branchW := 14
	cntW := 5
	if w < 100 {
		projW, branchW = 16, 0
	}
	titleW := w - 2 - 5 - 1 - projW - 1 - cntW - 1 - branchW - 2
	if titleW < 10 {
		titleW = 10
	}
	proj := pad(m.shortProject(s), projW)
	title := pad(s.DisplayTitle(), titleW)
	cnt := padLeft(fmt.Sprint(s.Prompts), cntW)
	br := ""
	if branchW > 0 {
		br = " " + pad(s.Branch, branchW)
	}

	if sel {
		line := when + " " + proj + " " + title + " " + cnt + br
		return marker + sSel.Render(pad(line, w-2))
	}
	return marker + sDim.Render(when) + " " + sProj.Render(proj) + " " + title + " " +
		sDim.Render(cnt) + sBranch.Render(br)
}

func (m model) shortProject(s *Session) string {
	if s.Cwd == "" {
		return s.ProjectDir
	}
	if s.Cwd == m.home {
		return "~"
	}
	return filepath.Base(s.Cwd)
}

func (m model) renderDetail() string {
	s := m.selected()
	lines := make([]string, 0, detailH)
	if s == nil {
		for len(lines) < detailH {
			lines = append(lines, "")
		}
		return strings.Join(lines, "\n") + "\n"
	}
	vw := m.width - 11
	row := func(label, val string) {
		lines = append(lines, sLabel.Render(label)+" "+runewidth.Truncate(val, vw, "…"))
	}
	row("title", s.DisplayTitle())
	row("id", s.ID)
	row("dir", m.tildify(s.Cwd))
	meta := fmt.Sprintf("%s → %s (%s)", s.Created().Local().Format("Jan 2 15:04"),
		s.Updated().Local().Format("Jan 2 15:04"), dur(s.Updated().Sub(s.Created())))
	row("time", meta)
	stats := fmt.Sprintf("%d prompts · %d msgs · %s", s.Prompts, s.Messages, humanSize(s.Size))
	if s.Subagents > 0 {
		stats += fmt.Sprintf(" · %d subagents", s.Subagents)
	}
	if s.Branch != "" {
		stats += " · branch " + s.Branch
	}
	row("stats", stats)
	mv := s.Model
	if s.Version != "" {
		mv += "  (claude " + s.Version + ")"
	}
	row("model", mv)
	if s.Live {
		row("live", fmt.Sprintf("pid %d · %s · %s", s.PID, s.LiveStatus, s.LiveName))
	} else {
		row("live", sDim.Render("no"))
	}
	// first prompt may wrap to 2 lines
	first := wrap(s.FirstPrompt, vw, 2)
	for i, l := range first {
		label := ""
		if i == 0 {
			label = "first"
		}
		lines = append(lines, sLabel.Render(label)+" "+l)
	}
	if len(first) == 0 {
		row("first", "")
	}
	row("last", s.LastPrompt)
	for len(lines) < detailH {
		lines = append(lines, "")
	}
	return strings.Join(lines[:detailH], "\n") + "\n"
}

func (m model) tildify(p string) string {
	if m.home != "" && strings.HasPrefix(p, m.home) {
		return "~" + p[len(m.home):]
	}
	return p
}

// ---------- helpers ----------

func pad(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = strings.ReplaceAll(s, "\n", " ")
	return runewidth.FillRight(runewidth.Truncate(s, w, "…"), w)
}

func padLeft(s string, w int) string {
	return runewidth.FillLeft(runewidth.Truncate(s, w, ""), w)
}

func wrap(s string, w, max int) []string {
	if s == "" || w <= 0 {
		return nil
	}
	var out []string
	for s != "" && len(out) < max {
		if runewidth.StringWidth(s) <= w {
			out = append(out, s)
			break
		}
		if len(out) == max-1 {
			out = append(out, runewidth.Truncate(s, w, "…"))
			break
		}
		cut := runewidth.Truncate(s, w, "")
		if i := strings.LastIndex(cut, " "); i > w/2 {
			cut = cut[:i]
		}
		out = append(out, cut)
		s = strings.TrimLeft(s[len(cut):], " ")
	}
	return out
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%dmo", int(d.Hours()/24/30))
	default:
		return fmt.Sprintf("%dy", int(d.Hours()/24/365))
	}
}

func dur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func copyText(s string) error {
	var cmd *exec.Cmd
	switch {
	case hasBin("pbcopy"):
		cmd = exec.Command("pbcopy")
	case hasBin("wl-copy"):
		cmd = exec.Command("wl-copy")
	case hasBin("xclip"):
		cmd = exec.Command("xclip", "-selection", "clipboard")
	case hasBin("clip.exe"): // WSL: the Windows clipboard
		cmd = exec.Command("clip.exe")
	default:
		return fmt.Errorf("no clipboard tool found")
	}
	cmd.Stdin = strings.NewReader(s)
	return cmd.Run()
}

func stripANSI(s string) string { return ansi.Strip(s) }

func home() string { h, _ := os.UserHomeDir(); return h }

func hasBin(n string) bool { _, err := exec.LookPath(n); return err == nil }

// sessionHidden: sessions you hid, and cccos's own agents (they are on the
// board). A session open in a pane always shows.
func (m *model) sessionHidden(s *Session) bool {
	if _, open := m.panes[s.ID]; open {
		return false
	}
	return m.store.Hidden[s.ID] || m.store.Agent(s.ID) != nil
}
