package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Lessons are short, sourced facts the team learned: your preferences,
// facts about a repo, context for a stream, advice for a role. They are
// plain markdown files you can read and edit anywhere:
//
//   user, stream and role lessons:  ~/.cccos/lessons/<scope>/<id>.md
//   repo lessons:                   Claude's project memory for the repo,
//                                   ~/.claude/projects/<repo>/memory/cccos-<id>.md
//
// Repo lessons live in Claude's own memory so plain `claude` in that repo
// benefits too, and nothing is written into the repo itself. cccos only
// ever touches its own cccos-* files and its own lines in MEMORY.md.

const lessonCap = 30 // per scope; the chief consolidates beyond that

type Lesson struct {
	ID      string
	Scope   string // "user", "repo:<id>", "stream:<id>", "role:<chief|pm|worker>"
	Text    string
	Why     string
	Source  string // task id, "user", "history", ...
	Created time.Time
	Path    string
}

func (l *Lesson) IsNew() bool { return time.Since(l.Created) < 7*24*time.Hour }

// ---------- where lessons live ----------

// claudeProjectDir is Claude's folder for a working directory: every
// character that isn't a letter or digit becomes "-".
func claudeProjectDir(path string) string {
	return filepath.Join(claudeDir(), "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(path, "-"))
}

func (m *model) scopeDir(scope string) (string, error) {
	kind, id, _ := strings.Cut(scope, ":")
	switch kind {
	case "user":
		return filepath.Join(cosHome(), "lessons", "user"), nil
	case "stream", "role":
		if id == "" {
			return "", fmt.Errorf("scope %q needs a name", scope)
		}
		return filepath.Join(cosHome(), "lessons", kind+"-"+slug(id)), nil
	case "repo":
		r := m.store.Repo(id)
		if r == nil {
			return "", fmt.Errorf("no repo %q", id)
		}
		return filepath.Join(claudeProjectDir(r.Path), "memory"), nil
	}
	return "", fmt.Errorf("scope must be user, repo:<id>, stream:<id> or role:<name>, not %q", scope)
}

// ---------- reading ----------

var fmLine = regexp.MustCompile(`^\s*([a-zA-Z]+):\s*(.*)$`)

func readLesson(path, scope string) (*Lesson, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	s := string(b)
	if !strings.HasPrefix(s, "---\n") {
		return nil, false
	}
	end := strings.Index(s[4:], "\n---")
	if end < 0 {
		return nil, false
	}
	l := &Lesson{Scope: scope, Path: path, ID: strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "cccos-"), ".md")}
	sc := bufio.NewScanner(strings.NewReader(s[4 : 4+end]))
	for sc.Scan() {
		if mm := fmLine.FindStringSubmatch(sc.Text()); mm != nil {
			switch mm[1] {
			case "source":
				l.Source = mm[2]
			case "created":
				if t, err := time.Parse(time.RFC3339, mm[2]); err == nil {
					l.Created = t
				} else {
					l.Created, _ = time.Parse("2006-01-02", mm[2])
				}
			}
		}
	}
	body := strings.TrimSpace(s[4+end+4:])
	text, why, _ := strings.Cut(body, "\n\n**Why:**")
	l.Text = strings.TrimSpace(text)
	l.Why = strings.TrimSpace(why)
	if fi, err := os.Stat(path); err == nil && l.Created.IsZero() {
		l.Created = fi.ModTime()
	}
	return l, l.Text != ""
}

// LessonsIn lists one scope, newest first.
func (m *model) LessonsIn(scope string) []*Lesson {
	dir, err := m.scopeDir(scope)
	if err != nil {
		return nil
	}
	pattern := "*.md"
	if strings.HasPrefix(scope, "repo:") {
		pattern = "cccos-*.md" // only ours; Claude's own memories stay untouched
	}
	files, _ := filepath.Glob(filepath.Join(dir, pattern))
	var out []*Lesson
	for _, f := range files {
		if l, ok := readLesson(f, scope); ok {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// allScopes is every scope that may hold lessons, in display order.
func (m *model) allScopes() []string {
	scopes := []string{"user", "role:chief", "role:pm", "role:worker"}
	for _, r := range m.store.Repos {
		scopes = append(scopes, "repo:"+r.ID)
	}
	for _, st := range m.store.Streams {
		scopes = append(scopes, "stream:"+st.ID)
	}
	return scopes
}

func (m *model) scopeLabel(scope string) string {
	kind, id, _ := strings.Cut(scope, ":")
	switch kind {
	case "repo":
		if r := m.store.Repo(id); r != nil {
			return "repo " + r.Name
		}
	case "stream":
		if st := m.store.Stream(id); st != nil {
			return "stream " + st.Name
		}
	case "role":
		return id + "s"
	case "user":
		return "you"
	}
	return scope
}

// ---------- writing (always from the cockpit: one writer) ----------

var normRe = regexp.MustCompile(`[^a-z0-9]+`)

func norm(s string) string {
	return strings.Trim(normRe.ReplaceAllString(strings.ToLower(s), " "), " ")
}

// lastChange lets you undo the most recent edit or delete.
type lessonChange struct {
	path string
	old  []byte // nil: the file didn't exist
}

func (m *model) remember(path string) {
	old, err := os.ReadFile(path)
	if err != nil {
		old = nil
	}
	m.lessonUndo = append(m.lessonUndo, lessonChange{path, old})
	if len(m.lessonUndo) > 20 {
		m.lessonUndo = m.lessonUndo[1:]
	}
}

// Learn stores a lesson. Duplicates are skipped; a full scope asks for
// consolidation instead of growing forever.
func (m *model) Learn(scope, text, why, source string) (*Lesson, string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, "", fmt.Errorf("lesson is empty")
	}
	dir, err := m.scopeDir(scope)
	if err != nil {
		return nil, "", err
	}
	existing := m.LessonsIn(scope)
	n := norm(text)
	for _, l := range existing {
		if e := norm(l.Text); e == n || strings.Contains(e, n) || strings.Contains(n, e) {
			return l, "already known as " + l.ID, nil
		}
	}
	if len(existing) >= lessonCap {
		return nil, "", fmt.Errorf("%s already has %d lessons: merge or delete some first (lessons_list, lesson_update, lesson_delete)", m.scopeLabel(scope), lessonCap)
	}
	sum := sha1.Sum([]byte(scope + text))
	l := &Lesson{ID: hex.EncodeToString(sum[:])[:6], Scope: scope, Text: text, Why: strings.TrimSpace(why), Source: source, Created: time.Now()}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	name := l.ID + ".md"
	if strings.HasPrefix(scope, "repo:") {
		name = "cccos-" + name
	}
	l.Path = filepath.Join(dir, name)
	m.remember(l.Path)
	if err := writeAtomic(l.Path, lessonFile(l)); err != nil {
		return nil, "", err
	}
	if strings.HasPrefix(scope, "repo:") {
		if err := indexMemory(dir, l, false); err != nil {
			return l, "", err
		}
	}
	m.store.Log("lesson.add", l.ID, m.scopeLabel(scope)+": "+text)
	return l, "learned " + l.ID + " for " + m.scopeLabel(scope), nil
}

func lessonType(scope string) string {
	switch {
	case scope == "user":
		return "user"
	case strings.HasPrefix(scope, "role:"):
		return "feedback"
	}
	return "project"
}

func lessonFile(l *Lesson) []byte {
	desc := l.Text
	if r := []rune(desc); len(r) > 100 {
		desc = string(r[:99]) + "…"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: cccos-%s\ndescription: %s\nmetadata:\n  type: %s\n  source: %s\n  created: %s\n  by: cccos\n---\n\n%s\n",
		l.ID, strings.ReplaceAll(desc, "\n", " "), lessonType(l.Scope), l.Source, l.Created.UTC().Format(time.RFC3339), l.Text)
	if l.Why != "" {
		fmt.Fprintf(&b, "\n**Why:** %s\n", l.Why)
	}
	return []byte(b.String())
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// indexMemory adds or removes our line in Claude's MEMORY.md. Claude may
// write the same file, so it re-reads right before writing, changes only
// cccos lines, and retries if the file changed underneath.
func indexMemory(dir string, l *Lesson, remove bool) error {
	p := filepath.Join(dir, "MEMORY.md")
	file := "cccos-" + l.ID + ".md"
	hook := l.Text
	if r := []rune(hook); len(r) > 90 {
		hook = string(r[:89]) + "…"
	}
	line := fmt.Sprintf("- [cccos: %s](%s) — %s", l.ID, file, strings.ReplaceAll(hook, "\n", " "))
	for try := 0; try < 5; try++ {
		before, _ := os.ReadFile(p)
		var lines []string
		for _, ln := range strings.Split(strings.TrimRight(string(before), "\n"), "\n") {
			if strings.Contains(ln, "("+file+")") || (ln == "" && len(before) == 0) {
				continue
			}
			lines = append(lines, ln)
		}
		if !remove {
			lines = append(lines, line)
		}
		out := strings.TrimLeft(strings.Join(lines, "\n"), "\n") + "\n"
		now, _ := os.ReadFile(p)
		if string(now) != string(before) {
			time.Sleep(50 * time.Millisecond)
			continue // someone else wrote it: start over
		}
		return writeAtomic(p, []byte(out))
	}
	return fmt.Errorf("MEMORY.md keeps changing, try again")
}

func (m *model) findLesson(id string) *Lesson {
	for _, sc := range m.allScopes() {
		for _, l := range m.LessonsIn(sc) {
			if l.ID == id {
				return l
			}
		}
	}
	return nil
}

func (m *model) UpdateLesson(id, text string) error {
	l := m.findLesson(id)
	if l == nil {
		return fmt.Errorf("no lesson %s", id)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("lesson is empty")
	}
	m.remember(l.Path)
	l.Text = strings.TrimSpace(text)
	if err := writeAtomic(l.Path, lessonFile(l)); err != nil {
		return err
	}
	if strings.HasPrefix(l.Scope, "repo:") {
		_ = indexMemory(filepath.Dir(l.Path), l, false)
	}
	m.store.Log("lesson.edit", l.ID, l.Text)
	return nil
}

func (m *model) DeleteLesson(id string) error {
	l := m.findLesson(id)
	if l == nil {
		return fmt.Errorf("no lesson %s", id)
	}
	m.remember(l.Path)
	if err := os.Remove(l.Path); err != nil {
		return err
	}
	if strings.HasPrefix(l.Scope, "repo:") {
		_ = indexMemory(filepath.Dir(l.Path), l, true)
	}
	m.store.Log("lesson.delete", l.ID, l.Text)
	return nil
}

// UndoLesson restores the file the last change touched.
func (m *model) UndoLesson() (string, error) {
	if len(m.lessonUndo) == 0 {
		return "", fmt.Errorf("nothing to undo")
	}
	c := m.lessonUndo[len(m.lessonUndo)-1]
	m.lessonUndo = m.lessonUndo[:len(m.lessonUndo)-1]
	repoMem := strings.HasPrefix(filepath.Base(c.path), "cccos-")
	if c.old == nil {
		if l, ok := readLesson(c.path, ""); ok && repoMem {
			_ = indexMemory(filepath.Dir(c.path), l, true)
		}
		return "removed " + filepath.Base(c.path), os.Remove(c.path)
	}
	if err := writeAtomic(c.path, c.old); err != nil {
		return "", err
	}
	if l, ok := readLesson(c.path, ""); ok && repoMem {
		_ = indexMemory(filepath.Dir(c.path), l, false)
	}
	return "restored " + filepath.Base(c.path), nil
}

// PromoteLesson copies a repo lesson into the repo's CLAUDE.md, for facts
// the whole team should share. Always your action, never automatic.
func (m *model) PromoteLesson(id string) (string, error) {
	l := m.findLesson(id)
	if l == nil {
		return "", fmt.Errorf("no lesson %s", id)
	}
	_, rid, _ := strings.Cut(l.Scope, ":")
	r := m.store.Repo(rid)
	if !strings.HasPrefix(l.Scope, "repo:") || r == nil {
		return "", fmt.Errorf("only repo lessons can go into a repo's CLAUDE.md")
	}
	p := filepath.Join(r.Path, "CLAUDE.md")
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), l.Text) {
		return "already in " + p, nil
	}
	s := strings.TrimRight(string(b), "\n")
	if !strings.Contains(s, "## Notes") {
		if s != "" {
			s += "\n\n"
		}
		s += "## Notes"
	}
	s += "\n\n- " + strings.ReplaceAll(l.Text, "\n", " ") + "\n"
	m.remember(p)
	if err := writeAtomic(p, []byte(s)); err != nil {
		return "", err
	}
	m.store.Log("lesson.promote", l.ID, p)
	return "added to " + m.tildify(p), nil
}

// ---------- giving agents their lessons ----------

// lessonsFor are the lessons an agent starts with: yours, its role's, and
// for workers their task's repos and stream.
func (m *model) lessonsFor(a *Agent) string {
	scopes := []string{"user", "role:" + a.Role}
	if t := m.store.Task(a.Task); t != nil {
		for _, r := range m.store.TaskRepos(t) {
			scopes = append(scopes, "repo:"+r.ID)
		}
		scopes = append(scopes, "stream:"+t.Stream)
	}
	if a.Role == "pm" {
		seen := map[string]bool{}
		for _, st := range m.streamsOf(a) {
			for _, rid := range st.Repos {
				if !seen[rid] {
					seen[rid] = true
					scopes = append(scopes, "repo:"+rid)
				}
			}
			scopes = append(scopes, "stream:"+st.ID)
		}
	}
	var b strings.Builder
	for _, sc := range scopes {
		ls := m.LessonsIn(sc)
		if len(ls) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n", m.scopeLabel(sc))
		for _, l := range ls {
			fmt.Fprintf(&b, "- %s\n", strings.ReplaceAll(l.Text, "\n", " "))
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n\nLessons from earlier work (follow them unless the user says otherwise; if one is wrong or outdated, say so):" + b.String()
}

// resolveScope turns what an agent or you typed into a full scope. For a
// worker, "repo" means its task's repo and "stream" its task's stream.
func (m *model) resolveScope(agentID, scope, repo string) (string, error) {
	scope = strings.TrimSpace(scope)
	a := m.store.Agent(agentID)
	var t *Task
	if a != nil {
		t = m.store.Task(a.Task)
	}
	kind, id, _ := strings.Cut(scope, ":")
	switch {
	case scope == "" || (kind == "repo" && id == ""):
		if t == nil {
			return "", fmt.Errorf("say which repo: repo:<name>")
		}
		rs := m.store.TaskRepos(t)
		if len(rs) == 0 {
			return "", fmt.Errorf("your task has no repo; use scope stream or user")
		}
		if repo != "" {
			for _, r := range rs {
				if strings.EqualFold(r.Name, repo) || r.ID == repo {
					return "repo:" + r.ID, nil
				}
			}
			return "", fmt.Errorf("your task doesn't touch a repo named %q", repo)
		}
		return "repo:" + rs[0].ID, nil
	case kind == "stream" && id == "":
		if t == nil {
			return "", fmt.Errorf("say which stream: stream:<id>")
		}
		return "stream:" + t.Stream, nil
	case kind == "role" && id == "":
		if a == nil {
			return "", fmt.Errorf("say which role: role:worker, role:pm or role:chief")
		}
		return "role:" + a.Role, nil
	case kind == "repo":
		r := m.store.Repo(id)
		if r == nil {
			return "", fmt.Errorf("no repo %q", id)
		}
		return "repo:" + r.ID, nil
	case kind == "stream":
		if m.store.Stream(id) == nil {
			return "", fmt.Errorf("no stream %q", id)
		}
		return scope, nil
	case scope == "user", kind == "role":
		return scope, nil
	}
	return "", fmt.Errorf("unknown scope %q", scope)
}

func (m *model) listLessonsText(scope string) string {
	scopes := m.allScopes()
	if scope != "" {
		scopes = []string{scope}
	}
	var b strings.Builder
	for _, sc := range scopes {
		ls := m.LessonsIn(sc)
		if len(ls) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s (%s, %d):\n", m.scopeLabel(sc), sc, len(ls))
		for _, l := range ls {
			fmt.Fprintf(&b, "  %s  %s  [%s, %s]\n", l.ID, strings.ReplaceAll(l.Text, "\n", " "), l.Source, l.Created.Format("Jan 2"))
		}
	}
	if b.Len() == 0 {
		return "no lessons yet\n"
	}
	return b.String()
}

func init() {
	// lessons work with or without the cockpit: files are the store
	ctxModel := func(c *rpcCtx) *model {
		if c.m != nil {
			return c.m
		}
		return &model{store: c.store}
	}
	handlers["learn"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Agent, Scope, Repo, Text, Why string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		m := ctxModel(c)
		scope, err := m.resolveScope(a.Agent, a.Scope, a.Repo)
		if err != nil {
			return nil, err
		}
		source := "user"
		if ag := m.store.Agent(a.Agent); ag != nil {
			source = ag.Label()
			if ag.Task != "" {
				source = ag.Task + " " + ag.Label()
			}
		}
		_, msg, err := m.Learn(scope, a.Text, a.Why, source)
		return msg, err
	}
	handlers["lessons.list"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Scope string }
		_ = json.Unmarshal(p, &a)
		m := ctxModel(c)
		scope := ""
		if a.Scope != "" {
			var err error
			if scope, err = m.resolveScope("", a.Scope, ""); err != nil {
				return nil, err
			}
		}
		return m.listLessonsText(scope), nil
	}
	handlers["lesson.update"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ ID, Text string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		return "updated " + a.ID, ctxModel(c).UpdateLesson(a.ID, a.Text)
	}
	handlers["lesson.delete"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ ID string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		return "deleted " + a.ID, ctxModel(c).DeleteLesson(a.ID)
	}
}

func cmdLearn(args []string) error {
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	why := fs.String("why", "", "what taught it")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return fmt.Errorf("usage: cccos learn <user|repo:<name>|stream:<id>|role:<name>> <text> [-why W]")
	}
	var out string
	if err := call("learn", map[string]string{"scope": pos[0], "text": strings.Join(pos[1:], " "), "why": *why}, &out); err != nil {
		return err
	}
	fmt.Println(out)
	return nil
}

func cmdLessons(args []string) error {
	scope := ""
	if len(args) > 0 {
		scope = args[0]
	}
	var out string
	if err := call("lessons.list", map[string]string{"scope": scope}, &out); err != nil {
		return err
	}
	fmt.Print(out)
	return nil
}
