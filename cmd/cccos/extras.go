package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// ---------- events ----------

func readEvents(limit int) []Event {
	f, err := os.Open(filepath.Join(cosHome(), "events.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e Event
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// noisy events are left out of the log view and the export journal.
func noisy(kind string) bool {
	return kind == "agent.working" || kind == "agent.idle" || kind == "agent.starting"
}

func eventIcon(kind, text string) string {
	switch {
	case kind == "msg":
		return sMsg.Render("✉")
	case kind == "agent.needs":
		return sNeedYou.Render("◆")
	case kind == "agent.idle":
		return sLive.Render("○")
	case kind == "agent.working":
		return sBusy.Render("●")
	case kind == "agent.add", kind == "agent.adopt", kind == "agent.resume":
		return sWorker.Render("⚙")
	case kind == "agent.stop", kind == "agent.stopped":
		return sDim.Render("■")
	case strings.HasSuffix(kind, ".delete"):
		return sRed.Render("✗")
	case kind == "stream.add":
		return sBold.Render("▾")
	case kind == "task.add":
		return sDim.Render("+")
	case kind == "task.set":
		return taskIcon(strings.Fields(text + " x")[0])
	}
	return sDim.Render("·")
}

// eventText renders an event for people: agent ids become names.
func (m model) eventText(e Event) string {
	ref := e.Ref
	if a := m.store.Agent(ref); a != nil {
		ref = a.Label()
	}
	kind := strings.TrimPrefix(strings.TrimPrefix(e.Kind, "agent."), "task.")
	return strings.TrimSpace(fmt.Sprintf("%s %s %s", ref, sDim.Render(kind), e.Text))
}

func (m *model) logKey(key string) tea.Cmd {
	switch key {
	case "up", "k":
		m.lcur++
	case "down", "j":
		m.lcur--
	case "a":
		m.logAll = !m.logAll
	case "r":
		m.events = readEvents(2000)
	}
	if m.lcur < 0 {
		m.lcur = 0
	}
	return nil
}

func (m model) logView() string {
	var b strings.Builder
	w := m.width
	var evs []Event
	for _, e := range m.events {
		if m.logAll || !noisy(e.Kind) {
			evs = append(evs, e)
		}
	}
	mode := "key events"
	if m.logAll {
		mode = "all events"
	}
	b.WriteString(m.tabs() + sDim.Render(fmt.Sprintf("  %d %s", len(evs), mode)) + "\n\n")
	lh := m.height - 4
	// newest at the bottom; lcur scrolls back in time
	end := len(evs) - m.lcur
	if end < 0 {
		end = 0
	}
	start := end - lh
	if start < 0 {
		start = 0
	}
	n := 0
	day := ""
	for i := start; i < end; i++ {
		e := evs[i]
		d := e.TS.Local().Format("Mon Jan 2")
		ts := e.TS.Local().Format("15:04")
		if d != day && i == start {
			day = d
		}
		line := sDim.Render(ts) + " " + eventIcon(e.Kind, e.Text) + " " + m.eventText(e)
		b.WriteString(fit(strings.ReplaceAll(line, "\n", " "), w) + "\n")
		n++
	}
	if len(evs) == 0 {
		b.WriteString(sDim.Render("  nothing logged yet") + "\n")
		n++
	}
	for ; n < lh; n++ {
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(m.footer(helpLine(w, [][2]string{{"↑↓", "scroll"}, {"a", "all/key events"}, {"r", "reload"},
		{"1", "board"}, {"3", "inbox"}, {"q", "quit"}})))
	return b.String()
}

// ---------- adopt: turn a past session into a worker ----------

func (s *Store) Adopt(sessionID, task, dir string) (*Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Agent(sessionID) != nil {
		return nil, fmt.Errorf("session is already an agent")
	}
	t := s.Task(task)
	if t == nil {
		return nil, fmt.Errorf("no task %q", task)
	}
	a := &Agent{ID: sessionID, Role: "worker", Task: t.ID, Dir: dir, Created: time.Now()}
	if r, err := s.ensureRepoLocked(dir); err == nil {
		// an adopted session works in place: it holds its folder
		a.Repo, a.Locks = r.ID, []string{r.ID}
	}
	s.Agents = append(s.Agents, a)
	t.Agents = append(t.Agents, a.ID)
	if t.Status == "todo" {
		t.Status = "doing"
	}
	t.Updated = time.Now()
	s.logLocked("agent.adopt", a.ID, "on "+t.ID)
	return a, s.saveLocked()
}

func (m *model) askAdopt(s *Session) tea.Cmd {
	if m.store.Agent(s.ID) != nil {
		m.status = "already a worker"
		return nil
	}
	if s.Cwd == "" {
		m.status = "no dir recorded for this session"
		return nil
	}
	return m.startAsk("adopt as worker: "+s.DisplayTitle(),
		[]askField{{"task id (empty = new task from this session)", ""}}, func(m *model, v []string) error {
			a, err := adoptSession(m.store, s, v[0])
			if err != nil {
				return err
			}
			if p, ok := m.panes[s.ID]; ok {
				// reopen so it gets the worker prompt and cccos tools
				p.close()
				m.status = a.Label() + " adopted on " + a.Task + " · open it again (enter) to give it the cccos tools"
				return nil
			}
			m.status = a.Label() + " adopted on " + a.Task + " · enter opens it as a worker"
			return nil
		})
}

// ---------- restart recovery ----------

// SetResume marks which agents were running when cccos quit.
func (s *Store) SetResume(running map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Agents {
		a.Resume = running[a.ID] && a.Role != "chief"
	}
	_ = s.saveLocked()
}

// resumeAgents restarts workers that were running when cccos last quit.
func (m *model) resumeAgents() {
	var names []string
	for _, a := range m.store.Agents {
		if !a.Resume || a.Role == "chief" {
			continue
		}
		if t := m.store.Task(a.Task); t != nil && (t.Status == "done" || t.Status == "dropped") {
			continue // finished: nothing to resume it for
		}
		if _, err := os.Stat(a.Dir); err != nil {
			continue
		}
		if _, err := m.openAgent(a, false, false); err != nil {
			continue
		}
		m.store.Log("agent.resume", a.ID, "after cccos restart")
		m.queue[a.ID] = append(m.queue[a.ID], &message{From: "cccos", To: a.ID, When: time.Now(),
			Text: "cccos was restarted and this session was resumed. If your task is not finished, continue it; " +
				"if it is, make sure you reported it."})
		names = append(names, a.Label())
	}
	m.store.SetResume(nil)
	if len(names) > 0 {
		m.status = "resumed " + strings.Join(names, ", ")
		if c := m.chiefID(); c != "" {
			_, _ = m.send("cccos", c, "", "cccos was restarted. Resumed workers: "+strings.Join(names, ", ")+".")
		}
	}
}

// ---------- export ----------

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	out := fs.String("o", "", "write to this file instead of stdout")
	days := fs.Int("days", 0, "only journal events from the last N days (0 = all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := OpenStore()
	if err != nil {
		return err
	}
	md := exportMarkdown(st, readEvents(0), *days)
	if *out == "" {
		fmt.Print(md)
		return nil
	}
	if err := os.WriteFile(*out, []byte(md), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", *out)
	return nil
}

func exportMarkdown(st *Store, evs []Event, days int) string {
	var b strings.Builder
	name := func(id string) string {
		if a := st.Agent(id); a != nil {
			return a.Label()
		}
		return id
	}
	fmt.Fprintf(&b, "# cccos board — %s\n\n", time.Now().Format("Mon 2 Jan 2006 15:04"))
	streams := append([]*Stream(nil), st.Streams...)
	sort.SliceStable(streams, func(i, j int) bool { return streams[i].Priority < streams[j].Priority })
	if len(streams) == 0 {
		b.WriteString("_empty board_\n\n")
	}
	for _, s := range streams {
		fmt.Fprintf(&b, "## %s (P%d)\n\n", s.Name, s.Priority)
		if s.Goal != "" {
			fmt.Fprintf(&b, "Goal: %s  \n", s.Goal)
		}
		var rn []string
		for _, id := range s.Repos {
			if r := st.Repo(id); r != nil {
				rn = append(rn, "`"+r.Path+"`")
			}
		}
		if len(rn) == 0 {
			rn = []string{"none"}
		}
		fmt.Fprintf(&b, "Repos: %s  \n", strings.Join(rn, ", "))
		if len(s.Links) > 0 {
			fmt.Fprintf(&b, "Links: %s  \n", mdCell(linksText(s.Links)))
		}
		b.WriteString("\n")
		ts := st.TasksOf(s.ID)
		if len(ts) == 0 {
			b.WriteString("_no tasks_\n\n")
			continue
		}
		b.WriteString("| task | status | title | repos | links | note | workers |\n|---|---|---|---|---|---|---|\n")
		for _, t := range ts {
			var ws []string
			for _, id := range t.Agents {
				ws = append(ws, name(id))
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n", t.ID, t.Status, mdCell(t.Title),
				mdCell(repoNames(st.TaskRepos(t))), mdCell(linksText(t.Links)), mdCell(t.Note), strings.Join(ws, " "))
		}
		b.WriteString("\n")
	}

	if len(st.Requests) > 0 {
		b.WriteString("## Requests\n\n| request | title | source | links | tasks |\n|---|---|---|---|---|\n")
		for _, r := range st.Requests {
			var ts []string
			for _, t := range st.Tasks {
				if t.Request == r.ID {
					ts = append(ts, t.ID+" "+t.Status)
				}
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", r.ID, mdCell(r.Title), r.Source, mdCell(linksText(r.Links)), strings.Join(ts, ", "))
		}
		b.WriteString("\n")
	}
	b.WriteString("# Journal\n")
	cut := time.Time{}
	if days > 0 {
		cut = time.Now().AddDate(0, 0, -days)
	}
	day := ""
	for _, e := range evs {
		if noisy(e.Kind) || e.TS.Before(cut) {
			continue
		}
		if d := e.TS.Local().Format("Mon 2 Jan 2006"); d != day {
			day = d
			fmt.Fprintf(&b, "\n## %s\n\n", d)
		}
		ref := e.Ref
		for _, part := range strings.Split(ref, "→") {
			ref = strings.Replace(ref, part, name(part), 1)
		}
		fmt.Fprintf(&b, "- %s `%s` %s %s\n", e.TS.Local().Format("15:04"), e.Kind, ref, strings.ReplaceAll(e.Text, "\n", " "))
	}
	return b.String()
}

func mdCell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "|", "\\|"), "\n", " ")
}

func init() {
	handlers["agent.adopt"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Session, Task string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		files, _ := filepath.Glob(filepath.Join(claudeDir(), "projects", "*", a.Session+".jsonl"))
		if len(files) == 0 {
			return nil, fmt.Errorf("no claude session %q", a.Session)
		}
		s := parseSession(files[0])
		return adoptSession(c.store, &s, a.Task)
	}
}

// adoptSession makes a past session a worker. With no task id it creates
// one from the session: in the stream for the session's dir (made if
// missing), titled after the session, briefed with its prompts.
func adoptSession(st *Store, s *Session, task string) (*Agent, error) {
	if s.Cwd == "" {
		return nil, fmt.Errorf("no dir recorded for session %s", s.ID)
	}
	if st.Agent(s.ID) != nil {
		return nil, fmt.Errorf("session is already an agent")
	}
	if task = strings.TrimSpace(task); task == "" {
		var stream *Stream
		for _, x := range st.Streams {
			if x.Dir == s.Cwd {
				stream = x
				break
			}
		}
		if stream == nil {
			name := filepath.Base(s.Cwd)
			if s.Cwd == home() {
				name = "home"
			}
			if st.Stream(slug(name)) != nil {
				name += " " + s.ID[:4]
			}
			var err error
			if stream, err = st.AddStream(name, s.Cwd, "", 2); err != nil {
				return nil, err
			}
		}
		title := s.DisplayTitle()
		if r := []rune(title); len(r) > 80 {
			title = string(r[:79]) + "…"
		}
		brief := "Imported from an existing Claude session (" + s.ID + "). Continue the work already in this conversation."
		if s.FirstPrompt != "" {
			brief += "\nFirst prompt: " + s.FirstPrompt
		}
		if s.LastPrompt != "" && s.LastPrompt != s.FirstPrompt {
			brief += "\nLast prompt: " + s.LastPrompt
		}
		t, err := st.AddTask(stream.ID, title, brief)
		if err != nil {
			return nil, err
		}
		task = t.ID
	}
	return st.Adopt(s.ID, task, s.Cwd)
}
