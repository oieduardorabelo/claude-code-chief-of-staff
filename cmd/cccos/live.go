package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Live states of a claude session running inside cccos, fed by hooks.
const (
	stStarting = "starting"
	stWorking  = "working"
	stIdle     = "idle"  // finished its turn, waiting for input
	stNeeds    = "needs" // waiting on a permission prompt or question
	stStopped  = "stopped"
)

type liveState struct {
	State string
	Msg   string
	Since time.Time
}

// stateOf is the live state of any session id, given its pane.
func (m model) stateOf(id string) liveState {
	if _, ok := m.panes[id]; !ok {
		return liveState{State: stStopped}
	}
	if ls, ok := m.live[id]; ok {
		return *ls
	}
	return liveState{State: stStarting}
}

func stateBadge(s string) string {
	switch s {
	case stWorking:
		return sBusy.Render("● working")
	case stIdle:
		return sLive.Render("○ idle")
	case stNeeds:
		return sNeedYou.Render("◆ needs you")
	case stStarting:
		return sDim.Render("◌ starting")
	}
	return sDim.Render("○ stopped")
}

func stateIcon(s string) string {
	switch s {
	case stWorking:
		return sBusy.Render("●")
	case stIdle:
		return sLive.Render("○")
	case stNeeds:
		return sNeedYou.Render("◆")
	case stStarting:
		return sDim.Render("◌")
	}
	return sDim.Render("○")
}

// setLive records a state change from a hook.
func (m *model) setLive(id, state, msg string) {
	ls, ok := m.live[id]
	if !ok {
		ls = &liveState{}
		m.live[id] = ls
	}
	if ls.State != state {
		ls.Since = time.Now()
		m.store.Log("agent."+state, id, msg)
	}
	ls.State, ls.Msg = state, msg
}

// markSeen is called when you look at a session; it clears its inbox item.
func (m *model) markSeen(id string) { m.seen[id] = time.Now() }

// ---------- inbox ----------

type inboxItem struct {
	key  string // for dismiss
	when time.Time
	icon string
	text string
	pane string // session id to open, if any
	prio int    // lower first
}

// inbox lists what needs your attention, most urgent first.
func (m model) inbox() []inboxItem {
	var out []inboxItem
	label := func(id string) string {
		if a := m.store.Agent(id); a != nil {
			s := a.Label()
			if t := m.store.Task(a.Task); t != nil {
				s += " " + t.ID
			}
			return s
		}
		if p, ok := m.panes[id]; ok {
			return p.s.DisplayTitle()
		}
		return id[:8]
	}
	for id, ls := range m.live {
		if _, open := m.panes[id]; !open {
			continue
		}
		if m.focusPane && m.active != nil && m.active.s.ID == id {
			continue // you are looking at it
		}
		seen := m.seen[id]
		if !ls.Since.After(seen) {
			continue
		}
		switch ls.State {
		case stNeeds:
			msg := ls.Msg
			if msg == "" {
				msg = "waiting for you"
			}
			out = append(out, inboxItem{"live:" + id, ls.Since, sNeedYou.Render("◆"), label(id) + ": " + msg, id, 0})
		case stIdle:
			if c := m.chief(); c != nil && c.ID == id {
				continue // an idle chief is normal, not news
			}
			out = append(out, inboxItem{"live:" + id, ls.Since, sLive.Render("○"), label(id) + " finished its turn, waiting for input", id, 2})
		}
	}
	for _, t := range m.store.Tasks {
		if t.Status != "done" {
			continue
		}
		if a := m.mergeTarget(t); a != nil {
			key := "merge:" + a.ID
			if !m.dismissed[key] {
				repo := ""
				if r := m.store.Repo(a.Repo); r != nil {
					repo = " into " + r.Name
				}
				out = append(out, inboxItem{key, t.Updated, sMsg.Render("⎇"), t.ID + " ready to merge" + repo + " (" + a.Branch + ") · M M on the board", "", 2})
			}
		}
	}
	if m.newLessons > 0 {
		out = append(out, inboxItem{"lessons", time.Now(), sMsg.Render("📘"),
			fmt.Sprintf("%d new lessons since you last looked · enter to review", m.newLessons), "", 4})
	}
	for _, msg := range m.mail {
		key := fmt.Sprintf("mail:%d", msg.ID)
		if m.dismissed[key] {
			continue
		}
		prio, icon := 2, sMsg.Render("✉")
		if msg.Kind == "question" {
			prio, icon = 0, sNeedYou.Render("?")
		} else if time.Since(msg.When) > archiveAfter {
			continue // plain messages expire after a day; questions wait for you
		}
		out = append(out, inboxItem{key, msg.When, icon, m.nameOf(msg.From) + ": " + msg.Text, msg.From, prio})
	}
	for _, t := range m.store.Tasks {
		key := "task:" + t.ID + ":" + t.Status
		if m.dismissed[key] {
			continue
		}
		var pane string
		if a := m.latestAgent(t); a != nil {
			pane = a.ID
		}
		switch {
		case t.Status == "blocked":
			out = append(out, inboxItem{key, t.Updated, sRed.Render("⏸"), t.ID + " blocked: " + firstNonEmpty(t.Note, t.Title), pane, 1})
		case t.Status == "done" && t.Updated.After(m.started) && time.Since(t.Updated) < archiveAfter:
			out = append(out, inboxItem{key, t.Updated, sLive.Render("✓"), t.ID + " done: " + firstNonEmpty(t.Note, t.Title), pane, 3})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].prio != out[j].prio {
			return out[i].prio < out[j].prio
		}
		return out[i].when.After(out[j].when)
	})
	return out
}

func (m model) needsYouCount() int {
	n := 0
	for _, it := range m.inbox() {
		if it.prio <= 1 {
			n++
		}
	}
	return n
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

func (m *model) inboxKey(key string) tea.Cmd {
	items := m.inbox()
	switch key {
	case "up", "k", "ctrl+p":
		m.icur--
	case "down", "j", "ctrl+n":
		m.icur++
	case "enter":
		if m.icur < len(items) {
			it := items[m.icur]
			if it.key == "lessons" {
				m.openLessons()
				break
			}
			if strings.HasPrefix(it.key, "merge:") {
				if a := m.store.Agent(strings.TrimPrefix(it.key, "merge:")); a != nil {
					m.tab = viewBoard
					m.moveTo("t:" + a.Task)
					m.status = "M M merges it"
				}
				break
			}
			if it.pane == "" {
				m.status = "nothing to open for this item"
				break
			}
			if a := m.store.Agent(it.pane); a != nil {
				m.openOrResume(a)
			} else if p, ok := m.panes[it.pane]; ok {
				m.active, m.focusPane = p, true
				m.layout()
			}
			m.markSeen(it.pane)
			if !strings.HasPrefix(it.key, "live:") {
				m.dismissed[it.key] = true
			}
		}
	case "d":
		if m.icur < len(items) && items[m.icur].key == "lessons" {
			m.store.SetLessonsSeen(time.Now())
			m.refreshLessonCount()
			break
		}
		if m.icur < len(items) {
			it := items[m.icur]
			if strings.HasPrefix(it.key, "live:") {
				m.markSeen(it.pane)
			} else {
				m.dismissed[it.key] = true
			}
		}
	case "m":
		if m.icur < len(items) && items[m.icur].pane != "" {
			return m.askMessage(items[m.icur].pane)
		}
	case "D":
		for _, it := range items {
			if strings.HasPrefix(it.key, "live:") {
				m.markSeen(it.pane)
			} else {
				m.dismissed[it.key] = true
			}
		}
	}
	if n := len(m.inbox()); m.icur >= n {
		m.icur = n - 1
	}
	if m.icur < 0 {
		m.icur = 0
	}
	return nil
}

func (m model) inboxView() string {
	var b strings.Builder
	w := m.width
	items := m.inbox()
	b.WriteString(m.tabs() + sDim.Render(fmt.Sprintf("  %d items", len(items))) + "\n\n")
	lh := m.height - 4
	n := 0
	start := 0
	if m.icur >= lh {
		start = m.icur - lh + 1
	}
	for i := start; i < len(items) && n < lh; i++ {
		it := items[i]
		when := sDim.Render(pad(ago(it.when), 4))
		line := " " + it.icon + " " + when + " " + runewidth.Truncate(it.text, w-10, "…")
		if i == m.icur {
			line = sSel.Render(fit(stripANSI(line), w))
		}
		b.WriteString(line + "\n")
		n++
	}
	if len(items) == 0 {
		b.WriteString(sDim.Render("  all clear · nothing needs you") + "\n")
		n++
	}
	for ; n < lh; n++ {
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(m.footer(helpLine(w, [][2]string{{"↑↓", "move"}, {"enter", "open"}, {"m", "reply"}, {"d", "dismiss"},
		{"D", "dismiss all"}, {"1", "board"}, {"2", "sessions"}, {"q", "quit"}})))
	return b.String()
}
