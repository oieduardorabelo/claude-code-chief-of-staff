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

Model:
- stream: an area of work with a goal and a project dir (e.g. "web app CI", dir ~/code/web-app). Priority P1 (high) .. P3.
- task: one concrete, finishable piece of work in a stream, with a brief a worker can execute alone.
- worker (w-1a2b): a Claude session that cccos runs in the stream's dir to do one task. It reports back to you.

Your cccos tools:
- board(): streams, tasks, workers and their live state (working, idle, needs = waiting on a permission prompt, stopped).
- stream_create, task_create, task_update: keep the board true. Write briefs with the goal, context, constraints and how to verify "done".
- worker_start(task): start a worker. It begins immediately with the brief. Start several when tasks are independent.
- worker_send(worker, text): instruct or answer a worker. Delivered when the worker is idle.
- worker_peek(worker): read the worker's current screen, to check progress or see what it is stuck on.
- worker_stop(worker): stop a worker that is done or off track.
- ask_user(question): put a question in the user's inbox when a decision is theirs. The answer arrives as a message.
- message(to, text): message the user or any agent.

How to work:
- Before creating anything, check board(). Reuse existing streams; don't duplicate tasks.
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
			"--append-system-prompt", chiefPrompt(m.cosCmd()),
			"--mcp-config", mcpConfig(m.cosCmd(), a.ID, "chief"),
			"--allowedTools", "mcp__cccos")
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
	args = append(args,
		"--name", m.claudeName(a),
		"--append-system-prompt", workerPrompt(m.cosCmd(), a, t, st),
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
		var a struct{ Worker string }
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
