package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// Learning from history: cccos reads your past Claude transcripts locally,
// boils each repo's sessions down to signals (rules you stated, your
// corrections, commands that worked), and asks Haiku to turn them into a
// few lessons. Only new or changed sessions are read again next time.

type signals struct {
	cwd      string
	sessions int
	rules    []string       // prompts that state a rule or preference
	fixes    []string       // your corrections right after Claude acted
	commands map[string]int // commands that worked, with counts
}

var (
	ruleRe = regexp.MustCompile(`(?i)\b(always|never|don'?t|do not|please use|make sure|from now on|prefer|instead of|no git|avoid|must|should not)\b`)
	fixRe  = regexp.MustCompile(`(?i)^(no\b|nope|don'?t|stop|wrong|that'?s not|not what|instead|actually|why did you|you should|undo|revert)`)
	cmdRe  = regexp.MustCompile(`(?i)^(make|npm|pnpm|yarn|bun|go|cargo|pytest|python3? -m|uv|poetry|gradle|mvn|dotnet|terraform|docker compose|just|rake|bundle exec)\b`)
)

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// readSignals scans one transcript. Returns its cwd too.
func readSignals(path string, into map[string]*signals) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	pending := map[string]string{} // tool_use id -> command
	var sig *signals
	date := ""
	assistantSpoke := false
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			var l struct {
				Type    string `json:"type"`
				Cwd     string `json:"cwd"`
				TS      string `json:"timestamp"`
				IsMeta  bool   `json:"isMeta"`
				Side    bool   `json:"isSidechain"`
				Message *struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &l) == nil && !l.Side && !l.IsMeta {
				if date == "" && len(l.TS) >= 10 {
					date = l.TS[:10]
				}
				if l.Cwd != "" && sig == nil {
					sig = into[l.Cwd]
					if sig == nil {
						sig = &signals{cwd: l.Cwd, commands: map[string]int{}}
						into[l.Cwd] = sig
					}
					sig.sessions++
				}
				if sig != nil && l.Message != nil {
					switch l.Type {
					case "assistant":
						var blocks []struct {
							Type  string `json:"type"`
							ID    string `json:"id"`
							Name  string `json:"name"`
							Input struct {
								Command string `json:"command"`
							} `json:"input"`
						}
						if json.Unmarshal(l.Message.Content, &blocks) == nil {
							for _, b := range blocks {
								if b.Type == "tool_use" && b.Name == "Bash" && cmdRe.MatchString(strings.TrimSpace(b.Input.Command)) {
									pending[b.ID] = clip(b.Input.Command, 80)
								}
							}
						}
						assistantSpoke = true
					case "user":
						var blocks []struct {
							Type    string `json:"type"`
							ID      string `json:"tool_use_id"`
							IsError bool   `json:"is_error"`
						}
						if json.Unmarshal(l.Message.Content, &blocks) == nil {
							for _, b := range blocks {
								if c, ok := pending[b.ID]; ok && b.Type == "tool_result" {
									if !b.IsError {
										sig.commands[c]++
									}
									delete(pending, b.ID)
								}
							}
						}
						p := promptText(l.Message.Content)
						if p == "" || strings.HasPrefix(p, "[cccos]") || strings.HasPrefix(p, "Start task t") {
							break
						}
						item := clip(p, 300)
						if date != "" {
							item = "[" + date + "] " + item
						}
						if assistantSpoke && fixRe.MatchString(p) {
							sig.fixes = append(sig.fixes, item)
						} else if ruleRe.MatchString(p) {
							sig.rules = append(sig.rules, item)
						}
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// historyState remembers which transcripts were read, by size and time.
type historyState struct {
	Done    map[string]int64 `json:"done"` // session file -> mod time (unix)
	LastRun time.Time        `json:"lastRun"`
}

func historyPath() string { return filepath.Join(cosHome(), "history.json") }

func loadHistory() *historyState {
	h := &historyState{Done: map[string]int64{}}
	if b, err := os.ReadFile(historyPath()); err == nil {
		_ = json.Unmarshal(b, h)
	}
	if h.Done == nil {
		h.Done = map[string]int64{}
	}
	return h
}

func (h *historyState) save() {
	b, _ := json.MarshalIndent(h, "", " ")
	_ = writeAtomic(historyPath(), b)
}

// candidate is a lesson Haiku proposed.
type candidate struct {
	Scope string `json:"scope"` // "user" or "repo:<path>"
	Text  string `json:"text"`
	Why   string `json:"why"`
}

const extractPrompt = `You turn signals from a developer's past Claude Code sessions into lessons for future AI agents.

Return ONLY a JSON array (no prose) of objects {"text": "...", "why": "..."}.
- text: one or two plain sentences an agent can act on. Imperative. Specific.
- why: the evidence, short (e.g. "said in 4 sessions", "corrected Claude twice").
- %s
- Only durable things: stated preferences and rules, repeated corrections, how to build/test/run, gotchas.
- Each lesson must help with future, different tasks. Leave out instructions about one specific deliverable
  (a particular script, email, document, client), and project status.
- Items are dated. When two conflict, the newer one wins; drop anything a newer item replaced or changed.
- Do NOT repeat rules that are already in your own instructions (CLAUDE.md files, memory): agents get those anyway.
- At most %d lessons. Return [] if nothing is durable.

Signals (%d sessions):
%s`

func renderSignals(s *signals) string {
	var b strings.Builder
	limit := func(xs []string, n int) []string {
		if len(xs) > n {
			return xs[len(xs)-n:] // most recent
		}
		return xs
	}
	if len(s.rules) > 0 {
		b.WriteString("Things the user asked for (rules, preferences):\n")
		for _, r := range limit(s.rules, 40) {
			fmt.Fprintf(&b, "- %q\n", r)
		}
	}
	if len(s.fixes) > 0 {
		b.WriteString("Corrections the user made right after Claude acted:\n")
		for _, r := range limit(s.fixes, 30) {
			fmt.Fprintf(&b, "- %q\n", r)
		}
	}
	if len(s.commands) > 0 {
		type kv struct {
			k string
			v int
		}
		var cs []kv
		for k, v := range s.commands {
			cs = append(cs, kv{k, v})
		}
		sort.Slice(cs, func(i, j int) bool { return cs[i].v > cs[j].v })
		if len(cs) > 15 {
			cs = cs[:15]
		}
		b.WriteString("Commands that ran successfully (count):\n")
		for _, c := range cs {
			fmt.Fprintf(&b, "- %s (%d)\n", c.k, c.v)
		}
	}
	return b.String()
}

// askHaiku runs one extraction with no tools, from a neutral folder.
// askHaiku is a variable so tests can stand in for Claude.
var askHaiku = askHaikuCLI

func askHaikuCLI(prompt string) ([]candidate, error) {
	cmd := exec.Command("claude", "-p", "--model", "haiku", "--tools", "", "--strict-mcp-config")
	cmd.Dir = os.TempDir()
	cmd.Env = childEnv()
	cmd.Stdin = strings.NewReader(prompt)
	done := make(chan struct{})
	var out []byte
	var err error
	go func() { out, err = cmd.Output(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Minute):
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("haiku timed out")
	}
	if err != nil {
		return nil, fmt.Errorf("claude -p: %v", err)
	}
	s := string(out)
	i, j := strings.Index(s, "["), strings.LastIndex(s, "]")
	if i < 0 || j < i {
		return nil, nil
	}
	var cs []candidate
	if err := json.Unmarshal([]byte(s[i:j+1]), &cs); err != nil {
		return nil, fmt.Errorf("bad JSON from haiku: %v", err)
	}
	return cs, nil
}

// mineHistory reads new transcripts and returns proposed lessons. It does
// not write anything; the caller learns them (through the cockpit if it
// runs). skip holds session ids to leave out (cccos's own agents).
func mineHistory(all bool, skip map[string]bool, progress io.Writer) ([]candidate, *historyState, error) {
	h := loadHistory()
	files, _ := filepath.Glob(filepath.Join(claudeDir(), "projects", "*", "*.jsonl"))
	byCwd := map[string]*signals{}
	read := 0
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		fi, err := os.Stat(f)
		if err != nil || skip[id] {
			continue
		}
		if !all && h.Done[f] == fi.ModTime().Unix() {
			continue
		}
		readSignals(f, byCwd)
		h.Done[f] = fi.ModTime().Unix()
		read++
	}
	fmt.Fprintf(progress, "read %d new sessions\n", read)

	// one batch for your preferences across everything, one per repo
	global := &signals{commands: map[string]int{}}
	type job struct {
		scope  string
		prompt string
	}
	var jobs []job
	for cwd, s := range byCwd {
		global.sessions += s.sessions
		global.rules = append(global.rules, s.rules...)
		global.fixes = append(global.fixes, s.fixes...)
		if !projectFolder(cwd) || (len(s.commands) == 0 && len(s.fixes)+len(s.rules) < 2) {
			continue // e.g. ~/Desktop: many unrelated things, not one repo
		}
		jobs = append(jobs, job{"repo:" + cwd, fmt.Sprintf(extractPrompt,
			"These are facts about one repository ("+filepath.Base(cwd)+"): how to work in it. Leave out general preferences.",
			5, s.sessions, renderSignals(s))})
	}
	if len(global.rules)+len(global.fixes) > 0 {
		jobs = append(jobs, job{"user", fmt.Sprintf(extractPrompt,
			"These are the user's general preferences and rules, true across projects. Leave out repo-specific facts.",
			10, global.sessions, renderSignals(global))})
	}
	fmt.Fprintf(progress, "asking haiku about %d groups\n", len(jobs))

	var (
		mu  sync.Mutex
		out []candidate
		wg  sync.WaitGroup
		sem = make(chan struct{}, 4)
	)
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cs, err := askHaiku(j.prompt)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fmt.Fprintf(progress, "  %s: %v\n", j.scope, err)
				return
			}
			kept := 0
			for _, c := range cs {
				if alreadyInstructed(c.Text, j.scope) {
					continue
				}
				c.Scope = j.scope
				out = append(out, c)
				kept++
			}
			fmt.Fprintf(progress, "  %s: %d lessons (%d already in CLAUDE.md)\n", j.scope, kept, len(cs)-kept)
		}(j)
	}
	wg.Wait()
	h.LastRun = time.Now()
	return out, h, nil
}

// learnCandidate stores one proposed lesson on the model (the cockpit, or
// an offline model when it isn't running).
func (m *model) learnCandidate(c candidate) (string, error) {
	scope := c.Scope
	if strings.HasPrefix(scope, "repo:") {
		path := strings.TrimPrefix(scope, "repo:")
		m.store.mu.Lock()
		r, err := m.store.ensureRepoLocked(path)
		if err == nil {
			err = m.store.saveLocked()
		}
		m.store.mu.Unlock()
		if err != nil {
			return "", err
		}
		scope = "repo:" + r.ID
	}
	_, msg, err := m.Learn(scope, c.Text, c.Why, "history")
	return msg, err
}

func cmdLearnHistory(args []string) error {
	fs := flag.NewFlagSet("learn-history", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "show proposed lessons, store nothing")
	all := fs.Bool("all", false, "read every session again, not only new ones")
	apply := fs.String("apply", "", "store the lessons in this file (a -dry-run output you reviewed or edited)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := OpenStore()
	if err != nil {
		return err
	}
	if *apply != "" {
		b, err := os.ReadFile(*apply)
		if err != nil {
			return err
		}
		cs := parseDryRun(string(b))
		h := markAllRead()
		n := learnAll(cs)
		h.save()
		fmt.Printf("%d new lessons from %d in %s. Review them in view 5.\n", n, len(cs), *apply)
		return nil
	}
	skip := map[string]bool{}
	for _, a := range st.Agents {
		skip[a.ID] = true
	}
	cs, h, err := mineHistory(*all, skip, os.Stderr)
	if err != nil {
		return err
	}
	if *dry {
		for _, c := range cs {
			fmt.Printf("[%s] %s\n    why: %s\n", c.Scope, c.Text, c.Why)
		}
		return nil
	}
	n := learnAll(cs)
	h.save()
	fmt.Printf("%d new lessons from %d proposed (duplicates and full scopes skipped). Review them in view 5.\n", n, len(cs))
	return nil
}

func init() {
	handlers["learn.candidate"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var cd candidate
		if err := json.Unmarshal(p, &cd); err != nil {
			return nil, err
		}
		m := c.m
		if m == nil {
			m = &model{store: c.store}
		}
		return m.learnCandidate(cd)
	}
}

// ---------- automatic runs and retros ----------

type historyMsg struct {
	cands []candidate
	h     *historyState
}

// historyCmd mines history in the background at most once a day.
func (m *model) historyCmd() tea.Cmd {
	if noHistory || time.Since(loadHistory().LastRun) < 24*time.Hour {
		return nil
	}
	skip := map[string]bool{}
	for _, a := range m.store.Agents {
		skip[a.ID] = true
	}
	return func() tea.Msg {
		cs, h, err := mineHistory(false, skip, io.Discard)
		if err != nil {
			return nil
		}
		return historyMsg{cs, h}
	}
}

// noHistory turns off automatic learning from history (cccos -no-history).
var noHistory bool

const retroText = `Before you stop: is there anything a future worker on this repo or stream should know? For example how to build or test, a gotcha you hit, where something lives, or a rule the user gave. If yes, call learn() for each (at most 3, short). If not, just say "nothing to learn". Don't redo or extend the work.`

// maybeRetro asks a finished task's worker for lessons, once per task.
func (m *model) maybeRetro(taskID string) {
	if m.retroAsked[taskID] {
		return
	}
	t := m.store.Task(taskID)
	if t == nil || (t.Status != "done" && t.Status != "dropped") {
		return
	}
	for i := len(t.Agents) - 1; i >= 0; i-- {
		if _, running := m.panes[t.Agents[i]]; running {
			m.retroAsked[taskID] = true
			_, _ = m.send("cccos", t.Agents[i], "retro", retroText)
			return
		}
	}
}

// projectFolder reports whether a folder is one project (a git repo, or
// has a project file), not a container like ~/Desktop.
func projectFolder(dir string) bool {
	if dir == home() || !dirExists(dir) {
		return false
	}
	if gitOut(dir, "rev-parse", "--show-toplevel") != "" {
		return true
	}
	for _, f := range []string{"package.json", "go.mod", "pyproject.toml", "Cargo.toml", "Makefile", "CLAUDE.md",
		"requirements.txt", "pom.xml", "build.gradle", "Gemfile", "composer.json", "deno.json", "mix.exs", "*.tf"} {
		if m, _ := filepath.Glob(filepath.Join(dir, f)); len(m) > 0 {
			return true
		}
	}
	return false
}

// alreadyInstructed drops lessons that repeat your CLAUDE.md: every agent
// gets those anyway. Word overlap with any line counts as a repeat.
func alreadyInstructed(text, scope string) bool {
	docs := []string{filepath.Join(claudeDir(), "CLAUDE.md")}
	if p := strings.TrimPrefix(scope, "repo:"); p != scope {
		docs = append(docs, filepath.Join(p, "CLAUDE.md"))
	}
	words := func(s string) map[string]bool {
		w := map[string]bool{}
		for _, x := range strings.Fields(norm(s)) {
			if len(x) > 3 {
				w[x] = true
			}
		}
		return w
	}
	tw := words(text)
	if len(tw) == 0 {
		return false
	}
	for _, d := range docs {
		b, err := os.ReadFile(d)
		if err != nil {
			continue
		}
		for _, para := range strings.Split(string(b), "\n\n") {
			pw := words(para)
			common := 0
			for x := range tw {
				if pw[x] {
					common++
				}
			}
			if float64(common)/float64(len(tw)) >= 0.5 {
				return true
			}
		}
	}
	return false
}

// learnAll stores candidates through the cockpit if it runs (one writer),
// else directly. Returns how many were new.
func learnAll(cs []candidate) int {
	n := 0
	for _, c := range cs {
		var out string
		if err := call("learn.candidate", c, &out); err != nil {
			fmt.Fprintf(os.Stderr, "  skip: %v\n", err)
			continue
		}
		if strings.HasPrefix(out, "learned") {
			n++
		}
	}
	return n
}

// parseDryRun reads the -dry-run format:
//
//	[scope] lesson text
//	    why: evidence
func parseDryRun(s string) []candidate {
	var out []candidate
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "["):
			if i := strings.Index(t, "] "); i > 1 {
				out = append(out, candidate{Scope: t[1:i], Text: strings.TrimSpace(t[i+2:])})
			}
		case strings.HasPrefix(t, "why:") && len(out) > 0:
			out[len(out)-1].Why = strings.TrimSpace(strings.TrimPrefix(t, "why:"))
		}
	}
	return out
}

// markAllRead records every current transcript as read, so the automatic
// run only looks at sessions after this point.
func markAllRead() *historyState {
	h := loadHistory()
	files, _ := filepath.Glob(filepath.Join(claudeDir(), "projects", "*", "*.jsonl"))
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil {
			h.Done[f] = fi.ModTime().Unix()
		}
	}
	h.LastRun = time.Now()
	return h
}
