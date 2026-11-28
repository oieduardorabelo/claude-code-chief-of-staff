package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Task statuses, in the order space cycles through them.
var taskStatuses = []string{"todo", "doing", "review", "blocked", "done", "dropped"}

// openStatus reports whether a task still needs work or review.
func openStatus(s string) bool { return s != "done" && s != "dropped" }

type Stream struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Goal      string    `json:"goal,omitempty"`
	Dir       string    `json:"dir"`             // main repo path (kept for display and old boards)
	Repos     []string  `json:"repos,omitempty"` // repo ids the stream works in
	Links     []Link    `json:"links,omitempty"`
	PM        string    `json:"pm,omitempty"` // agent id of the PM that owns it, if any
	Archived  bool      `json:"archived,omitempty"`
	Priority  int       `json:"priority"` // 1 high .. 3 low
	Collapsed bool      `json:"collapsed,omitempty"`
	Created   time.Time `json:"created"`
}

type Task struct {
	ID       string    `json:"id"`
	Stream   string    `json:"stream"`
	Title    string    `json:"title"`
	Brief    string    `json:"brief,omitempty"`
	Status   string    `json:"status"`
	Note     string    `json:"note,omitempty"`
	Agents   []string  `json:"agents,omitempty"`
	Repos    []string  `json:"repos,omitempty"`   // repo ids; empty = the stream's
	Request  string    `json:"request,omitempty"` // the request it came from
	Archived bool      `json:"archived,omitempty"`
	Links    []Link    `json:"links,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
}

type Agent struct {
	ID      string    `json:"id"` // claude session id
	Role    string    `json:"role"`
	Task    string    `json:"task,omitempty"`
	Dir     string    `json:"dir"`
	Created time.Time `json:"created"`
	Resume  bool      `json:"resume,omitempty"` // was running when cccos quit
	Name    string    `json:"name,omitempty"`   // your name for it; also its Claude session name
	// LastTitle is the Claude session name cccos last applied, to tell a
	// rename done inside Claude (/rename) from our own.
	LastTitle string `json:"lastTitle,omitempty"`

	Repo     string   `json:"repo,omitempty"`     // main repo id
	Worktree string   `json:"worktree,omitempty"` // claude --worktree name, if isolated
	Branch   string   `json:"branch,omitempty"`   // worktree branch, if isolated
	Extra    []string `json:"extra,omitempty"`    // more folders (--add-dir)
	Locks    []string `json:"locks,omitempty"`    // repo ids it uses in place
	Streams  []string `json:"streams,omitempty"`  // for a PM: the streams it owns
	Merged   bool     `json:"merged,omitempty"`   // its worktree branch was merged
}

// Label is how people and agents refer to an agent: its name, else w-xxxx.
func (a *Agent) Label() string {
	if a.Name != "" {
		return a.Name
	}
	return a.Short()
}

func (a *Agent) Short() string {
	switch a.Role {
	case "chief":
		return "chief"
	case "pm":
		return "pm-" + a.ID[:4]
	}
	return "w-" + a.ID[:4]
}

type Event struct {
	TS   time.Time `json:"ts"`
	Kind string    `json:"kind"`
	Ref  string    `json:"ref,omitempty"`
	Text string    `json:"text"`
}

type Store struct {
	mu       sync.Mutex
	Version  int        `json:"version"`
	Seq      int        `json:"seq"`
	ReqSeq   int        `json:"reqSeq,omitempty"`
	Repos    []*Repo    `json:"repos"`
	Requests []*Request `json:"requests,omitempty"`
	Streams  []*Stream  `json:"streams"`
	Tasks    []*Task    `json:"tasks"`
	Agents   []*Agent   `json:"agents"`

	LessonsSeen time.Time       `json:"lessonsSeen,omitempty"` // last visit to the lessons view
	Hidden      map[string]bool `json:"hidden,omitempty"`      // Claude sessions hidden from the sessions view
	dir         string
}

func cosHome() string {
	for _, env := range []string{"CCCOS_HOME", "COS_HOME"} {
		if d := os.Getenv(env); d != "" {
			return d
		}
	}
	d := filepath.Join(home(), ".cccos")
	if _, err := os.Stat(d); err != nil {
		// installs from before the rename keep their state where it is:
		// the chief's Claude session is tied to the ~/.cos/chief path
		if legacy := filepath.Join(home(), ".cos"); dirExists(legacy) {
			return legacy
		}
	}
	return d
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func OpenStore() (*Store, error) {
	s := &Store{dir: cosHome(), Version: storeVersion}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if err == nil {
		s.Version = 0 // whatever the file says
		if err := json.Unmarshal(b, s); err != nil {
			return nil, fmt.Errorf("bad state.json: %w", err)
		}
		s.mu.Lock()
		s.migrateLocked()
		s.mu.Unlock()
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(s.dir, "state.json")
	if err := os.WriteFile(p+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

// Log appends an event to the journal.
func (s *Store) Log(kind, ref, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logLocked(kind, ref, text)
}

func (s *Store) logLocked(kind, ref, text string) {
	f, err := os.OpenFile(filepath.Join(s.dir, "events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(Event{time.Now(), kind, ref, text})
	_, _ = f.Write(append(b, '\n'))
}

// ---------- lookups (callers hold no lock; UI runs on one goroutine) ----------

func (s *Store) Stream(id string) *Stream {
	for _, x := range s.Streams {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (s *Store) Task(id string) *Task {
	for _, x := range s.Tasks {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (s *Store) Agent(id string) *Agent {
	for _, x := range s.Agents {
		if x.ID == id || x.Short() == id || (x.Name != "" && strings.EqualFold(x.Name, id)) {
			return x
		}
	}
	return nil
}

func (s *Store) TasksOf(stream string) []*Task {
	var out []*Task
	for _, t := range s.Tasks {
		if t.Stream == stream {
			out = append(out, t)
		}
	}
	return out
}

// ---------- mutations ----------

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	return strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// AddStream creates a stream working in one folder (or none: "").
func (s *Store) AddStream(name, dir, goal string, prio int) (*Stream, error) {
	var repos []string
	if dir != "" {
		repos = []string{dir}
	}
	return s.AddStreamRepos(name, repos, goal, prio, nil)
}

// AddStreamRepos creates a stream. repos are paths, ids or names; new
// folders are registered as repos. A stream may have no repo (one-offs).
func (s *Store) AddStreamRepos(name string, repos []string, goal string, prio int, links []Link) (*Stream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := slug(name)
	if id == "" {
		return nil, fmt.Errorf("stream name is empty")
	}
	if s.Stream(id) != nil {
		return nil, fmt.Errorf("stream %q exists", id)
	}
	ids, err := s.resolveReposLocked(repos)
	if err != nil {
		return nil, err
	}
	if prio < 1 || prio > 3 {
		prio = 2
	}
	st := &Stream{ID: id, Name: name, Goal: goal, Repos: ids, Links: links, Priority: prio, Created: time.Now()}
	if len(ids) > 0 {
		st.Dir = s.Repo(ids[0]).Path
	}
	s.Streams = append(s.Streams, st)
	s.logLocked("stream.add", id, name)
	return st, s.saveLocked()
}

func (s *Store) AddTask(stream, title, brief string) (*Task, error) {
	return s.AddTaskFull(stream, title, brief, nil, "", nil)
}

// AddTaskFull adds a task. repos (paths, ids or names) default to the
// stream's; request links it to the request it came from.
func (s *Store) AddTaskFull(stream, title, brief string, repos []string, request string, links []Link) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Stream(stream) == nil {
		return nil, fmt.Errorf("no stream %q", stream)
	}
	if strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("task title is empty")
	}
	if request != "" && s.Request(request) == nil {
		return nil, fmt.Errorf("no request %q", request)
	}
	ids, err := s.resolveReposLocked(repos)
	if err != nil {
		return nil, err
	}
	s.Seq++
	now := time.Now()
	t := &Task{ID: fmt.Sprintf("t%d", s.Seq), Stream: stream, Title: title, Brief: brief,
		Status: "todo", Repos: ids, Request: request, Links: links, Created: now, Updated: now}
	s.Tasks = append(s.Tasks, t)
	s.logLocked("task.add", t.ID, title)
	return t, s.saveLocked()
}

func (s *Store) SetTask(id, status, note string) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.Task(id)
	if t == nil {
		return nil, fmt.Errorf("no task %q", id)
	}
	if status != "" {
		ok := false
		for _, st := range taskStatuses {
			ok = ok || st == status
		}
		if !ok {
			return nil, fmt.Errorf("status must be one of %s", strings.Join(taskStatuses, ", "))
		}
		t.Status = status
	}
	if note != "" {
		t.Note = note
	}
	t.Updated = time.Now()
	s.logLocked("task.set", id, strings.TrimSpace(status+" "+note))
	return t, s.saveLocked()
}

// AddAgentRec registers a prepared agent and links it to its task.
func (s *Store) AddAgentRec(a *Agent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a.Created = time.Now()
	s.Agents = append(s.Agents, a)
	if t := s.Task(a.Task); t != nil {
		t.Agents = append(t.Agents, a.ID)
		if t.Status == "todo" {
			t.Status = "doing"
		}
		t.Updated = time.Now()
	}
	s.logLocked("agent.add", a.ID, a.Role+" on "+a.Task)
	return s.saveLocked()
}

func (s *Store) AddAgent(role, task, dir string) (*Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := &Agent{ID: newUUID(), Role: role, Task: task, Dir: dir, Created: time.Now()}
	s.Agents = append(s.Agents, a)
	if t := s.Task(task); t != nil {
		t.Agents = append(t.Agents, a.ID)
		if t.Status == "todo" {
			t.Status = "doing"
		}
		t.Updated = time.Now()
	}
	s.logLocked("agent.add", a.ID, role+" on "+task)
	return a, s.saveLocked()
}

// Delete removes a stream (with its tasks) or a task. Agent records stay so
// their claude sessions can still be found.
func (s *Store) Delete(kind, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "stream":
		var st []*Stream
		for _, x := range s.Streams {
			if x.ID != id {
				st = append(st, x)
			}
		}
		s.Streams = st
		var ts []*Task
		for _, x := range s.Tasks {
			if x.Stream != id {
				ts = append(ts, x)
			}
		}
		s.Tasks = ts
	case "task":
		var ts []*Task
		for _, x := range s.Tasks {
			if x.ID != id {
				ts = append(ts, x)
			}
		}
		s.Tasks = ts
	}
	s.logLocked(kind+".delete", id, "")
	return s.saveLocked()
}

func (s *Store) SetCollapsed(id string, c bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.Stream(id); st != nil {
		st.Collapsed = c
		_ = s.saveLocked()
	}
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
