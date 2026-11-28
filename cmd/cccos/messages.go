package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// A message between agents, the chief and the user. Messages to an agent
// wait in its queue and are typed into its terminal when it is idle and
// you are not typing in it. Messages to the user land in the inbox.
type message struct {
	ID   int
	From string // session id, or "user"
	To   string // session id, or "user"
	Kind string // "", "question", "report"
	Text string
	When time.Time
}

const toUser = "user"

// chiefID is the running chief agent, if any.
func (m *model) chiefID() string {
	for _, a := range m.store.Agents {
		if a.Role == "chief" {
			if _, ok := m.panes[a.ID]; ok {
				return a.ID
			}
		}
	}
	return ""
}

// resolve turns "chief", "user", an agent name or a session id into a
// recipient. With no chief running, messages for the chief go to the user.
func (m *model) resolve(to string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(to)) {
	case "user", "me", "human":
		return toUser, nil
	case "chief", "chief of staff", "cccos":
		if id := m.chiefID(); id != "" {
			return id, nil
		}
		return toUser, nil
	}
	if a := m.store.Agent(to); a != nil {
		return a.ID, nil
	}
	if _, ok := m.panes[to]; ok {
		return to, nil
	}
	return "", fmt.Errorf("no agent named %q (use chief, user, or a name from the board)", to)
}

// who names a sender for humans and agents.
func (m *model) who(id string) string {
	if id == toUser {
		return "the user"
	}
	if id == "cccos" {
		return "cccos"
	}
	if a := m.store.Agent(id); a != nil {
		if a.Role == "chief" {
			return "the chief"
		}
		if t := m.store.Task(a.Task); t != nil {
			return fmt.Sprintf("%s (worker on %s %q)", a.Label(), t.ID, t.Title)
		}
		return a.Label()
	}
	if p, ok := m.panes[id]; ok {
		return p.s.DisplayTitle()
	}
	return id
}

func (m *model) nameOf(id string) string {
	if a := m.store.Agent(id); a != nil {
		return a.Label()
	}
	return id
}

func (m *model) send(from, to, kind, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("empty message")
	}
	id, err := m.resolve(to)
	if err != nil {
		return "", err
	}
	// a worker's "chief" (and "pm") is its stream's PM, when it has one
	if w := m.store.Agent(from); w != nil && w.Role == "worker" {
		if low := strings.ToLower(strings.TrimSpace(to)); low == "chief" || low == "pm" {
			if t := m.store.Task(w.Task); t != nil {
				if pm := m.pmOf(t.Stream); pm != nil {
					id = pm.ID
				}
			}
		}
	}
	if id == from {
		return "", fmt.Errorf("cannot message yourself")
	}
	m.msgSeq++
	msg := &message{ID: m.msgSeq, From: from, To: id, Kind: kind, Text: text, When: time.Now()}
	m.store.Log("msg", m.nameOf(from)+"→"+m.nameOf(id), text)
	if id == toUser {
		m.mail = append(m.mail, msg)
		return "delivered to the user's inbox", nil
	}
	if from == toUser {
		// replying to an agent answers its open questions in the inbox
		for _, q := range m.mail {
			if q.From == id {
				m.dismissed[fmt.Sprintf("mail:%d", q.ID)] = true
			}
		}
	}
	m.queue[id] = append(m.queue[id], msg)
	// a resting PM or a stopped worker wakes up for its messages
	if a := m.store.Agent(id); a != nil && a.Role != "chief" {
		if _, running := m.panes[id]; !running && dirExists(a.Dir) {
			_, _ = m.openAgent(a, false, false)
		}
	}
	m.deliver()
	if len(m.queue[id]) == 0 {
		return "delivered to " + m.nameOf(id), nil
	}
	return "queued for " + m.nameOf(id) + "; it is typed in when they are idle", nil
}

// deliver types queued messages into idle agents.
func (m *model) deliver() {
	for id, q := range m.queue {
		if len(q) == 0 {
			continue
		}
		p, ok := m.panes[id]
		if !ok || p.exited.Load() || m.stateOf(id).State != stIdle {
			continue
		}
		if p.typed {
			continue // the user has a draft in this pane: don't type over it
		}
		var cmds []string // typed as-is, e.g. /rename
		var b strings.Builder
		for _, msg := range q {
			if msg.Kind == "cmd" {
				cmds = append(cmds, msg.Text)
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			fmt.Fprintf(&b, "[cccos] Message from %s:\n%s", m.who(msg.From), msg.Text)
			if msg.From != toUser && msg.From != "cccos" {
				fmt.Fprintf(&b, "\n(Reply with the cccos message tool, to: %q.)", m.replyName(msg.From))
			}
		}
		text := b.String()
		go func() {
			for _, c := range cmds {
				p.write(c)
				time.Sleep(150 * time.Millisecond)
				p.write("\r")
				time.Sleep(500 * time.Millisecond)
			}
			if text != "" {
				p.paste(text)
				time.Sleep(250 * time.Millisecond)
				p.write("\r")
			}
		}()
		m.queue[id] = nil
		if text != "" {
			m.setLive(id, stWorking, "") // local commands like /rename don't start a turn
		}
	}
}

func (m *model) replyName(id string) string {
	if a := m.store.Agent(id); a != nil {
		if a.Role == "chief" {
			return "chief"
		}
		return a.Label()
	}
	return id
}

// askMessage prompts you for a message to an agent.
func (m *model) askMessage(id string) tea.Cmd {
	return m.startAsk("message to "+m.nameOf(id), []askField{{"text", ""}}, func(m *model, v []string) error {
		res, err := m.send(toUser, id, "", v[0])
		if err == nil {
			m.status = res
		}
		return err
	})
}

func init() {
	handlers["agent.message"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ From, To, Text, Kind string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		if a.From == "" {
			a.From = toUser
		}
		return c.m.send(a.From, a.To, a.Kind, a.Text)
	}
	handlers["agent.report"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Agent, Status, Summary string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		ag := c.store.Agent(a.Agent)
		if ag == nil || ag.Task == "" {
			return nil, fmt.Errorf("you are not a worker on a task")
		}
		status := map[string]string{"progress": "doing", "blocked": "blocked", "done": "done"}[a.Status]
		if status == "" {
			return nil, fmt.Errorf("status must be progress, blocked or done")
		}
		cur := c.store.Task(ag.Task)
		if cur == nil {
			return nil, fmt.Errorf("no task %s", ag.Task)
		}
		// with a PM, "done" means "ready for review"; the PM decides
		pm := c.m.pmOf(cur.Stream)
		if status == "done" && pm != nil {
			status = "review"
		}
		t, err := c.store.SetTask(ag.Task, status, a.Summary)
		if err != nil {
			return nil, err
		}
		if pm != nil {
			text := fmt.Sprintf("report on %s: %s — %s", t.ID, a.Status, a.Summary)
			if status == "review" {
				text += fmt.Sprintf("\nReview it, then call review(%q, \"approve\" | \"changes\", note).", t.ID)
			}
			_, _ = c.m.send(ag.ID, pm.ID, "report", text)
			return fmt.Sprintf("recorded: %s is %s; your PM %s reviews it", t.ID, t.Status, pm.Label()), nil
		}
		defer c.m.maybeRetro(t.ID) // after this report turn, ask for lessons
		// without a PM the chief hears about every report
		if chief := c.m.chiefID(); chief != "" {
			_, _ = c.m.send(ag.ID, chief, "report", fmt.Sprintf("report on %s: %s — %s", t.ID, a.Status, a.Summary))
		}
		return fmt.Sprintf("recorded: %s is %s", t.ID, t.Status), nil
	}
}
