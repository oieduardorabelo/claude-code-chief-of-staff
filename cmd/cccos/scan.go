package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const cacheVersion = 3

type Session struct {
	ID          string    `json:"id"`
	Path        string    `json:"path"`
	ProjectDir  string    `json:"projectDir"`
	Cwd         string    `json:"cwd"`
	Title       string    `json:"title"`
	FirstPrompt string    `json:"firstPrompt"`
	LastPrompt  string    `json:"lastPrompt"`
	Branch      string    `json:"branch"`
	Model       string    `json:"model"`
	Version     string    `json:"version"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	Prompts     int       `json:"prompts"`
	Messages    int       `json:"messages"`
	Subagents   int       `json:"subagents"`
	Size        int64     `json:"size"`
	ModTime     time.Time `json:"modTime"`

	// live info, never cached
	Live       bool   `json:"-"`
	LiveStatus string `json:"-"`
	LiveName   string `json:"-"`
	PID        int    `json:"-"`
}

// Updated is the best guess of last activity.
func (s *Session) Updated() time.Time {
	if !s.End.IsZero() {
		return s.End
	}
	return s.ModTime
}

func (s *Session) Created() time.Time {
	if !s.Start.IsZero() {
		return s.Start
	}
	return s.ModTime
}

func (s *Session) DisplayTitle() string {
	if s.Title != "" {
		return s.Title
	}
	if s.FirstPrompt != "" {
		return s.FirstPrompt
	}
	return "(no prompt)"
}

func claudeDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// ---------- cache ----------

type cacheEntry struct {
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	S       Session   `json:"s"`
}

type cacheFile struct {
	Version int                    `json:"version"`
	Entries map[string]*cacheEntry `json:"entries"`
}

func cachePath() string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "cccos", "index.json")
}

func loadCache() *cacheFile {
	c := &cacheFile{Version: cacheVersion, Entries: map[string]*cacheEntry{}}
	b, err := os.ReadFile(cachePath())
	if err != nil {
		return c
	}
	var disk cacheFile
	if json.Unmarshal(b, &disk) != nil || disk.Version != cacheVersion || disk.Entries == nil {
		return c
	}
	return &disk
}

func saveCache(c *cacheFile) {
	p := cachePath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, p)
	}
}

// ---------- scan ----------

// ScanSessions lists every top-level session file under ~/.claude/projects.
func ScanSessions() ([]*Session, error) {
	root := filepath.Join(claudeDir(), "projects")
	files, err := filepath.Glob(filepath.Join(root, "*", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		if _, err := os.Stat(root); err != nil {
			return nil, errors.New("no sessions dir: " + root)
		}
	}

	cache := loadCache()
	fresh := &cacheFile{Version: cacheVersion, Entries: map[string]*cacheEntry{}}

	var (
		mu  sync.Mutex
		out []*Session
		wg  sync.WaitGroup
	)
	jobs := make(chan string)
	workers := runtime.NumCPU()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range jobs {
				fi, err := os.Stat(path)
				if err != nil {
					continue
				}
				var s Session
				if ce, ok := cache.Entries[path]; ok && ce.Size == fi.Size() && ce.ModTime.Equal(fi.ModTime()) {
					s = ce.S
				} else {
					s = parseSession(path)
					s.Size = fi.Size()
					s.ModTime = fi.ModTime()
				}
				s.Subagents = countSubagents(path)
				mu.Lock()
				fresh.Entries[path] = &cacheEntry{Size: fi.Size(), ModTime: fi.ModTime(), S: s}
				out = append(out, &s)
				mu.Unlock()
			}
		}()
	}
	for _, f := range files {
		jobs <- f
	}
	close(jobs)
	wg.Wait()

	saveCache(fresh)
	applyLive(out)
	sort.Slice(out, func(i, j int) bool { return out[i].Updated().After(out[j].Updated()) })
	return out, nil
}

func countSubagents(path string) int {
	dir := strings.TrimSuffix(path, ".jsonl")
	m, _ := filepath.Glob(filepath.Join(dir, "subagents", "*.jsonl"))
	return len(m)
}

type rawLine struct {
	Type        string `json:"type"`
	Cwd         string `json:"cwd"`
	Timestamp   string `json:"timestamp"`
	GitBranch   string `json:"gitBranch"`
	Version     string `json:"version"`
	IsMeta      bool   `json:"isMeta"`
	IsSidechain bool   `json:"isSidechain"`
	AiTitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"`
	Summary     string `json:"summary"`
	LastPrompt  string `json:"lastPrompt"`
	Message     *struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func parseSession(path string) Session {
	base := filepath.Base(path)
	s := Session{
		ID:         strings.TrimSuffix(base, ".jsonl"),
		Path:       path,
		ProjectDir: filepath.Base(filepath.Dir(path)),
	}
	f, err := os.Open(path)
	if err != nil {
		return s
	}
	defer f.Close()

	var aiTitle, customTitle, summary, lastPromptRec, lastPromptSeen string
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			var l rawLine
			if json.Unmarshal(line, &l) == nil {
				if l.Timestamp != "" {
					if t, e := time.Parse(time.RFC3339Nano, l.Timestamp); e == nil {
						if s.Start.IsZero() || t.Before(s.Start) {
							s.Start = t
						}
						if t.After(s.End) {
							s.End = t
						}
					}
				}
				if l.Cwd != "" && s.Cwd == "" {
					s.Cwd = l.Cwd
				}
				if l.GitBranch != "" {
					s.Branch = l.GitBranch
				}
				if l.Version != "" {
					s.Version = l.Version
				}
				switch l.Type {
				case "ai-title":
					aiTitle = l.AiTitle
				case "custom-title":
					customTitle = l.CustomTitle
				case "summary":
					if summary == "" {
						summary = l.Summary
					}
				case "last-prompt":
					lastPromptRec = l.LastPrompt
				case "assistant":
					if !l.IsSidechain {
						s.Messages++
						if l.Message != nil && l.Message.Model != "" && l.Message.Model != "<synthetic>" {
							s.Model = l.Message.Model
						}
					}
				case "user":
					if l.IsSidechain || l.IsMeta || l.Message == nil {
						break
					}
					s.Messages++
					if p := promptText(l.Message.Content); p != "" {
						s.Prompts++
						if s.FirstPrompt == "" {
							s.FirstPrompt = p
						}
						lastPromptSeen = p
					}
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				break
			}
			break
		}
	}

	if s.Cwd == "" {
		// best effort: project dir name is the cwd with "/" and "." replaced by "-"
		guess := strings.ReplaceAll(s.ProjectDir, "-", "/")
		if fi, err := os.Stat(guess); err == nil && fi.IsDir() {
			s.Cwd = guess
		}
	}

	switch {
	case customTitle != "":
		s.Title = customTitle
	case aiTitle != "":
		s.Title = aiTitle
	case summary != "":
		s.Title = summary
	}
	if lastPromptSeen != "" {
		s.LastPrompt = lastPromptSeen
	} else {
		s.LastPrompt = clean(lastPromptRec)
	}
	return s
}

var (
	tagRe   = regexp.MustCompile(`<[^>]+>`)
	spaceRe = regexp.MustCompile(`\s+`)
)

// promptText returns the human prompt text of a user message, or "" when
// the message is a tool result or harness noise.
func promptText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return ""
		}
		return clean(s)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "tool_result" {
			return ""
		}
		if b.Type == "text" {
			if t := clean(b.Text); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, " ")
}

var noisePrefixes = []string{
	"<system-reminder", "<local-command", "<command-message", "<bash-",
	"<task-notification", "<user-memory", "Caveat:", "[Request interrupted",
	"This session is being continued",
}

func clean(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "<command-name>") {
		name := between(s, "<command-name>", "</command-name>")
		args := between(s, "<command-args>", "</command-args>")
		return strings.TrimSpace(name + " " + spaceRe.ReplaceAllString(args, " "))
	}
	for _, p := range noisePrefixes {
		if strings.HasPrefix(s, p) {
			return ""
		}
	}
	s = tagRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
}

func between(s, a, b string) string {
	i := strings.Index(s, a)
	if i < 0 {
		return ""
	}
	s = s[i+len(a):]
	if j := strings.Index(s, b); j >= 0 {
		return s[:j]
	}
	return s
}

// ---------- live sessions ----------

type liveInfo struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Status    string `json:"status"`
	Name      string `json:"name"`
}

func readLive() map[string]liveInfo {
	out := map[string]liveInfo{}
	files, _ := filepath.Glob(filepath.Join(claudeDir(), "sessions", "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var li liveInfo
		if json.Unmarshal(b, &li) != nil || li.SessionID == "" || li.PID <= 0 {
			continue
		}
		if !pidAlive(li.PID) {
			continue
		}
		out[li.SessionID] = li
	}
	return out
}

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func applyLive(ss []*Session) {
	live := readLive()
	for _, s := range ss {
		if li, ok := live[s.ID]; ok {
			s.Live, s.LiveStatus, s.LiveName, s.PID = true, li.Status, li.Name, li.PID
		} else {
			s.Live, s.LiveStatus, s.LiveName, s.PID = false, "", "", 0
		}
	}
}
