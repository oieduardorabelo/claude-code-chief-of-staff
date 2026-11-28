package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// tempHomes points cccos and claude at empty temp dirs.
func tempHomes(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CCCOS_HOME", home) // checked first: must be set, or a user's real home leaks in
	t.Setenv("COS_HOME", home)
	cd := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cd)
	return cd
}

func TestStoreFlow(t *testing.T) {
	tempHomes(t)
	st, err := OpenStore()
	if err != nil {
		t.Fatal(err)
	}
	s, err := st.AddStream("Web App", t.TempDir(), "ship v2", 1)
	if err != nil || s.ID != "web-app" {
		t.Fatalf("stream: %v %+v", err, s)
	}
	if _, err := st.AddStream("web app", "/tmp", "", 2); err == nil {
		t.Fatal("duplicate stream id accepted")
	}
	tk, _ := st.AddTask("web-app", "add auth", "JWT on /v2")
	if tk.ID != "t1" || tk.Status != "todo" {
		t.Fatalf("task: %+v", tk)
	}
	a, _ := st.AddAgent("worker", tk.ID, s.Dir)
	if st.Task("t1").Status != "doing" {
		t.Fatal("starting a worker should move the task to doing")
	}
	if st.Agent(a.Short()) != a {
		t.Fatal("lookup by short name failed")
	}
	if _, err := st.SetTask("t1", "nope", ""); err == nil {
		t.Fatal("bad status accepted")
	}
	// reload from disk
	st2, _ := OpenStore()
	if len(st2.Tasks) != 1 || len(st2.Agents) != 1 {
		t.Fatalf("not persisted: %+v", st2)
	}
}

func TestNamesAndRename(t *testing.T) {
	cd := tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	dir := t.TempDir()
	st.AddStream("web", dir, "", 2)
	tk, _ := st.AddTask("web", "fix login", "")
	a, _ := st.AddAgent("worker", tk.ID, dir)
	b, _ := st.AddAgent("worker", tk.ID, dir)

	if got := m.claudeName(a); got != "web · fix login" {
		t.Fatalf("default claude name: %q", got)
	}
	// a transcript for a, so the rename is written there
	pdir := filepath.Join(cd, "projects", "p")
	os.MkdirAll(pdir, 0o755)
	os.WriteFile(filepath.Join(pdir, a.ID+".jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600)

	if _, err := m.rename(a.ID, "theme fixer"); err != nil {
		t.Fatal(err)
	}
	if lastCustomTitle(a.ID) != "theme fixer" || st.Agent("Theme Fixer") != a {
		t.Fatal("rename not written to Claude or not addressable")
	}
	if _, err := m.rename(b.ID, "theme fixer"); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, err := m.rename(b.ID, "user"); err == nil {
		t.Fatal("reserved name accepted")
	}
	// a /rename done inside Claude is adopted
	appendTitle(a.ID, "renamed in claude")
	m.syncNameFromClaude(a)
	if a.Label() != "renamed in claude" {
		t.Fatalf("name from Claude not adopted: %q", a.Label())
	}
}

func TestAdoptCreatesTask(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	dir := t.TempDir()
	s := &Session{ID: "aaaaaaaa-0000-4000-8000-000000000001", Cwd: dir, Title: "Login bug", FirstPrompt: "fix login", LastPrompt: "add tests"}
	a, err := adoptSession(st, s, "")
	if err != nil {
		t.Fatal(err)
	}
	tk := st.Task(a.Task)
	if tk == nil || tk.Title != "Login bug" || !strings.Contains(tk.Brief, "add tests") {
		t.Fatalf("auto task: %+v", tk)
	}
	if st.Stream(tk.Stream).Dir != dir {
		t.Fatal("stream not made for the session dir")
	}
	if _, err := adoptSession(st, s, ""); err == nil {
		t.Fatal("adopting twice accepted")
	}
}

func TestCleanPrompt(t *testing.T) {
	cases := map[string]string{
		"  fix   the\nbug ": "fix the bug",
		"<command-name>/model</command-name><command-args>opus</command-args>": "/model opus",
		"<system-reminder>noise</system-reminder>":                             "",
		"[Request interrupted by user]":                                        "",
	}
	for in, want := range cases {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKeySeq(t *testing.T) {
	cases := []struct {
		k    tea.KeyType
		alt  bool
		want string
	}{
		{tea.KeyUp, false, "\x1b[A"},
		{tea.KeyCtrlLeft, false, "\x1b[1;5D"},
		{tea.KeyShiftDown, false, "\x1b[1;2B"},
		{tea.KeyUp, true, "\x1b[1;3A"},
		{tea.KeyPgUp, false, "\x1b[5~"},
		{tea.KeyShiftTab, false, "\x1b[Z"},
	}
	for _, c := range cases {
		if got, _ := keySeq(c.k, c.alt); got != c.want {
			t.Errorf("keySeq(%v, alt=%v) = %q, want %q", c.k, c.alt, got, c.want)
		}
	}
}

// The freeze bug: input must never block the UI, even when the child
// is not reading.
func TestInputQueueNeverBlocks(t *testing.T) {
	q := newInQueue()
	r, w, _ := os.Pipe()
	defer r.Close()
	go q.drain(w) // nobody reads r: the writer blocks once the pipe is full
	done := make(chan bool)
	go func() {
		for i := 0; i < 100; i++ {
			q.push(bytes.Repeat([]byte("x"), 64*1024))
		}
		done <- true
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("push blocked on a stuck writer")
	}
	q.close()
}

func TestScrollback(t *testing.T) {
	p, err := startPaneCmd(&Session{ID: "s"}, os.TempDir(), 40, 10, "sh", "-c", "for i in $(seq 1 50); do echo line $i; done; sleep 5")
	if err != nil {
		t.Skip("no sh:", err)
	}
	defer p.close()
	time.Sleep(500 * time.Millisecond)
	first := func() string { return strings.TrimSpace(stripANSI(p.render(false)[0])) }
	live := first()
	p.scrollBy(20)
	if first() == live || p.scroll != 20 {
		t.Fatalf("scrolling did not move the view: %q", first())
	}
	p.sendKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if p.scroll != 0 {
		t.Fatal("a key should jump back to live")
	}
}

func TestMCPHandshake(t *testing.T) {
	res, err := mcpHandle("abc", "chief", "initialize", json.RawMessage(`{"protocolVersion":"2025-06-18"}`))
	if err != nil || res.(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize: %v %v", res, err)
	}
	res, _ = mcpHandle("abc", "chief", "tools/list", nil)
	names := map[string]bool{}
	for _, tl := range res.(map[string]any)["tools"].([]mcpTool) {
		names[tl.Name] = true
	}
	for _, want := range []string{"worker_start", "worker_send", "worker_peek", "ask_user", "rename"} {
		if !names[want] {
			t.Errorf("chief tool %s missing", want)
		}
	}
	if _, err := mcpHandle("abc", "worker", "nope", nil); err == nil {
		t.Error("unknown method accepted")
	}
}

func TestHookSettingsJSON(t *testing.T) {
	var v struct {
		Hooks map[string][]struct {
			Hooks []struct{ Type, Command string }
		}
	}
	if err := json.Unmarshal([]byte(hookSettings("/opt/my cccos/cccos")), &v); err != nil {
		t.Fatal(err)
	}
	h := v.Hooks["Stop"][0].Hooks[0]
	if h.Type != "command" || h.Command != "'/opt/my cccos/cccos' hook" {
		t.Fatalf("bad hook: %+v", h)
	}
}

func TestExportEscapes(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	st.AddStream("web", t.TempDir(), "", 2)
	tk, _ := st.AddTask("web", "a | b", "")
	st.SetTask(tk.ID, "blocked", "needs x | y")
	md := exportMarkdown(st, readEvents(0), 0)
	if !strings.Contains(md, `a \| b`) || !strings.Contains(md, `needs x \| y`) {
		t.Fatalf("pipes not escaped:\n%s", md)
	}
}

func TestOSCTitleFilter(t *testing.T) {
	var f oscTitleFilter
	in := "a\x1b]0;\xe2\x9c\xb3 my session\x07b\x1b]8;;https://x\x07link\x1b]8;;\x07\x1b]2;t\x1b\\c\x1b[1mB"
	// split at every position: the result must not depend on read sizes
	for cut := 0; cut <= len(in); cut++ {
		f = oscTitleFilter{}
		got := string(f.feed([]byte(in[:cut]))) + string(f.feed([]byte(in[cut:])))
		want := "ab\x1b]8;;https://x\x07link\x1b]8;;\x07c\x1b[1mB"
		if got != want {
			t.Fatalf("cut %d: got %q want %q", cut, got, want)
		}
	}
}

func TestTabClick(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	m.width = 120
	for _, c := range []struct{ x, want int }{{0, -1}, {7, 0}, {13, 0}, {14, -1}, {17, 1}, {30, 2}, {40, 3}} {
		if got := m.tabAt(c.x); got != c.want {
			t.Errorf("tabAt(%d) = %d, want %d (header %q)", c.x, got, c.want, stripANSI(m.tabs()))
		}
	}
}

// Tests must never touch a real cccos home, even when CCCOS_HOME is set.
func TestHomeIsolated(t *testing.T) {
	real := os.Getenv("CCCOS_HOME")
	tempHomes(t)
	if cosHome() == real && real != "" {
		t.Fatal("tests would write into the real CCCOS_HOME")
	}
	if !strings.HasPrefix(cosHome(), os.TempDir()) && !strings.Contains(cosHome(), "Test") {
		t.Fatalf("test home is not a temp dir: %s", cosHome())
	}
}

// The chief must never do work in its own thread: no built-in tools, no
// MCP servers other than cccos.
func TestChiefHasOnlyCccosTools(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	a, _ := st.AddAgent("chief", "", t.TempDir())
	_, args := m.agentArgs(a, true)
	joined := strings.Join(args, "\x00")
	for _, want := range []string{"--tools\x00\x00", "--strict-mcp-config", "--allowedTools\x00mcp__cccos"} {
		if !strings.Contains(joined, want) {
			t.Errorf("chief args missing %q: %q", want, args)
		}
	}
	if strings.Contains(joined, "Bash(") {
		t.Error("chief must not be allowed to run commands")
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	// CI machines have no git identity; merges commit
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"} {
		t.Setenv(k, v)
	}
	d := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", d}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git: %v %s", err, out)
		}
	}
	return d
}

func trustInClaude(t *testing.T, claudeDir, dir string) {
	t.Helper()
	root := gitOut(dir, "rev-parse", "--show-toplevel")
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	b, _ := json.Marshal(map[string]any{"projects": map[string]any{root: map[string]any{"hasTrustDialogAccepted": true}}})
	os.WriteFile(filepath.Join(claudeDir, ".claude.json"), b, 0o600)
}

func TestMigrationFromV1(t *testing.T) {
	tempHomes(t)
	dir := t.TempDir()
	old := `{"seq":1,"streams":[{"id":"web","name":"web","dir":"` + dir + `","priority":2}],` +
		`"tasks":[{"id":"t1","stream":"web","title":"x","status":"todo"}],"agents":[{"id":"aaaa1111","role":"worker","task":"t1","dir":"` + dir + `"}]}`
	os.WriteFile(filepath.Join(cosHome(), "state.json"), []byte(old), 0o644)
	st, err := OpenStore()
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != storeVersion || len(st.Repos) != 1 || len(st.Stream("web").Repos) != 1 {
		t.Fatalf("not migrated: v%d repos=%d", st.Version, len(st.Repos))
	}
	if got := st.TaskRepos(st.Task("t1")); len(got) != 1 || got[0].Path == "" {
		t.Fatal("old task should use its stream's repo")
	}
	if st.Agents[0].Repo == "" {
		t.Fatal("old worker should point at its repo")
	}
}

func TestManyToMany(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	api, web := t.TempDir(), t.TempDir()
	a, _ := st.AddStreamRepos("auth v2", []string{api, web}, "", 1, toLinks([]string{"PROJ-1"}))
	b, _ := st.AddStreamRepos("billing", []string{api}, "", 2, nil)
	one, _ := st.AddStreamRepos("one-offs", nil, "", 3, nil)
	if len(st.Repos) != 2 || len(a.Repos) != 2 || b.Repos[0] != a.Repos[0] || len(one.Repos) != 0 {
		t.Fatalf("repos not shared: %d %v %v", len(st.Repos), a.Repos, b.Repos)
	}
	r, _ := st.AddRequest("login is slow", "users wait 5s", "user", nil)
	t1, _ := st.AddTaskFull("auth-v2", "cache tokens", "", nil, r.ID, nil)
	t2, _ := st.AddTaskFull("billing", "profile api", "", []string{web, api}, r.ID, nil)
	if len(st.TaskRepos(t1)) != 2 || repoNames(st.TaskRepos(t2)) == "" {
		t.Fatal("task repos")
	}
	if _, err := st.AddTaskFull("billing", "x", "", nil, "r99", nil); err == nil {
		t.Fatal("unknown request accepted")
	}
	if _, err := st.LinkTo(t2.ID, "https://github.com/o/r/pull/1", "PR"); err != nil {
		t.Fatal(err)
	}
	st.LinkTo(t2.ID, "https://github.com/o/r/pull/1", "PR") // no duplicate
	if len(st.Task(t2.ID).Links) != 1 {
		t.Fatal("duplicate link")
	}
}

func TestPlacement(t *testing.T) {
	cd := tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	plain := t.TempDir()
	trusted, untrusted := gitRepo(t), gitRepo(t)
	trustInClaude(t, cd, trusted)
	repo := func(p string) *Repo { st.mu.Lock(); defer st.mu.Unlock(); r, _ := st.ensureRepoLocked(p); return r }
	rp, rt, ru := repo(plain), repo(trusted), repo(untrusted)

	// trusted git repo: Claude makes a worktree
	a1 := &Agent{ID: newUUID(), Role: "worker"}
	pl, err := m.place(a1, []*Repo{rt})
	if err != nil || pl.worktree == "" || pl.cwd != rt.Root || !strings.Contains(pl.dir, ".claude/worktrees/cccos-"+a1.Short()) || len(pl.locks) != 0 {
		t.Fatalf("trusted git: %+v %v", pl, err)
	}
	if ex, _ := os.ReadFile(filepath.Join(rt.Root, ".git", "info", "exclude")); !strings.Contains(string(ex), "/.claude/worktrees/") {
		t.Fatal("worktrees not excluded from git status")
	}
	// untrusted git repo and plain folder: in place, locked
	for _, r := range []*Repo{ru, rp} {
		pl, _ := m.place(&Agent{ID: newUUID(), Role: "worker"}, []*Repo{r})
		if pl.worktree != "" || len(pl.locks) != 1 || pl.dir != r.Path {
			t.Fatalf("%s should be used in place with a lock: %+v", r.Name, pl)
		}
	}
	// a running worker holding the plain folder makes the next one wait
	holder := &Agent{ID: newUUID(), Role: "worker", Locks: []string{rp.ID}}
	st.AddAgentRec(holder)
	p, err := startPaneCmd(&Session{ID: holder.ID}, os.TempDir(), 20, 5, "sleep", "5")
	if err != nil {
		t.Skip(err)
	}
	defer p.close()
	m.panes[holder.ID] = p
	if pl, _ := m.place(&Agent{ID: newUUID(), Role: "worker"}, []*Repo{rp}); pl.waitFor != rp.Name {
		t.Fatalf("should wait for %s: %+v", rp.Name, pl)
	}
	// trusted git as an extra repo: cccos makes the worktree itself
	a2 := &Agent{ID: newUUID(), Role: "worker"}
	pl, err = m.place(a2, []*Repo{ru, rt})
	if err != nil || len(pl.extra) != 1 || !dirExists(pl.extra[0]) {
		t.Fatalf("extra worktree: %+v %v", pl, err)
	}
}

func TestBoardViewsShowModel(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	api, web := t.TempDir(), t.TempDir()
	st.AddStreamRepos("auth", []string{api, web}, "", 1, nil)
	st.AddStreamRepos("billing", []string{api}, "", 2, nil)
	r, _ := st.AddRequest("ask", "", "user", nil)
	t1, _ := st.AddTaskFull("auth", "a", "", nil, r.ID, toLinks([]string{"PROJ-7"}))
	st.AddTaskFull("billing", "b", "", nil, "", nil)
	m.enqueue(t1.ID, false, "api")
	txt := boardText((&rpcCtx{store: st, m: &m}).board())
	for _, want := range []string{"repos: " + filepath.Base(api) + ", " + filepath.Base(web), "waiting for api", "links: PROJ-7", "r1   ask  -> t1 todo"} {
		if !strings.Contains(txt, want) {
			t.Errorf("board text missing %q:\n%s", want, txt)
		}
	}
	m.byRepo = true
	n := 0
	for _, row := range m.rows() {
		if row.kind == "task" && row.t.ID == t1.ID {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("a task touching 2 repos should be listed under both, got %d", n)
	}
}

func TestLessons(t *testing.T) {
	cd := tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	repoDir := t.TempDir()
	st.AddStreamRepos("auth", []string{repoDir}, "", 1, nil)
	tk, _ := st.AddTask("auth", "x", "")
	w := &Agent{ID: newUUID(), Role: "worker", Task: tk.ID}
	st.AddAgentRec(w)
	r := st.Repos[0]

	// Claude's folder for the repo, with a memory of its own that must survive
	mem := filepath.Join(claudeProjectDir(r.Path), "memory")
	if !strings.HasPrefix(mem, filepath.Join(cd, "projects", "-")) || strings.ContainsAny(filepath.Base(filepath.Dir(mem)), "/._") {
		t.Fatalf("project dir encoding: %s", mem)
	}
	os.MkdirAll(mem, 0o755)
	os.WriteFile(filepath.Join(mem, "MEMORY.md"), []byte("- [Mine](mine.md) — my own note\n"), 0o644)

	scope, err := m.resolveScope(w.ID, "repo", "")
	if err != nil || scope != "repo:"+r.ID {
		t.Fatalf("worker repo scope: %q %v", scope, err)
	}
	if s, _ := m.resolveScope(w.ID, "stream", ""); s != "stream:auth" {
		t.Fatalf("worker stream scope: %q", s)
	}
	l, _, err := m.Learn(scope, "Run tests with make test, not npm test.", "npm test skips the e2e suite", "t1 w")
	if err != nil {
		t.Fatal(err)
	}
	idx, _ := os.ReadFile(filepath.Join(mem, "MEMORY.md"))
	if !strings.Contains(string(idx), "my own note") || !strings.Contains(string(idx), "(cccos-"+l.ID+".md)") {
		t.Fatalf("MEMORY.md must keep the user's line and add ours:\n%s", idx)
	}
	if _, msg, _ := m.Learn(scope, "run tests with make test, not npm test", "", "x"); !strings.HasPrefix(msg, "already known") {
		t.Fatalf("duplicate not caught: %q", msg)
	}
	m.Learn("user", "No git commands unless asked.", "", "user")
	m.Learn("role:chief", "Always ask before more than 3 workers.", "", "user")

	got := m.lessonsFor(w)
	if !strings.Contains(got, "make test") || !strings.Contains(got, "No git commands") || strings.Contains(got, "more than 3 workers") {
		t.Fatalf("worker lessons wrong:\n%s", got)
	}
	chief := &Agent{ID: newUUID(), Role: "chief"}
	if c := m.lessonsFor(chief); !strings.Contains(c, "more than 3 workers") || strings.Contains(c, "make test") {
		t.Fatalf("chief lessons wrong:\n%s", c)
	}

	if err := m.UpdateLesson(l.ID, "Run tests with make test."); err != nil || !strings.Contains(m.findLesson(l.ID).Text, "make test.") {
		t.Fatal("update failed")
	}
	m.DeleteLesson(l.ID)
	if idx, _ := os.ReadFile(filepath.Join(mem, "MEMORY.md")); strings.Contains(string(idx), "cccos-"+l.ID) || !strings.Contains(string(idx), "my own note") {
		t.Fatalf("delete should remove only our line:\n%s", idx)
	}
	if _, err := m.UndoLesson(); err != nil || m.findLesson(l.ID) == nil {
		t.Fatal("undo should bring the lesson back")
	}
	if _, err := m.PromoteLesson(l.ID); err != nil {
		t.Fatal(err)
	}
	if md, _ := os.ReadFile(filepath.Join(r.Path, "CLAUDE.md")); !strings.Contains(string(md), "make test") {
		t.Fatal("promote should write CLAUDE.md")
	}
	if !strings.Contains(m.listLessonsText(""), l.ID) {
		t.Fatal("list should show the lesson")
	}
}

func TestHistoryMining(t *testing.T) {
	cd := tempHomes(t)
	repo := t.TempDir()
	os.WriteFile(filepath.Join(repo, "Makefile"), []byte("test:\n"), 0o644) // a project folder, not a container
	tr := func(lines ...string) string { return strings.Join(lines, "\n") + "\n" }
	user := func(text string) string {
		b, _ := json.Marshal(map[string]any{"type": "user", "cwd": repo, "message": map[string]any{"role": "user", "content": text}})
		return string(b)
	}
	asst := func(id, cmd string) string {
		b, _ := json.Marshal(map[string]any{"type": "assistant", "cwd": repo, "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": cmd}}}}})
		return string(b)
	}
	result := func(id string, isErr bool) string {
		b, _ := json.Marshal(map[string]any{"type": "user", "cwd": repo, "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": isErr}}}})
		return string(b)
	}
	os.MkdirAll(filepath.Join(cd, "projects", "p"), 0o755)
	os.WriteFile(filepath.Join(cd, "projects", "p", "s1.jsonl"), []byte(tr(
		user("please never run git commands without asking"),
		asst("a", "make test"), result("a", false),
		asst("b", "npm test"), result("b", true),
		user("no, use make test instead of npm"),
	)), 0o600)

	sigs := map[string]*signals{}
	readSignals(filepath.Join(cd, "projects", "p", "s1.jsonl"), sigs)
	s := sigs[repo]
	if s == nil || len(s.rules) != 1 || len(s.fixes) != 1 || s.commands["make test"] != 1 || s.commands["npm test"] != 0 {
		t.Fatalf("signals: %+v", s)
	}

	var prompts []string
	var pmu sync.Mutex // mining runs batches in parallel
	askHaiku = func(p string) ([]candidate, error) {
		pmu.Lock()
		prompts = append(prompts, p)
		pmu.Unlock()
		if strings.Contains(p, "one repository") {
			return []candidate{{Text: "Run tests with make test.", Why: "npm test failed"}}, nil
		}
		return []candidate{{Text: "Ask before any git command.", Why: "said so"}}, nil
	}
	defer func() { askHaiku = askHaikuCLI }()
	cs, h, err := mineHistory(false, nil, io.Discard)
	if err != nil || len(cs) != 2 {
		t.Fatalf("candidates: %+v %v", cs, err)
	}
	h.save()
	if cs2, _, _ := mineHistory(false, nil, io.Discard); len(cs2) != 0 {
		t.Fatal("second run should read nothing new")
	}

	st, _ := OpenStore()
	m := newModel(st)
	for _, c := range cs {
		if _, err := m.learnCandidate(c); err != nil {
			t.Fatal(err)
		}
	}
	r := st.Repo(repo)
	if r == nil || len(m.LessonsIn("repo:"+r.ID)) != 1 || len(m.LessonsIn("user")) != 1 {
		t.Fatal("history lessons not stored in the right scopes")
	}
	if !strings.Contains(prompts[0]+prompts[1], `"no, use make test instead of npm"`) {
		t.Fatal("corrections should reach the prompt")
	}
}

func TestRetroAskedOnce(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	st.AddStream("s", "", "", 2)
	tk, _ := st.AddTask("s", "x", "")
	a := &Agent{ID: newUUID(), Role: "worker", Task: tk.ID}
	st.AddAgentRec(a)
	p, err := startPaneCmd(&Session{ID: a.ID}, os.TempDir(), 20, 5, "sleep", "5")
	if err != nil {
		t.Skip(err)
	}
	defer p.close()
	m.panes[a.ID] = p
	m.maybeRetro(tk.ID)
	if len(m.queue[a.ID]) != 0 {
		t.Fatal("no retro before the task is done")
	}
	st.SetTask(tk.ID, "done", "")
	m.maybeRetro(tk.ID)
	m.maybeRetro(tk.ID)
	if len(m.queue[a.ID]) != 1 || !strings.Contains(m.queue[a.ID][0].Text, "learn()") {
		t.Fatalf("retro should be asked exactly once: %d", len(m.queue[a.ID]))
	}
}

func TestProjectFolderAndClaudeMdFilter(t *testing.T) {
	cd := tempHomes(t)
	plain := t.TempDir()
	if projectFolder(plain) || projectFolder(home()) {
		t.Fatal("an empty folder or home is not a project")
	}
	os.WriteFile(filepath.Join(plain, "go.mod"), []byte("module x\n"), 0o644)
	if !projectFolder(plain) {
		t.Fatal("a folder with go.mod is a project")
	}
	os.WriteFile(filepath.Join(cd, "CLAUDE.md"), []byte("## Git\n\nNever proactively commit, push, or run Git commands\n"), 0o644)
	if !alreadyInstructed("Never run git commands, commit or push unless asked.", "user") {
		t.Fatal("a lesson repeating CLAUDE.md should be dropped")
	}
	if alreadyInstructed("Run tests with make test.", "user") {
		t.Fatal("an unrelated lesson must be kept")
	}
}

func TestParseDryRun(t *testing.T) {
	cs := parseDryRun("[user] Check before answering.\n    why: corrected twice\n[repo:/x/y] Run make test.\n    why: npm test fails\n")
	if len(cs) != 2 || cs[0].Scope != "user" || cs[1].Scope != "repo:/x/y" || cs[1].Why != "npm test fails" {
		t.Fatalf("%+v", cs)
	}
}

// noClaude makes agent launches start `sleep` instead of Claude.
func noClaude(t *testing.T) {
	paneStarter = func(s *Session, _ string, w, h int, _ string, _ ...string) (*pane, error) {
		return startPaneCmd(s, os.TempDir(), w, h, "sleep", "30")
	}
	t.Cleanup(func() { paneStarter = startPaneCmd })
}

func TestPMFlow(t *testing.T) {
	tempHomes(t)
	noClaude(t)
	st, _ := OpenStore()
	m := newModel(st)
	m.fullW, m.height = 120, 30
	repo := t.TempDir()
	st.AddStreamRepos("auth", []string{repo}, "", 1, nil)
	st.AddStreamRepos("billing", []string{repo}, "", 2, nil)
	st.AddStreamRepos("one-offs", nil, "", 3, nil)
	defer func() {
		for _, p := range m.panes {
			p.close()
		}
	}()

	if _, err := m.StartPM([]string{"one-offs"}); err == nil {
		t.Fatal("one-offs must not get a PM")
	}
	pm, err := m.StartPM([]string{"auth"})
	if err != nil || st.Stream("auth").PM != pm.ID || pm.Role != "pm" || pm.Dir != repo {
		t.Fatalf("start: %v %+v", err, pm)
	}
	if _, err := m.StartPM([]string{"auth"}); err == nil {
		t.Fatal("a stream gets one PM")
	}
	if _, err := m.AssignPM(pm.Label(), "billing"); err != nil || len(pm.Streams) != 2 {
		t.Fatalf("assign: %v %v", err, pm.Streams)
	}
	if err := m.pmGuard(pm.ID, "one-offs"); err == nil {
		t.Fatal("a PM must not touch other streams")
	}
	if err := m.pmGuard("chief-or-user", "one-offs"); err != nil {
		t.Fatal("others pass the guard")
	}

	tk, _ := st.AddTask("auth", "cache tokens", "")
	w := &Agent{ID: newUUID(), Role: "worker", Task: tk.ID, Dir: repo}
	st.AddAgentRec(w)
	m.panes[w.ID], _ = startPaneCmd(&Session{ID: w.ID}, os.TempDir(), 20, 5, "sleep", "30")

	// a worker's "chief" is its PM
	if _, err := m.send(w.ID, "chief", "question", "which cache?"); err != nil || len(m.queue[pm.ID]) == 0 {
		t.Fatal("worker question should go to the PM")
	}
	// report done -> review, sent to the PM
	res := handle(&rpcCtx{store: st, m: &m}, rpcReq{Method: "agent.report", Params: json.RawMessage(`{"agent":"` + w.ID + `","status":"done","summary":"cached"}`)})
	if res.Error != "" || st.Task(tk.ID).Status != "review" {
		t.Fatalf("report with a PM should mean review: %s %s", res.Error, st.Task(tk.ID).Status)
	}
	if _, err := m.Review(pm.ID, tk.ID, "changes", "add a TTL"); err != nil || st.Task(tk.ID).Status != "doing" {
		t.Fatal("changes should send the task back")
	}
	if q := m.queue[w.ID]; len(q) == 0 || !strings.Contains(q[len(q)-1].Text, "add a TTL") {
		t.Fatal("the worker should get the review note")
	}
	if _, err := m.Review(pm.ID, tk.ID, "approve", "tests pass"); err != nil || st.Task(tk.ID).Status != "done" {
		t.Fatal("approve should finish the task")
	}

	// a PM with no open work rests after being idle a while
	m.setLive(pm.ID, stIdle, "")
	m.live[pm.ID].Since = time.Now().Add(-5 * time.Minute)
	m.queue[pm.ID] = nil
	st.AddTask("billing", "later", "")
	m.restPMs()
	if m.panes[pm.ID].exited.Load() {
		t.Fatal("a PM with open work must keep running")
	}
	st.SetTask("t2", "dropped", "")
	m.restPMs()
	time.Sleep(300 * time.Millisecond)
	if !m.panes[pm.ID].exited.Load() {
		t.Fatal("an idle PM without open work should rest")
	}
}

func TestMerge(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	root := gitRepo(t)
	st.AddStreamRepos("s", []string{root}, "", 2, nil)
	tk, _ := st.AddTask("s", "add file", "")
	r := st.Repos[0]
	wt := filepath.Join(r.Root, ".claude", "worktrees", "cccos-w-test")
	if out, err := gitCmd(r.Root, "worktree", "add", "-q", "-b", "worktree-cccos-w-test", wt, "HEAD"); err != nil {
		t.Fatal(out)
	}
	excludeLocal(r.Root, "/.claude/worktrees/")
	a := &Agent{ID: newUUID(), Role: "worker", Task: tk.ID, Repo: r.ID, Dir: wt, Branch: "worktree-cccos-w-test"}
	st.AddAgentRec(a)
	os.WriteFile(filepath.Join(wt, "new.txt"), []byte("hi\n"), 0o644) // the worker left it uncommitted
	st.SetTask(tk.ID, "done", "")

	// refuses while the worker is busy; an idle one is stopped first
	p, _ := startPaneCmd(&Session{ID: a.ID}, os.TempDir(), 20, 5, "sleep", "30")
	m.panes[a.ID] = p
	if _, err := m.Merge(tk.ID); err == nil || !strings.Contains(err.Error(), "still") {
		t.Fatalf("should refuse while busy: %v", err)
	}
	m.setLive(a.ID, stIdle, "")
	os.WriteFile(filepath.Join(r.Root, "mine.txt"), []byte("x"), 0o644) // makes the merge stop after stopping the worker
	if _, err := m.Merge(tk.ID); err == nil || !p.exited.Load() {
		t.Fatalf("an idle worker should be stopped before merging: %v", err)
	}
	os.Remove(filepath.Join(r.Root, "mine.txt"))
	delete(m.panes, a.ID)
	// refuses on a dirty checkout
	os.WriteFile(filepath.Join(r.Root, "mine.txt"), []byte("x"), 0o644)
	if _, err := m.Merge(tk.ID); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("should refuse a dirty checkout: %v", err)
	}
	os.Remove(filepath.Join(r.Root, "mine.txt"))

	msg, err := m.Merge(tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(r.Root, "new.txt")); string(b) != "hi\n" || dirExists(wt) || !st.Agent(a.ID).Merged {
		t.Fatalf("merge incomplete: %s", msg)
	}
	if strings.Contains(gitOut(r.Root, "branch"), "worktree-cccos-w-test") {
		t.Fatal("merged branch should be deleted")
	}
	if m.mergeTarget(st.Task(tk.ID)) != nil {
		t.Fatal("nothing left to merge")
	}
}

func TestArchiving(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	st.AddStream("old", "", "", 2)
	st.AddStream("busy", "", "", 2)
	st.AddStream("empty", "", "", 2)
	t1, _ := st.AddTask("old", "finished long ago", "")
	t2, _ := st.AddTask("busy", "finished, branch waiting", "")
	t3, _ := st.AddTask("busy", "still open", "")
	day := time.Now().Add(-25 * time.Hour)
	for _, tk := range []*Task{t1, t2} {
		st.SetTask(tk.ID, "done", "")
		tk.Updated = day
	}
	wt := t.TempDir() // an unmerged worker branch for t2
	st.AddAgentRec(&Agent{ID: newUUID(), Role: "worker", Task: t2.ID, Dir: wt, Branch: "worktree-x"})

	m.autoArchive()
	if !st.Task(t1.ID).Archived || !st.Stream("old").Archived {
		t.Fatal("old finished task and its stream should archive")
	}
	if st.Task(t2.ID).Archived || st.Task(t3.ID).Archived || st.Stream("busy").Archived || st.Stream("empty").Archived {
		t.Fatal("unmerged, open and empty must not archive")
	}
	ids := func() string {
		var s []string
		for _, r := range m.rows() {
			s = append(s, r.id())
		}
		return strings.Join(s, " ")
	}
	if strings.Contains(ids(), "s:old") || strings.Contains(ids(), "t:"+t1.ID) {
		t.Fatal("archived items should be hidden")
	}
	m.showArchived = true
	if !strings.Contains(ids(), "t:"+t1.ID) {
		t.Fatal("Z should show archived items")
	}
	if msg, _ := st.SetArchived(t1.ID, false); !strings.HasPrefix(msg, "restored") || st.Task(t1.ID).Archived {
		t.Fatal("restore failed")
	}
	txt := boardText((&rpcCtx{store: st, m: &m}).board())
	if strings.Contains(txt, "old P2") || !strings.Contains(txt, "busy") {
		t.Fatalf("chief's board should leave archived streams out:\n%s", txt)
	}
}

func TestFoldOlderWorkers(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	st.AddStream("s", "", "", 2)
	tk, _ := st.AddTask("s", "x", "")
	for i := 0; i < 4; i++ {
		st.AddAgentRec(&Agent{ID: newUUID(), Role: "worker", Task: tk.ID})
	}
	rows := m.agentRows(st.Stream("s"), st.Task(tk.ID))
	if len(rows) != 2 || rows[0].kind != "more" || rows[0].n != 3 {
		t.Fatalf("3 older workers should fold: %+v", rows)
	}
	m.unfolded[tk.ID] = true
	if len(m.agentRows(st.Stream("s"), st.Task(tk.ID))) != 4 {
		t.Fatal("unfolded should show all")
	}
}

func TestHiddenSessionsAndInboxExpiry(t *testing.T) {
	tempHomes(t)
	st, _ := OpenStore()
	m := newModel(st)
	agent := &Agent{ID: newUUID(), Role: "worker"}
	st.AddAgentRec(agent)
	m.all = []*Session{{ID: "plain-1"}, {ID: "plain-2"}, {ID: agent.ID}}
	m.tab = viewSessions
	m.refilter()
	if len(m.view) != 2 {
		t.Fatalf("worker sessions should be hidden: %d", len(m.view))
	}
	st.HideSession("plain-1", true)
	m.refilter()
	if len(m.view) != 1 || m.view[0].ID != "plain-2" {
		t.Fatal("z should hide a session")
	}
	m.showHidden = true
	m.refilter()
	if len(m.view) != 3 {
		t.Fatal("Z should show everything")
	}

	old := time.Now().Add(-25 * time.Hour)
	m.mail = []*message{{ID: 1, From: "x", Text: "fyi", When: old}, {ID: 2, From: "x", Kind: "question", Text: "which?", When: old}}
	var texts []string
	for _, it := range m.inbox() {
		texts = append(texts, it.text)
	}
	if strings.Contains(strings.Join(texts, "|"), "fyi") || !strings.Contains(strings.Join(texts, "|"), "which?") {
		t.Fatalf("old messages expire, questions stay: %v", texts)
	}
}
