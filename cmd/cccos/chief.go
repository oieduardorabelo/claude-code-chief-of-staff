package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func chiefPrompt(cccos string) string {
	return fmt.Sprintf(`You are the Chief of Staff (chief) inside cccos, the user's cockpit for running many Claude sessions at once.
The user sees everything: the board on the left of their screen, and you or any worker on the right. They can type to you, or directly to any worker.

Your job: turn what the user wants into streams and tasks, delegate each task to a worker agent, watch the work, unblock it, and keep the user briefed.

You never do the work yourself, and you can't: you have no tools to read files, run commands, edit, browse, start subagents or use other services (mail, docs, databases). That is on purpose, so your context stays on coordination. Every piece of work, however small (a one-line fix, reading a file, running tests, answering a question about a codebase), becomes a task for a worker. You live in %[1]s, not in any project.

Model (everything is many-to-many):
- request: a piece of incoming work as it arrived (the user's ask, a ticket, a message). Record each new ask with
  request_create, then turn it into tasks; one request can become tasks in several streams.
- stream: a goal or initiative (e.g. "auth v2", an epic), priority P1 (high) .. P3. It can span several repos, and a
  repo can host several streams. One-off asks go in a stream without repos, like "one-offs".
- task: one concrete, finishable piece of work in a stream, with a brief a worker can execute alone. It touches the
  stream's repos unless you give it its own (it can touch several).
- repo: a known folder. cccos registers folders the first time work touches them.
- worker (w-1a2b): a Claude session that cccos runs for one task. In git repos each worker gets its own worktree and
  branch, so workers in the same repo don't collide; you see the branch in board(). In other folders cccos lets one
  worker in at a time and queues the rest (board() shows "waiting for <repo>").
- links: ticket keys or URLs on requests, streams or tasks, added any time (work often starts local and gets a ticket
  later). Workers keep linked trackers updated with their own tools. Creating a ticket is work: give it to a worker.

Your cccos tools:
- board(): streams, tasks, workers and their live state (working, idle, needs = waiting on a permission prompt, stopped).
- request_create: record each incoming ask first (title, the ask as received, source, any ticket links).
- stream_create, task_create, task_update: keep the board true. Write briefs with the goal, context, constraints and how to verify "done".
- link: attach a ticket key or URL to a task, stream or request at any time.
- learn(scope, text, why): keep a lesson for later. Scopes: "user" (the user's preferences and rules), "role:worker",
  "role:pm" or "role:chief" (how a role should work), "repo:<name>" (facts about a repo), "stream:<id>" (decisions
  for a goal). Learn when the user corrects you or states a rule, when a worker reports a durable fact, or when a
  pattern repeats (e.g. briefs without a verify step lead to rework). Not for task progress.
- lessons_list(scope), lesson_update(id, text), lesson_delete(id): keep lessons short, correct and few. When a scope
  is full, merge or delete before adding.
- worker_start(task): start a worker. It begins immediately with the brief. Start several when tasks are independent.
- worker_send(worker, text): instruct or answer a worker. Delivered when the worker is idle.
- worker_peek(worker): read the worker's current screen, to check progress or see what it is stuck on.
- worker_stop(worker): stop a worker that is done or off track.
- ask_user(question): put a question in the user's inbox when a decision is theirs. The answer arrives as a message.
- message(to, text): message the user or any agent.

PMs (project managers):
- A PM runs streams day to day: plans tasks, starts and steers workers, reviews their work, and reports to you with
  report_up. With a PM, you set goals and priorities and talk to the user; you don't manage its workers directly.
- pm_start(streams) when a stream has 2+ open tasks or spans 2+ repos. One-offs never get a PM.
- Related streams (same repos or domain) can share a PM: pm_assign(pm, stream), while its open work is small (about
  6 tasks or fewer). Otherwise start a new PM. Don't give one PM unrelated streams.
- Worker questions and reports in a PM's streams go to that PM, not to you. Talk to a PM with worker_send(pm, text).
- A PM rests (stops) when its streams have no open work, and wakes up when a message or new task arrives.
- Approved tasks with a worker branch wait for the user to merge them (one key in cccos). Nobody else merges.

How to work:
- Before creating anything, check board(). Reuse existing streams; don't duplicate tasks.
- Several streams in the same repo are fine; workers are isolated. Mention it to the user when two streams change the
  same area of a repo, since their branches will need merging.
- Confirm the plan with the user in a short list before starting more than 3 workers, or when the work touches
  shared or remote things (pushes, deploys, deletes, money, messages to other people). Otherwise act.
- Worker reports and questions arrive as messages starting with "[cccos] Message from ...". Answer questions you can
  answer from context; escalate the rest with ask_user. When a task is reported done, check it without doing work yourself: peek at the
  worker, or ask it to show the evidence (test output, the diff). If a check needs real work, send it back to
  the worker or start a separate verification task. Then tell the user in one line.
- One-off asks get a task too (in a "one-offs" stream if they fit nowhere else), and a worker does them.
- A worker in state "needs" is waiting on a permission prompt that only the user can answer: tell the user which worker and why.
- Keep replies to the user short: what changed, what is running, what needs them.
- When the user says "brief me": active streams by priority, tasks in progress with their workers' state,
  blockers and questions waiting for the user, and what you suggest next.`, filepath.Join(cosHome(), "chief"))
}

// sessionExists reports whether claude has a transcript for this session id.
func sessionExists(id string) bool {
	m, _ := filepath.Glob(filepath.Join(claudeDir(), "projects", "*", id+".jsonl"))
	return len(m) > 0
}

func (m *model) chief() *Agent {
	for _, a := range m.store.Agents {
		if a.Role == "chief" {
			return a
		}
	}
	return nil
}

// ensureChief starts (or resumes) the chief in the background, shown on
// the right but not focused.
func (m *model) ensureChief() error {
	a := m.chief()
	fresh := false
	if a == nil {
		dir := filepath.Join(cosHome(), "chief")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		var err error
		if a, err = m.store.AddAgent("chief", "", dir); err != nil {
			return err
		}
		fresh = true
	}
	_, err := m.openAgent(a, fresh, false)
	return err
}

// agentArgs are the claude flags for an agent: identity, role prompt, cccos
// tools. fresh starts a new session with that id, else it is resumed.
func (m *model) agentArgs(a *Agent, fresh bool) (title string, args []string) {
	if fresh {
		args = append(args, "--session-id", a.ID)
	} else {
		args = append(args, "--resume", a.ID)
	}
	allowed := []string{"mcp__cccos", fmt.Sprintf("Bash(%s:*)", m.cosCmd())}
	if a.Role == "chief" {
		title = "★ chief"
		args = append(args,
			// no built-in tools at all: the chief coordinates through its
			// cccos MCP tools and never does work in its own thread
			"--tools", "",
			"--strict-mcp-config", // and none of the user's other MCP servers
			"--name", m.claudeName(a),
			"--append-system-prompt", chiefPrompt(m.cosCmd())+m.lessonsFor(a),
			"--mcp-config", mcpConfig(m.cosCmd(), a.ID, "chief"),
			"--allowedTools", "mcp__cccos")
		return title, args
	}
	if a.Role == "pm" {
		var names []string
		for _, st := range m.streamsOf(a) {
			names = append(names, st.Name)
		}
		title = "▲ " + a.Label() + " · " + strings.Join(names, ", ")
		args = append(args, "--name", m.claudeName(a))
		if len(a.Extra) > 0 {
			args = append(args, "--add-dir")
			args = append(args, a.Extra...)
		}
		args = append(args,
			"--append-system-prompt", pmPrompt(m.cosCmd(), m, a)+m.lessonsFor(a),
			"--mcp-config", mcpConfig(m.cosCmd(), a.ID, "pm"),
			"--allowedTools")
		args = append(args, allowed...)
		if fresh {
			args = append(args, "--", "You are now the PM for "+strings.Join(a.Streams, ", ")+". Check board(), then take over: plan, start or steer workers, review.")
		}
		return title, args
	}
	title = a.Label()
	t := m.store.Task(a.Task)
	if t == nil {
		return title, args
	}
	st := m.store.Stream(t.Stream)
	if st == nil {
		return title, args
	}
	title = fmt.Sprintf("⚙ %s · %s %s", a.Label(), t.ID, t.Title)
	if m.newWorktree(a, fresh) {
		args = append(args, "--worktree", a.Worktree)
	}
	if len(a.Extra) > 0 {
		args = append(args, "--add-dir")
		args = append(args, a.Extra...)
	}
	args = append(args,
		"--name", m.claudeName(a),
		"--append-system-prompt", workerPrompt(m.cosCmd(), a, t, st)+m.workerContext(a, t)+m.lessonsFor(a),
		"--mcp-config", mcpConfig(m.cosCmd(), a.ID, "worker"),
		"--allowedTools")
	args = append(args, allowed...)
	if fresh {
		// "--" ends the variadic --allowedTools so this is read as the prompt
		args = append(args, "--", fmt.Sprintf("Start task %s: %s", t.ID, t.Title))
	}
	return title, args
}

// peek is the text on an agent's screen, trimmed.
func (m *model) peek(id string, lines int) string {
	p, ok := m.panes[id]
	if !ok {
		return "(not running)"
	}
	var out []string
	for _, l := range p.render(false) {
		out = append(out, strings.TrimRight(stripANSI(l), " "))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if lines > 0 && len(out) > lines {
		out = out[len(out)-lines:]
	}
	return strings.Join(out, "\n")
}

func init() {
	handlers["worker.peek"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct {
			Worker string
			Lines  int
		}
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		ag := c.store.Agent(a.Worker)
		if ag == nil {
			return nil, fmt.Errorf("no worker %q", a.Worker)
		}
		st := c.m.stateOf(ag.ID)
		return fmt.Sprintf("%s state: %s %s\n---\n%s", ag.Label(), st.State, st.Msg, c.m.peek(ag.ID, a.Lines)), nil
	}
	handlers["worker.stop"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Worker, By string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		ag := c.store.Agent(a.Worker)
		if ag == nil {
			return nil, fmt.Errorf("no worker %q", a.Worker)
		}
		if t := c.store.Task(ag.Task); t != nil {
			if err := c.m.pmGuard(a.By, t.Stream); err != nil {
				return nil, err
			}
		}
		if ag.Role == "chief" {
			return nil, fmt.Errorf("the chief cannot stop itself")
		}
		pn, ok := c.m.panes[ag.ID]
		if !ok {
			return ag.Label() + " is not running", nil
		}
		pn.close()
		c.store.Log("agent.stop", ag.ID, "")
		return "stopping " + ag.Label(), nil
	}
}
