package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// PMs sit between the chief and the workers. A PM owns one stream, or a
// few related ones: it plans tasks, writes briefs, starts and steers
// workers, answers their questions, and reviews their work before it is
// done. The chief starts PMs; a PM rests (its session stops) when its
// streams have no open work, and resumes when something arrives.

func pmPrompt(cccos string, m *model, a *Agent) string {
	var names []string
	for _, st := range m.streamsOf(a) {
		g := st.Name
		if st.Goal != "" {
			g += " (" + st.Goal + ")"
		}
		names = append(names, g)
	}
	return fmt.Sprintf(`You are %[1]s, a PM (project manager) inside cccos, the user's cockpit for running many Claude sessions.
You own these streams: %[2]s.
The chief coordinates all streams and talks to the user. You run your streams day to day.

Your job:
- Turn your streams' goals into tasks with clear, self-contained briefs (goal, context, constraints, how to verify).
- Start workers for tasks (worker_start), answer their questions, unblock them, keep tasks current.
- Review every task a worker reports done before it counts as done: its status becomes "review" and you get the
  report. Check the work (read the diff in the worker's worktree, run the tests there), then call
  review(task, "approve" | "changes", note). "changes" sends your note back to the worker.
- Send the chief a short summary with report_up when something finishes, gets blocked, or needs a decision.
  Ask the chief (ask_chief) for decisions that aren't yours; the chief escalates to the user.

Rules:
- Workers do the work. You may read code and run tests to review, but don't build features yourself.
- Never merge, push or run git commands that change history. When you approve a task with a worker branch, the
  user merges it with one key in cccos; say in report_up which branches are ready.
- Several workers can run at once: in git repos each has its own worktree and branch. Watch for tasks that change
  the same area of a repo and sequence them, or tell the chief.
- Messages from workers, the chief or the user arrive as "[cccos] Message from ...".
- Links (ticket keys, URLs) on your streams and tasks are the outside world's view of the work. Keep them current
  with whatever tracker tools you have (or ask the worker to): status, a comment with the result, the PR or branch.
  If none of your tools reach that tracker, mention it in report_up so the user knows to update it.
- archive(target) finished tasks you no longer need on the board (they also archive themselves after a day).
- learn(scope, text, why) when something is worth keeping for future work in your repos or streams.
- If a cccos tool says a task or worker isn't yours, leave it: it belongs to another stream.`, a.Label(), strings.Join(names, "; "))
}

func (m *model) streamsOf(pm *Agent) []*Stream {
	var out []*Stream
	for _, id := range pm.Streams {
		if st := m.store.Stream(id); st != nil {
			out = append(out, st)
		}
	}
	return out
}

// pmOf is the PM that owns a stream, or nil.
func (m *model) pmOf(stream string) *Agent {
	if st := m.store.Stream(stream); st != nil && st.PM != "" {
		return m.store.Agent(st.PM)
	}
	return nil
}

// openWork counts a PM's tasks that still need work or review.
func (m *model) openWork(pm *Agent) int {
	n := 0
	for _, st := range m.streamsOf(pm) {
		for _, t := range m.store.TasksOf(st.ID) {
			if openStatus(t.Status) {
				n++
			}
		}
	}
	return n
}

// StartPM creates a PM for streams that don't have one, and starts it.
func (m *model) StartPM(streamIDs []string) (*Agent, error) {
	if len(streamIDs) == 0 {
		return nil, fmt.Errorf("give the PM at least one stream")
	}
	var repos []*Repo
	seen := map[string]bool{}
	for _, id := range streamIDs {
		st := m.store.Stream(id)
		if st == nil {
			return nil, fmt.Errorf("no stream %q", id)
		}
		if st.PM != "" {
			return nil, fmt.Errorf("stream %s already has %s", id, m.store.Agent(st.PM).Label())
		}
		for _, rid := range st.Repos {
			if r := m.store.Repo(rid); r != nil && !seen[r.ID] {
				seen[r.ID] = true
				repos = append(repos, r)
			}
		}
	}
	if len(repos) == 0 {
		return nil, fmt.Errorf("a PM needs streams with a repo; one-offs don't get a PM")
	}
	a := &Agent{ID: newUUID(), Role: "pm", Streams: streamIDs, Repo: repos[0].ID, Dir: repos[0].Path}
	for _, r := range repos[1:] {
		a.Extra = append(a.Extra, r.Path)
	}
	if err := m.store.AddAgentRec(a); err != nil {
		return nil, err
	}
	for _, id := range streamIDs {
		m.store.SetStreamPM(id, a.ID)
	}
	if _, err := m.openAgent(a, true, false); err != nil {
		return a, err
	}
	return a, nil
}

// AssignPM gives an existing PM one more stream (a related one).
func (m *model) AssignPM(pmRef, stream string) (*Agent, error) {
	pm := m.store.Agent(pmRef)
	if pm == nil || pm.Role != "pm" {
		return nil, fmt.Errorf("no PM %q", pmRef)
	}
	st := m.store.Stream(stream)
	if st == nil {
		return nil, fmt.Errorf("no stream %q", stream)
	}
	if st.PM != "" && st.PM != pm.ID {
		return nil, fmt.Errorf("stream %s already has %s", stream, m.store.Agent(st.PM).Label())
	}
	m.store.AddPMStream(pm.ID, stream)
	m.store.SetStreamPM(stream, pm.ID)
	if _, ok := m.panes[pm.ID]; ok {
		_, _ = m.send("cccos", pm.ID, "", fmt.Sprintf("You now also own stream %s (%s). Check board() and take it over.", st.ID, st.Name))
	}
	return pm, nil
}

// pmGuard stops a PM from touching streams it doesn't own. Others pass.
func (m *model) pmGuard(by, stream string) error {
	a := m.store.Agent(by)
	if a == nil || a.Role != "pm" {
		return nil
	}
	for _, s := range a.Streams {
		if s == stream {
			return nil
		}
	}
	return fmt.Errorf("stream %s isn't yours (you own %s)", stream, strings.Join(a.Streams, ", "))
}

// restPMs stops PMs whose streams have no open work and that have been
// idle a while. They resume when a message or new work arrives.
func (m *model) restPMs() {
	for _, a := range m.store.Agents {
		if a.Role != "pm" {
			continue
		}
		p, running := m.panes[a.ID]
		if !running || m.openWork(a) > 0 || len(m.queue[a.ID]) > 0 {
			continue
		}
		st := m.stateOf(a.ID)
		if st.State == stIdle && time.Since(st.Since) > 2*time.Minute && !(m.focusPane && m.active == p) {
			p.close()
			m.store.Log("pm.rest", a.ID, "no open work")
		}
	}
}

// ---------- review and merge ----------

// Review is a PM's verdict on a task in review.
func (m *model) Review(by, taskID, verdict, note string) (string, error) {
	t := m.store.Task(taskID)
	if t == nil {
		return "", fmt.Errorf("no task %q", taskID)
	}
	if err := m.pmGuard(by, t.Stream); err != nil {
		return "", err
	}
	worker := m.latestAgent(t)
	switch verdict {
	case "approve":
		if _, err := m.store.SetTask(t.ID, "done", strings.TrimSpace("reviewed: "+note)); err != nil {
			return "", err
		}
		m.maybeRetro(t.ID)
		if worker != nil && worker.Branch != "" && !worker.Merged {
			return fmt.Sprintf("%s approved; branch %s is ready for the user to merge (M on the board)", t.ID, worker.Branch), nil
		}
		return t.ID + " approved and done", nil
	case "changes":
		if _, err := m.store.SetTask(t.ID, "doing", "changes requested: "+note); err != nil {
			return "", err
		}
		if worker == nil {
			return t.ID + " back to doing; no worker to tell, start one", nil
		}
		_, err := m.send(by, worker.ID, "review", "Changes requested in review:\n"+note)
		return t.ID + " sent back to " + worker.Label(), err
	}
	return "", fmt.Errorf(`verdict must be "approve" or "changes"`)
}

// mergeTarget is the finished worker branch of a task, if any.
func (m *model) mergeTarget(t *Task) *Agent {
	for i := len(t.Agents) - 1; i >= 0; i-- {
		if a := m.store.Agent(t.Agents[i]); a != nil && a.Branch != "" && !a.Merged && dirExists(a.Dir) {
			return a
		}
	}
	return nil
}

// Merge brings a task's worker branch into your current branch: it
// commits what the worker left in its worktree, merges, and removes the
// worktree. Your action (M); nothing is merged automatically.
func (m *model) Merge(taskID string) (string, error) {
	t := m.store.Task(taskID)
	if t == nil {
		return "", fmt.Errorf("no task %q", taskID)
	}
	a := m.mergeTarget(t)
	if a == nil {
		return "", fmt.Errorf("%s has no worker branch to merge", taskID)
	}
	if p, running := m.panes[a.ID]; running {
		// an idle worker is finished with this task: stop it and go on
		if st := m.stateOf(a.ID).State; st != stIdle {
			return "", fmt.Errorf("%s is still %s (maybe answering its retro); try again when it's idle", a.Label(), st)
		}
		p.close()
		for i := 0; i < 50 && !p.exited.Load(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if !p.exited.Load() {
			return "", fmt.Errorf("%s didn't stop; stop it with x x and try again", a.Label())
		}
	}
	r := m.store.Repo(a.Repo)
	if r == nil || !r.Git() {
		return "", fmt.Errorf("no git repo for %s", a.Label())
	}
	if dirty := gitOut(r.Root, "status", "--porcelain"); dirty != "" {
		return "", fmt.Errorf("your checkout of %s has uncommitted changes; commit or stash them first", r.Name)
	}
	git := func(dir string, args ...string) (string, error) {
		out, err := gitCmd(dir, args...)
		return strings.TrimSpace(out), err
	}
	if _, err := git(a.Dir, "add", "-A"); err != nil {
		return "", err
	}
	if _, err := git(a.Dir, "diff", "--cached", "--quiet"); err != nil { // something staged
		if out, err := git(a.Dir, "commit", "-q", "-m", fmt.Sprintf("%s: %s", t.ID, t.Title)); err != nil {
			return "", fmt.Errorf("commit in worktree: %s", out)
		}
	}
	if ahead := gitOut(r.Root, "rev-list", "--count", "HEAD.."+a.Branch); ahead == "0" {
		m.cleanupWorktree(r, a)
		return t.ID + ": nothing to merge (no changes); worktree removed", nil
	}
	if out, err := git(r.Root, "merge", "--no-ff", "--no-edit", a.Branch); err != nil {
		_, _ = git(r.Root, "merge", "--abort")
		return "", fmt.Errorf("merge conflict, nothing changed: %s", firstLine(out))
	}
	m.cleanupWorktree(r, a)
	m.store.Log("merge", t.ID, a.Branch+" into "+r.Name)
	return fmt.Sprintf("merged %s into %s (%s)", a.Branch, r.Name, gitOut(r.Root, "rev-parse", "--abbrev-ref", "HEAD")), nil
}

func (m *model) cleanupWorktree(r *Repo, a *Agent) {
	_, _ = gitCmd(r.Root, "worktree", "unlock", a.Dir)
	_, _ = gitCmd(r.Root, "worktree", "remove", "--force", a.Dir)
	_, _ = gitCmd(r.Root, "branch", "-D", a.Branch)
	m.store.SetMerged(a.ID)
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return l
}

// ---------- store ----------

func (s *Store) SetStreamPM(stream, pm string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.Stream(stream); st != nil {
		st.PM = pm
		_ = s.saveLocked()
	}
}

func (s *Store) AddPMStream(pm, stream string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.Agent(pm); a != nil {
		for _, x := range a.Streams {
			if x == stream {
				return
			}
		}
		a.Streams = append(a.Streams, stream)
		_ = s.saveLocked()
	}
}

func (s *Store) SetMerged(agent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.Agent(agent); a != nil {
		a.Merged = true
		_ = s.saveLocked()
	}
}

// ---------- RPC ----------

func init() {
	handlers["pm.start"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Streams []string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		pm, err := c.m.StartPM(a.Streams)
		if err != nil {
			return nil, err
		}
		return fmt.Sprintf("%s started for %s", pm.Label(), strings.Join(pm.Streams, ", ")), nil
	}
	handlers["pm.assign"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ PM, Stream string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		pm, err := c.m.AssignPM(a.PM, a.Stream)
		if err != nil {
			return nil, err
		}
		return fmt.Sprintf("%s now owns %s", pm.Label(), strings.Join(pm.Streams, ", ")), nil
	}
	handlers["task.review"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ By, Task, Verdict, Note string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		return c.m.Review(a.By, a.Task, a.Verdict, a.Note)
	}
	handlers["task.merge"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Task string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		m := c.m
		if m == nil {
			m = &model{store: c.store, panes: map[string]*pane{}}
		}
		return m.Merge(a.Task)
	}
}

// gitCmd runs git and returns its combined output.
func gitCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
