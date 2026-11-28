package main

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	uv "github.com/charmbracelet/ultraviolet"
)

// noMouse turns off mouse capture (cccos -no-mouse), for native text selection.
var noMouse bool

// listTop is the screen row of the first list row in every left view
// (tabs line, then a blank or filter line).
const listTop = 2

// mouse routes mouse events: the right pane gets real mouse events (so the
// wheel scrolls Claude), the left side scrolls and selects rows. A click
// on either side moves focus there.
func (m model) mouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	inPane := m.showPane() && msg.X > m.width
	if inPane {
		px, py := msg.X-m.width-1, msg.Y-1 // separator column, pane header row
		if py < 0 {
			if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
				m.focusPane = true
			}
			return m, nil
		}
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
			m.focusPane = true
			m.markSeen(m.active.s.ID)
		}
		m.active.sendMouse(msg, px, py)
		return m, nil
	}

	if msg.Y == 0 && msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
		if t := m.tabAt(msg.X); t >= 0 {
			m.focusPane = false
			m.tab = t
			if t == viewLog {
				m.events = readEvents(2000)
			}
			if t == viewLessons {
				m.openLessons()
			}
			return m, nil
		}
	}
	switch {
	case msg.Button == tea.MouseButtonWheelUp:
		m.scrollList(-1)
	case msg.Button == tea.MouseButtonWheelDown:
		m.scrollList(1)
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft:
		m.focusPane = false
		if m.ask == nil {
			m.clickRow(msg.Y - listTop)
		}
	}
	return m, nil
}

func (m *model) scrollList(d int) {
	switch m.tab {
	case viewBoard:
		m.bcur += d
		m.bclamp()
	case viewSessions:
		m.cursor += d
		m.clamp()
	case viewInbox:
		m.icur += d
		if n := len(m.inbox()); m.icur >= n {
			m.icur = n - 1
		}
		if m.icur < 0 {
			m.icur = 0
		}
	case viewLog:
		m.lcur -= d // wheel up goes back in time
		if m.lcur < 0 {
			m.lcur = 0
		}
	}
}

// clickRow selects the list row at the given offset from the list top.
func (m *model) clickRow(i int) {
	if i < 0 {
		return
	}
	switch m.tab {
	case viewBoard:
		if i < m.bListH() && m.boff+i < len(m.rows()) {
			m.bcur = m.boff + i
		}
	case viewSessions:
		if i < m.listHeight() && m.offset+i < len(m.view) {
			m.cursor = m.offset + i
		}
	case viewInbox:
		lh := m.height - 4
		start := 0
		if m.icur >= lh {
			start = m.icur - lh + 1
		}
		if i < lh && start+i < len(m.inbox()) {
			m.icur = start + i
		}
	}
}

// sendMouse forwards a mouse event to the child at pane coordinates. The
// emulator only sends it if the child turned mouse reporting on, using the
// encoding the child asked for.
func (p *pane) sendMouse(msg tea.MouseMsg, x, y int) {
	if p.exited.Load() || x < 0 || y < 0 || x >= p.w || y >= p.h {
		return
	}
	var mod uv.KeyMod
	if msg.Shift {
		mod |= uv.ModShift
	}
	if msg.Alt {
		mod |= uv.ModAlt
	}
	if msg.Ctrl {
		mod |= uv.ModCtrl
	}
	btn := map[tea.MouseButton]uv.MouseButton{
		tea.MouseButtonLeft: uv.MouseLeft, tea.MouseButtonMiddle: uv.MouseMiddle, tea.MouseButtonRight: uv.MouseRight,
		tea.MouseButtonWheelUp: uv.MouseWheelUp, tea.MouseButtonWheelDown: uv.MouseWheelDown,
		tea.MouseButtonWheelLeft: uv.MouseWheelLeft, tea.MouseButtonWheelRight: uv.MouseWheelRight,
	}[msg.Button]
	ev := uv.Mouse{X: x, Y: y, Button: btn, Mod: mod}
	wheel := tea.MouseEvent(msg).IsWheel()
	if !p.mouseOn.Load() {
		// the child doesn't take the mouse: behave like a terminal
		if wheel {
			p.mu.RLock()
			alt := p.emu.IsAltScreen()
			p.mu.RUnlock()
			switch {
			case alt && msg.Button == tea.MouseButtonWheelUp:
				p.write(strings.Repeat("\x1b[A", 3)) // alternate scroll: arrows
			case alt && msg.Button == tea.MouseButtonWheelDown:
				p.write(strings.Repeat("\x1b[B", 3))
			case msg.Button == tea.MouseButtonWheelUp:
				p.scrollBy(3) // inline app: scroll our scrollback
			case msg.Button == tea.MouseButtonWheelDown:
				p.scrollBy(-3)
			}
		}
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case wheel:
		p.emu.SendMouse(uv.MouseWheelEvent(ev))
	case msg.Action == tea.MouseActionPress:
		p.emu.SendMouse(uv.MouseClickEvent(ev))
	case msg.Action == tea.MouseActionRelease:
		p.emu.SendMouse(uv.MouseReleaseEvent(ev))
	case msg.Action == tea.MouseActionMotion:
		p.emu.SendMouse(uv.MouseMotionEvent(ev))
	}
}
