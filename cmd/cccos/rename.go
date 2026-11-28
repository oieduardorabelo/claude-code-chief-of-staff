package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// Session names are kept in sync with Claude, so `claude --resume` outside
// cccos shows the same names. A Claude session's name is its last
// "custom-title" record (written by --name and /rename).

func transcriptPath(id string) string {
	m, _ := filepath.Glob(filepath.Join(claudeDir(), "projects", "*", id+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// lastCustomTitle is the session's current Claude name, or "".
func lastCustomTitle(id string) string {
	p := transcriptPath(id)
	if p == "" {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	title := ""
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, []byte(`"custom-title"`)) {
			var rec struct {
				Type        string `json:"type"`
				CustomTitle string `json:"customTitle"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.Type == "custom-title" {
				title = rec.CustomTitle
			}
		}
		if err != nil {
			return title
		}
	}
}

// appendTitle names a session that is not running, the same way /rename
// does: one custom-title record appended to its transcript.
func appendTitle(id, name string) error {
	p := transcriptPath(id)
	if p == "" {
		return nil // never saved yet; --name applies it on first launch
	}
	// same field order as Claude's own records
	b, _ := json.Marshal(struct {
		Type        string `json:"type"`
		CustomTitle string `json:"customTitle"`
		SessionID   string `json:"sessionId"`
	}{"custom-title", name, id})
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// claudeName is the Claude session name for an agent.
func (m *model) claudeName(a *Agent) string {
	if a.Name != "" {
		return a.Name
	}
	if a.Role == "chief" {
		return "cccos chief"
	}
	if a.Role == "pm" {
		var n []string
		for _, st := range m.streamsOf(a) {
			n = append(n, st.Name)
		}
		return "pm · " + strings.Join(n, ", ")
	}
	if t := m.store.Task(a.Task); t != nil {
		n := t.Title
		if st := m.store.Stream(t.Stream); st != nil {
			n = st.Name + " · " + n
		}
		if r := []rune(n); len(r) > 60 {
			n = string(r[:59]) + "…"
		}
		return n
	}
	return a.Short()
}

// syncNameFromClaude adopts a name set inside Claude (/rename) since cccos
// last named the session, so cccos doesn't overwrite it.
func (m *model) syncNameFromClaude(a *Agent) {
	t := lastCustomTitle(a.ID)
	if t == "" || t == a.LastTitle || a.LastTitle == "" {
		return
	}
	if err := m.checkName(a.ID, t); err != nil {
		return // e.g. clashes with another agent: keep ours
	}
	_ = m.store.SetName(a.ID, t, t)
}

func cleanName(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60])
	}
	return s
}

// checkName keeps names usable as message addresses.
func (m *model) checkName(id, name string) error {
	if name == "" {
		return fmt.Errorf("name is empty")
	}
	switch strings.ToLower(name) {
	case "chief", "user", "me", "cccos", "human":
		if a := m.store.Agent(id); a == nil || a.Role != "chief" || !strings.EqualFold(name, "chief") {
			return fmt.Errorf("%q is reserved", name)
		}
	}
	for _, a := range m.store.Agents {
		if a.ID != id && (strings.EqualFold(a.Name, name) || strings.EqualFold(a.Short(), name)) {
			return fmt.Errorf("%q is already used by another agent", name)
		}
	}
	return nil
}

// rename names a session (agent or plain) in cccos and in Claude.
func (m *model) rename(id, name string) (string, error) {
	name = cleanName(name)
	if err := m.checkName(id, name); err != nil {
		return "", err
	}
	a := m.store.Agent(id)
	if a != nil {
		if err := m.store.SetName(a.ID, name, name); err != nil {
			return "", err
		}
		id = a.ID
	}
	how := ""
	if p, ok := m.panes[id]; ok && !p.exited.Load() {
		// running: let Claude do it, so its prompt box and title update too
		m.queue[id] = append(m.queue[id], &message{From: "cccos", To: id, Kind: "cmd", Text: "/rename " + name})
		m.deliver()
		if a != nil {
			p.s.Title, _ = m.agentArgs(a, false)
		} else {
			p.s.Title = name
		}
		how = "renamed (typed /rename into the session)"
		if len(m.queue[id]) > 0 {
			how = "renamed · /rename is typed in when the session is idle"
		}
	} else {
		if err := appendTitle(id, name); err != nil {
			return "", err
		}
		how = "renamed (Claude's session name updated)"
	}
	for _, s := range m.all {
		if s.ID == id {
			s.Title = name
		}
	}
	m.store.Log("rename", id, name)
	return how, nil
}

// ---------- store ----------

func (s *Store) SetName(id, name, lastTitle string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.Agent(id)
	if a == nil {
		return fmt.Errorf("no agent %q", id)
	}
	a.Name, a.LastTitle = name, lastTitle
	return s.saveLocked()
}

func (s *Store) SetLastTitle(id, title string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.Agent(id); a != nil && a.LastTitle != title {
		a.LastTitle = title
		_ = s.saveLocked()
	}
}

func (s *Store) RenameTask(id, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.Task(id)
	if t == nil {
		return fmt.Errorf("no task %q", id)
	}
	if title = strings.TrimSpace(title); title == "" {
		return fmt.Errorf("title is empty")
	}
	t.Title = title
	s.logLocked("task.rename", id, title)
	return s.saveLocked()
}

func (s *Store) RenameStream(id, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Stream(id)
	if st == nil {
		return fmt.Errorf("no stream %q", id)
	}
	if name = strings.TrimSpace(name); name == "" {
		return fmt.Errorf("name is empty")
	}
	st.Name = name
	s.logLocked("stream.rename", id, name)
	return s.saveLocked()
}

// ---------- UI ----------

func (m *model) askRename(id, current string) tea.Cmd {
	return m.startAsk("rename (also renames the Claude session)", []askField{{"name", current}}, func(m *model, v []string) error {
		res, err := m.rename(id, v[0])
		if err == nil {
			m.status = res
		}
		return err
	})
}

func (m *model) askRenameTask(t *Task) tea.Cmd {
	return m.startAsk("rename task "+t.ID, []askField{{"title", t.Title}}, func(m *model, v []string) error {
		return m.store.RenameTask(t.ID, v[0])
	})
}

func (m *model) askRenameStream(st *Stream) tea.Cmd {
	return m.startAsk("rename stream "+st.ID+" (its id stays)", []askField{{"name", st.Name}}, func(m *model, v []string) error {
		return m.store.RenameStream(st.ID, v[0])
	})
}

// ---------- RPC / CLI ----------

func init() {
	handlers["rename"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Target, Name string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if t := c.store.Task(a.Target); t != nil {
			return "task " + t.ID + " renamed", c.store.RenameTask(t.ID, a.Name)
		}
		if st := c.store.Stream(a.Target); st != nil {
			return "stream " + st.ID + " renamed", c.store.RenameStream(st.ID, a.Name)
		}
		id := a.Target
		if ag := c.store.Agent(a.Target); ag != nil {
			id = ag.ID
		} else if transcriptPath(id) == "" {
			return nil, fmt.Errorf("no agent, task, stream or claude session %q", a.Target)
		}
		if c.m != nil {
			return c.m.rename(id, a.Name)
		}
		// cccos not running: nothing is open in it, so write the record
		m := &model{store: c.store}
		name := cleanName(a.Name)
		if err := m.checkName(id, name); err != nil {
			return nil, err
		}
		if ag := c.store.Agent(id); ag != nil {
			if err := c.store.SetName(id, name, name); err != nil {
				return nil, err
			}
		}
		if err := appendTitle(id, name); err != nil {
			return nil, err
		}
		c.store.Log("rename", id, name)
		return "renamed (Claude's session name updated)", nil
	}
}

func cmdRename(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: cccos rename <worker|task|stream|session id> <new name>")
	}
	var out string
	if err := call("rename", map[string]string{"target": args[0], "name": strings.Join(args[1:], " ")}, &out); err != nil {
		return err
	}
	fmt.Println(out)
	return nil
}
