package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
