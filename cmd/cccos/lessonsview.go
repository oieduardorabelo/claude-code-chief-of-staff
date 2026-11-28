package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// The lessons view (5): every lesson by scope, newest first, with keys to
// fix them. Lessons are added automatically; this is where you review.

type lrow struct {
	scope string
	l     *Lesson // nil for a scope header
}

func (m *model) lessonRows() []lrow {
	var out []lrow
	for _, sc := range m.allScopes() {
		ls := m.LessonsIn(sc)
		if len(ls) == 0 {
			continue
		}
		out = append(out, lrow{scope: sc})
		for _, l := range ls {
			out = append(out, lrow{scope: sc, l: l})
		}
	}
	return out
}

// refreshLessonCount recounts lessons added since you last looked, for the
// inbox digest. Reading files on every frame would be wasteful.
func (m *model) refreshLessonCount() {
	n := 0
	for _, sc := range m.allScopes() {
		for _, l := range m.LessonsIn(sc) {
			if l.Created.After(m.store.LessonsSeen) {
				n++
			}
		}
	}
	m.newLessons = n
}

func (s *Store) SetLessonsSeen(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LessonsSeen = t
	_ = s.saveLocked()
}

type editorDoneMsg struct{ err error }

func (m *model) lessonsKey(key, armed string) tea.Cmd {
	rows := m.lessonRows()
	sel := func() *Lesson {
		if m.lcur2 >= 0 && m.lcur2 < len(rows) {
			return rows[m.lcur2].l
		}
		return nil
	}
	move := func(d int) {
		for i := m.lcur2 + d; i >= 0 && i < len(rows); i += d {
			if rows[i].l != nil {
				m.lcur2 = i
				return
			}
		}
	}
	defer m.refreshLessonCount()
	if m.lcur2 < 0 || m.lcur2 >= len(rows) || rows[m.lcur2].l == nil {
		m.lcur2 = -1
		move(1) // land on the first lesson, as the view does
	}
	switch key {
	case "up", "k", "ctrl+p":
		move(-1)
	case "down", "j", "ctrl+n":
		move(1)
	case "a":
		return m.startAsk("new lesson", []askField{
			{"scope (user, repo:<name>, stream:<id>, role:worker|pm|chief)", "user"}, {"lesson", ""}, {"why (optional)", ""},
		}, func(m *model, v []string) error {
			scope, err := m.resolveScope("", v[0], "")
			if err != nil {
				return err
			}
			_, msg, err := m.Learn(scope, v[1], v[2], "user")
			if err == nil {
				m.status = msg
			}
			return err
		})
	case "e":
		if l := sel(); l != nil {
			id := l.ID
			return m.startAsk("edit lesson "+id, []askField{{"lesson", l.Text}}, func(m *model, v []string) error {
				return m.UpdateLesson(id, v[0])
			})
		}
	case "E":
		if l := sel(); l != nil {
			editor := os.Getenv("VISUAL")
			if editor == "" {
				editor = os.Getenv("EDITOR")
			}
			if editor == "" {
				editor = "vi"
			}
			return tea.ExecProcess(exec.Command(editor, l.Path), func(err error) tea.Msg { return editorDoneMsg{err} })
		}
	case "d":
		if l := sel(); l != nil {
			if err := m.DeleteLesson(l.ID); err != nil {
				m.status = err.Error()
			} else {
				m.status = "deleted " + l.ID + " · u to undo"
			}
		}
	case "u":
		if msg, err := m.UndoLesson(); err != nil {
			m.status = err.Error()
		} else {
			m.status = msg
		}
	case "p":
		if l := sel(); l != nil {
			if armed != "p"+l.ID {
				m.armed = "p" + l.ID
				m.status = "p again to add this to the repo's CLAUDE.md (shared with everyone using the repo)"
				break
			}
			if msg, err := m.PromoteLesson(l.ID); err != nil {
				m.status = err.Error()
			} else {
				m.status = msg
			}
		}
	}
	return nil
}

func (m model) lessonsView() string {
	var b strings.Builder
	w := m.width
	rows := m.lessonRows()
	total := 0
	for _, r := range rows {
		if r.l != nil {
			total++
		}
	}
	b.WriteString(m.header(sDim.Render(fmt.Sprintf("  %d lessons", total))) + "\n\n")
	lh := m.height - 4 - 3
	cur := m.lcur2
	if cur >= len(rows) || (cur < len(rows) && cur >= 0 && rows[cur].l == nil) {
		for i, r := range rows { // land on the first lesson
			if r.l != nil {
				cur = i
				break
			}
		}
	}
	start := 0
	if cur >= lh {
		start = cur - lh + 1
	}
	n := 0
	for i := start; i < len(rows) && n < lh; i++ {
		r := rows[i]
		var line string
		if r.l == nil {
			line = sBold.Render(m.scopeLabel(r.scope)) + sDim.Render("  "+r.scope)
		} else {
			mark := "  "
			if r.l.IsNew() {
				mark = sNeedYou.Render("• ")
			}
			line = "  " + mark + runewidth.Truncate(strings.ReplaceAll(r.l.Text, "\n", " "), w-16, "…")
			line = fit(line, w-10) + sDim.Render(fmt.Sprintf(" %6s", r.l.Created.Format("Jan 2")))
			if i == cur {
				line = sSel.Render(fit(stripANSI(line), w))
			}
		}
		b.WriteString(line + "\n")
		n++
	}
	if total == 0 {
		b.WriteString(sDim.Render("  no lessons yet · agents add them as they learn, or press a") + "\n")
		n++
	}
	for ; n < lh; n++ {
		b.WriteString("\n")
	}
	// detail
	b.WriteString(sBorder.Render(strings.Repeat("─", w)) + "\n")
	var d [2]string
	if cur >= 0 && cur < len(rows) && rows[cur].l != nil {
		l := rows[cur].l
		d[0] = sLabel.Render("why") + " " + runewidth.Truncate(l.Why, w-11, "…")
		d[1] = sLabel.Render("from") + " " + runewidth.Truncate(l.Source+"  ·  "+m.tildify(l.Path), w-11, "…")
	}
	b.WriteString(d[0] + "\n" + d[1] + "\n")
	b.WriteString(m.footer(helpLine(w, [][2]string{{"↑↓", "move"}, {"e", "edit"}, {"E", "in $EDITOR"}, {"d", "delete"},
		{"u", "undo"}, {"a", "add"}, {"p p", "to CLAUDE.md"}, {"1", "board"}, {"q", "quit"}})))
	return b.String()
}
