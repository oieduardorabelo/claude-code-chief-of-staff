package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The work model: requests come in (a ticket, an ask, a message), streams
// are goals, tasks are units of work, repos are folders. All many-to-many:
// a stream can touch many repos, a repo can host many streams, a task can
// touch several repos, and a request can turn into tasks in several streams.

const storeVersion = 2

// Repo is a known folder that work happens in.
type Repo struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Root    string    `json:"root,omitempty"` // git top level, if in a git repo
	Remote  string    `json:"remote,omitempty"`
	Created time.Time `json:"created"`
}

func (r *Repo) Git() bool { return r.Root != "" }

// Link points at anything outside cccos: a ticket key, an issue or PR URL,
// a chat thread. cccos only stores links; agents keep the linked things
// updated with whatever tools their environment has.
type Link struct {
	Ref   string `json:"ref"`
	Label string `json:"label,omitempty"`
}

// Request is a piece of incoming work, kept so you can trace what it
// turned into.
type Request struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Text    string    `json:"text,omitempty"`
	Source  string    `json:"source,omitempty"` // "user", "jira", "slack", ...
	Links   []Link    `json:"links,omitempty"`
	Created time.Time `json:"created"`
}

// ---------- repos ----------

func gitOut(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Repo looks a repo up by id, name or path.
func (s *Store) Repo(ref string) *Repo {
	for _, r := range s.Repos {
		if r.ID == ref || r.Path == ref || strings.EqualFold(r.Name, ref) {
			return r
		}
	}
	return nil
}

// ensureRepoLocked registers a folder (if new) and returns its repo.
func (s *Store) ensureRepoLocked(ref string) (*Repo, error) {
	if r := s.Repo(ref); r != nil {
		return r, nil
	}
	path, err := absDir(ref)
	if err != nil {
		return nil, err
	}
	if r := s.Repo(path); r != nil {
		return r, nil
	}
	name := filepath.Base(path)
	if path == home() {
		name = "home"
	}
	id := slug(name)
	for i := 2; s.Repo(id) != nil; i++ {
		id = fmt.Sprintf("%s-%d", slug(name), i)
	}
	r := &Repo{ID: id, Name: name, Path: path, Created: time.Now()}
	if root := gitOut(path, "rev-parse", "--show-toplevel"); root != "" {
		r.Root, _ = filepath.EvalSymlinks(root)
		if r.Root == "" {
			r.Root = root
		}
		r.Remote = gitOut(path, "remote", "get-url", "origin")
	}
	s.Repos = append(s.Repos, r)
	s.logLocked("repo.add", r.ID, r.Path)
	return r, nil
}

// resolveReposLocked turns paths, ids or names into repo ids.
func (s *Store) resolveReposLocked(refs []string) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	for _, ref := range refs {
		if ref = strings.TrimSpace(ref); ref == "" {
			continue
		}
		r, err := s.ensureRepoLocked(ref)
		if err != nil {
			return nil, err
		}
		if !seen[r.ID] {
			seen[r.ID] = true
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}

// TaskRepos are the repos a task touches: its own, else its stream's.
func (s *Store) TaskRepos(t *Task) []*Repo {
	ids := t.Repos
	if len(ids) == 0 {
		if st := s.Stream(t.Stream); st != nil {
			ids = st.Repos
		}
	}
	var out []*Repo
	for _, id := range ids {
		if r := s.Repo(id); r != nil {
			out = append(out, r)
		}
	}
	return out
}

func repoNames(rs []*Repo) string {
	var n []string
	for _, r := range rs {
		n = append(n, r.Name)
	}
	return strings.Join(n, ", ")
}

// ---------- requests and links ----------

func (s *Store) AddRequest(title, text, source string, links []Link) (*Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("request title is empty")
	}
	s.ReqSeq++
	r := &Request{ID: fmt.Sprintf("r%d", s.ReqSeq), Title: title, Text: text, Source: source, Links: links, Created: time.Now()}
	s.Requests = append(s.Requests, r)
	s.logLocked("request.add", r.ID, title)
	return r, s.saveLocked()
}

func (s *Store) Request(id string) *Request {
	for _, r := range s.Requests {
		if r.ID == id {
			return r
		}
	}
	return nil
}

var ticketRe = regexp.MustCompile(`^[A-Z][A-Z0-9]+-\d+$`)

// LinkTo adds a link to a task, stream or request.
func (s *Store) LinkTo(target, ref, label string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("link is empty")
	}
	add := func(ls *[]Link) {
		for _, l := range *ls {
			if l.Ref == ref {
				return
			}
		}
		*ls = append(*ls, Link{Ref: ref, Label: label})
	}
	switch {
	case s.Task(target) != nil:
		add(&s.Task(target).Links)
	case s.Stream(target) != nil:
		add(&s.Stream(target).Links)
	case s.Request(target) != nil:
		add(&s.Request(target).Links)
	default:
		return "", fmt.Errorf("no task, stream or request %q", target)
	}
	s.logLocked("link", target, ref)
	return target, s.saveLocked()
}

func linksText(ls []Link) string {
	var p []string
	for _, l := range ls {
		if l.Label != "" {
			p = append(p, l.Label+" "+l.Ref)
		} else {
			p = append(p, l.Ref)
		}
	}
	return strings.Join(p, " · ")
}

// ---------- migration ----------

// migrateLocked upgrades a board from before repos existed: each stream's
// dir becomes a registered repo.
func (s *Store) migrateLocked() {
	if s.Version >= storeVersion {
		return
	}
	for _, st := range s.Streams {
		if len(st.Repos) == 0 && st.Dir != "" {
			if r, err := s.ensureRepoLocked(st.Dir); err == nil {
				st.Repos = []string{r.ID}
			}
		}
	}
	for _, a := range s.Agents {
		if a.Repo == "" && a.Role == "worker" {
			if r := s.Repo(a.Dir); r != nil {
				a.Repo = r.ID
			}
		}
	}
	s.Version = storeVersion
	_ = s.saveLocked()
}

// ---------- Claude trust (read only) ----------

// explicitlyTrusted reports whether Claude has an explicit trust entry for
// dir. Claude's --worktree requires it; trust inherited from a parent
// folder is not enough.
func explicitlyTrusted(dir string) bool {
	p := filepath.Join(home(), ".claude.json")
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		p = filepath.Join(d, ".claude.json")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	var cfg struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return false
	}
	return cfg.Projects[dir].HasTrustDialogAccepted
}

// ---------- placing workers: worktree, lock or wait ----------

// placement is where a worker runs.
type placement struct {
	cwd      string   // where claude starts
	worktree string   // claude --worktree name for the main repo, if any
	dir      string   // the agent's working folder (for resume)
	branch   string   // branch of the main worktree
	extra    []string // more folders, given with --add-dir
	locks    []string // repo ids used in place (exclusive)
	waitFor  string   // repo name to wait for, if busy
}

// repoBusy reports whether a running agent uses the repo in place.
func (m *model) repoBusy(repoID, except string) bool {
	for _, a := range m.store.Agents {
		if a.ID == except {
			continue
		}
		if _, running := m.panes[a.ID]; !running {
			continue
		}
		if t := m.store.Task(a.Task); t != nil && (t.Status == "done" || t.Status == "dropped") {
			continue // finished: the folder is free even if the session is still open
		}
		for _, l := range a.Locks {
			if l == repoID {
				return true
			}
		}
	}
	return false
}

// excludeLocal hides a path from git status in this clone only.
func excludeLocal(root, pattern string) {
	p := filepath.Join(gitOut(root, "rev-parse", "--absolute-git-dir"), "info", "exclude")
	if filepath.IsAbs(p) {
		b, _ := os.ReadFile(p)
		if !strings.Contains(string(b), pattern) {
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err == nil {
				fmt.Fprintf(f, "\n%s\n", pattern)
				f.Close()
			}
		}
	}
}

// place decides where a new worker for a task runs. Git repos that Claude
// trusts get an isolated worktree, so parallel workers never collide.
// Other folders are used in place with an exclusive lock.
func (m *model) place(a *Agent, repos []*Repo) (placement, error) {
	var pl placement
	name := "cccos-" + a.Short()
	for i, r := range repos {
		isolated := false
		dir := r.Path
		if r.Git() && explicitlyTrusted(r.Root) {
			isolated = true
			wt := filepath.Join(r.Root, ".claude", "worktrees", name)
			excludeLocal(r.Root, "/.claude/worktrees/")
			if i == 0 {
				pl.cwd, pl.worktree = r.Root, name
				pl.branch = "worktree-" + name
			} else {
				if out, err := exec.Command("git", "-C", r.Root, "worktree", "add", "-b", "worktree-"+name, wt, "HEAD").CombinedOutput(); err != nil {
					return pl, fmt.Errorf("worktree in %s: %s", r.Name, strings.TrimSpace(string(out)))
				}
			}
			dir = wt
			if i > 0 {
				// extra repos keep the subfolder the repo points at
				dir = filepath.Join(wt, subdir(r))
			}
		}
		if !isolated {
			if m.repoBusy(r.ID, a.ID) {
				return placement{waitFor: r.Name}, nil
			}
			pl.locks = append(pl.locks, r.ID)
		}
		if i == 0 {
			pl.dir = dir
			if pl.cwd == "" {
				pl.cwd = dir
			}
		} else {
			pl.extra = append(pl.extra, dir)
		}
	}
	return pl, nil
}

// newWorktree reports whether this launch must ask Claude to create the
// agent's worktree: a fresh start whose worktree doesn't exist yet.
func (m *model) newWorktree(a *Agent, fresh bool) bool {
	return fresh && a.Worktree != "" && !dirExists(a.Dir) && m.store.Repo(a.Repo) != nil
}

// toLinks turns refs into links; "ref label" pairs are not split.
func toLinks(refs []string) []Link {
	var out []Link
	for _, r := range refs {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, Link{Ref: r})
		}
	}
	return out
}

// splitList reads a list argument: one item per line, or comma separated.
func splitList(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == ',' }) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// workerContext tells a worker where it works and what its task is linked
// to. Appended to its role prompt.
func (m *model) workerContext(a *Agent, t *Task) string {
	var b strings.Builder
	b.WriteString("\n\nWorkspace:\n")
	repo := m.store.Repo(a.Repo)
	switch {
	case a.Branch != "" && repo != nil:
		fmt.Fprintf(&b, "- You work in an isolated git worktree of %s, on branch %s. Other workers may change the main checkout\n"+
			"  at the same time, so stay in your worktree. Leave your changes there (commit them on your branch if your brief\n"+
			"  allows git). Never push or merge; name your branch in your done report.\n", repo.Name, a.Branch)
	case repo != nil:
		fmt.Fprintf(&b, "- You work directly in %s (%s). cccos keeps other workers out of it while you run.\n", repo.Name, a.Dir)
	default:
		fmt.Fprintf(&b, "- No repo: you work in a scratch folder (%s).\n", a.Dir)
	}
	if len(a.Extra) > 0 {
		fmt.Fprintf(&b, "- This task also touches these folders, which you can use: %s\n", strings.Join(a.Extra, ", "))
	}
	if r := m.store.Request(t.Request); r != nil {
		fmt.Fprintf(&b, "- This task comes from request %s: %s\n", r.ID, r.Title)
	}
	var links []Link
	links = append(links, t.Links...)
	if st := m.store.Stream(t.Stream); st != nil {
		links = append(links, st.Links...)
	}
	if r := m.store.Request(t.Request); r != nil {
		links = append(links, r.Links...)
	}
	if len(links) > 0 {
		fmt.Fprintf(&b, "- Linked: %s. If you have a tool for one of these trackers (for example a Jira or GitHub MCP server),\n"+
			"  keep it updated: status when you start and finish, a comment with your result, and the PR link.\n", linksText(links))
	}
	b.WriteString("- If you open a PR or create a ticket for this task, attach it with link().")
	return b.String()
}

// spotTrustDialogs flags sessions stuck on Claude's "trust this folder"
// dialog: no hook runs until it's answered, so cccos looks at the screen.
func (m *model) spotTrustDialogs() {
	for id := range m.panes {
		st := m.stateOf(id)
		if st.State != stStarting && !(st.State == stNeeds && strings.HasPrefix(st.Msg, "trust")) {
			continue
		}
		screen := m.peek(id, 0)
		if strings.Contains(screen, "trust this folder") {
			if st.State != stNeeds {
				m.setLive(id, stNeeds, "trust this folder in Claude (one time; after that workers get worktrees)")
			}
		} else if st.State == stNeeds {
			m.setLive(id, stIdle, "")
		}
	}
}

// subdir is where a repo's folder sits inside its git root ("." for the
// root). Symlinks are resolved first: git reports real paths (on macOS
// /var is /private/var).
func subdir(r *Repo) string {
	p := r.Path
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	rel, err := filepath.Rel(r.Root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "."
	}
	return rel
}
