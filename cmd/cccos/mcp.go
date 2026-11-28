package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// `cccos mcp -agent <session id>` is an MCP server (stdio, newline-delimited
// JSON-RPC) that cccos plugs into every agent it starts. Each tool call is
// forwarded to the cockpit over the socket.

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func strList(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

var workerTools = []mcpTool{
	{"report", "Report progress on your task to cccos. Updates the board and tells the chief. " +
		"Use status=progress for milestones, blocked when you need something you cannot get yourself, done when the task is finished.",
		obj(map[string]any{
			"status":  map[string]any{"type": "string", "enum": []string{"progress", "blocked", "done"}},
			"summary": str("Short, concrete summary: what changed, what is left, or what you need."),
		}, "status", "summary")},
	{"ask_chief", "Ask the chief of staff a question. The answer arrives later as a new message in this conversation, " +
		"so after asking, stop and wait.",
		obj(map[string]any{"question": str("The question, with enough context to answer it.")}, "question")},
	{"message", "Send a message to another agent (by name, e.g. w-1a2b), to the chief, or to the user. " +
		"It is typed into their conversation when they are idle.",
		obj(map[string]any{"to": str(`"chief", "user", or an agent name like w-1a2b`), "text": str("The message.")}, "to", "text")},
	{"board", "Show the whole cccos board: streams, tasks, statuses and agents.", obj(map[string]any{})},
	{"learn", "Keep a lesson for future work: a durable fact others would hit again (how to build or test, a gotcha, where something lives, a rule the user gave). Not task progress.",
		obj(map[string]any{"text": str("The lesson, one or two plain sentences."), "why": str("What happened that taught it (evidence)."),
			"scope": map[string]any{"type": "string", "enum": []string{"repo", "stream", "user"}, "description": "repo (default): facts about the repo; stream: decisions for this goal; user: the user's preferences"},
			"repo":  str("Repo name, if your task touches several.")}, "text")},
	{"link", "Attach a link to your task: a ticket key, a PR or issue URL. Use it when you create a PR or ticket for your task.",
		obj(map[string]any{"ref": str("Ticket key or URL."), "label": str("Optional label, e.g. 'PR'.")}, "ref")},
}

var chiefTools = []mcpTool{
	{"board", "The whole board: streams, tasks with status and notes, workers with live state " +
		"(working, idle, needs = waiting on a permission prompt only the user can answer, stopped).", obj(map[string]any{})},
	{"request_create", "Record a piece of incoming work (an ask from the user, a ticket, a message) before turning it into tasks. " +
		"One request can become tasks in several streams; pass its id to task_create so the work stays traceable.",
		obj(map[string]any{"title": str("Short title of the ask."), "text": str("The ask in full, as received."),
			"source": str(`Where it came from: "user", "jira", "slack", ...`), "links": strList("Ticket keys or URLs, if any.")}, "title")},
	{"stream_create", "Create a stream: a goal or initiative. It can span several repos, and a repo can host several streams. " +
		"One-off asks go in a stream without repos (e.g. 'one-offs').",
		obj(map[string]any{"name": str("Short name, e.g. 'auth v2'."), "repos": strList("Repo folders (absolute, ~ allowed) or known repo ids/names. Empty for one-offs."),
			"goal":     str("What done looks like for the stream."),
			"priority": map[string]any{"type": "integer", "enum": []int{1, 2, 3}, "description": "1 high .. 3 low"},
			"links":    strList("Ticket/epic keys or URLs, if any.")},
			"name")},
	{"task_create", "Add a task to a stream. The brief is all a worker gets: goal, context, constraints, how to verify.",
		obj(map[string]any{"stream": str("Stream id from board()."), "title": str("Short imperative title."),
			"brief":   str("Self-contained instructions for the worker."),
			"repos":   strList("Repos this task touches, if not the stream's (folders or repo ids). A worker gets all of them."),
			"request": str("Request id (from request_create) this task comes from."),
			"links":   strList("Ticket keys or URLs for this task.")}, "stream", "title", "brief")},
	{"learn", "Keep a lesson. scope: user | role:worker | role:pm | role:chief | repo:<name> | stream:<id>.",
		obj(map[string]any{"scope": str("Where it applies."), "text": str("The lesson, one or two plain sentences."), "why": str("Evidence: what happened.")}, "scope", "text")},
	{"lessons_list", "List lessons in a scope (or all scopes if empty), with ids.", obj(map[string]any{"scope": str("Scope, or empty for all.")})},
	{"lesson_update", "Rewrite a lesson (e.g. to merge two into one).", obj(map[string]any{"id": str("Lesson id."), "text": str("New text.")}, "id", "text")},
	{"lesson_delete", "Delete a lesson that is wrong, outdated or merged into another.", obj(map[string]any{"id": str("Lesson id.")}, "id")},
	{"link", "Attach a link (ticket key, issue/PR URL, thread) to a task, stream or request, e.g. after a ticket is created.",
		obj(map[string]any{"target": str("Task, stream or request id."), "ref": str("Ticket key or URL."), "label": str("Optional label.")}, "target", "ref")},
	{"task_update", "Change a task's status and/or note.",
		obj(map[string]any{"task": str("Task id, e.g. t3."),
			"status": map[string]any{"type": "string", "enum": taskStatuses}, "note": str("Short note.")}, "task")},
	{"worker_start", "Start a worker agent on a task. It starts working on the brief right away, in the stream's dir.",
		obj(map[string]any{"task": str("Task id.")}, "task")},
	{"worker_send", "Send instructions or an answer to a worker. Typed into its session when it is idle.",
		obj(map[string]any{"worker": str("Worker name, e.g. w-1a2b."), "text": str("The message.")}, "worker", "text")},
	{"worker_peek", "Read what is on a worker's screen right now, with its live state.",
		obj(map[string]any{"worker": str("Worker name."),
			"lines": map[string]any{"type": "integer", "description": "Last N lines (default 40)."}}, "worker")},
	{"worker_stop", "Stop a worker's session (it can be resumed later from the board).",
		obj(map[string]any{"worker": str("Worker name.")}, "worker")},
	{"rename", "Rename a worker (also renames its Claude session, so the user finds it in claude --resume), a task or a stream.",
		obj(map[string]any{"target": str("Worker name, task id or stream id."), "name": str("New name: short, descriptive.")}, "target", "name")},
	{"archive", "Archive a finished task or stream (hides it from the board, keeps its history), or restore it. Finished tasks archive themselves after a day.",
		obj(map[string]any{"target": str("Task or stream id."), "restore": map[string]any{"type": "boolean", "description": "true to restore"}}, "target")},
	{"pm_start", "Start a PM (project manager) for one or more related streams. It plans tasks, runs workers, reviews their work, and reports to you. " +
		"Start one when a stream has 2+ open tasks or spans 2+ repos. Not for one-offs.",
		obj(map[string]any{"streams": strList("Stream ids it owns (related streams can share one PM).")}, "streams")},
	{"pm_assign", "Give an existing PM one more related stream (same repos or domain, and its open work is small, about 6 tasks or fewer).",
		obj(map[string]any{"pm": str("PM name, e.g. pm-1a2b."), "stream": str("Stream id.")}, "pm", "stream")},
	{"ask_user", "Put a question in the user's inbox, for decisions that are theirs. The answer arrives as a message.",
		obj(map[string]any{"question": str("The question, with the options and your recommendation.")}, "question")},
	{"message", "Message the user or any agent.",
		obj(map[string]any{"to": str(`"user" or an agent name like w-1a2b`), "text": str("The message.")}, "to", "text")},
}

func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	agent := fs.String("agent", "", "session id of the agent this server serves")
	role := fs.String("role", "worker", "worker or chief")
	if err := fs.Parse(args); err != nil {
		return err
	}
	r := bufio.NewReaderSize(os.Stdin, 1<<20)
	enc := json.NewEncoder(os.Stdout)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &req) == nil && len(req.ID) > 0 { // notifications have no id
				res, rerr := mcpHandle(*agent, *role, req.Method, req.Params)
				out := map[string]any{"jsonrpc": "2.0", "id": req.ID}
				if rerr != nil {
					out["error"] = map[string]any{"code": -32601, "message": rerr.Error()}
				} else {
					out["result"] = res
				}
				_ = enc.Encode(out)
			}
		}
		if err != nil {
			return nil
		}
	}
}

func mcpHandle(agent, role, method string, params json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cccos", "version": "0.3"},
			"instructions":    "cccos is the user's chief-of-staff cockpit. Use these tools to report on your task and talk to the chief and other agents.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		switch role {
		case "chief":
			return map[string]any{"tools": chiefTools}, nil
		case "pm":
			return map[string]any{"tools": pmTools()}, nil
		}
		return map[string]any{"tools": workerTools}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		args := map[string]string{}
		for k, v := range p.Arguments {
			switch x := v.(type) {
			case string:
				args[k] = x
			case []any: // lists travel as one item per line
				var items []string
				for _, it := range x {
					items = append(items, fmt.Sprint(it))
				}
				args[k] = strings.Join(items, "\n")
			default:
				args[k] = fmt.Sprint(v)
			}
		}
		var text string
		var err error
		switch role {
		case "chief":
			text, err = chiefCall(agent, p.Name, args)
		case "pm":
			text, err = pmCall(agent, p.Name, args)
		default:
			text, err = mcpCall(agent, p.Name, args)
		}
		if err != nil {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "error: " + err.Error()}}, "isError": true}, nil
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}, nil
	}
	return nil, fmt.Errorf("method not found: %s", method)
}

func mcpCall(agent, tool string, a map[string]string) (string, error) {
	const t = 10 * time.Second
	switch tool {
	case "board":
		var v boardView
		if err := callSocket("board", nil, &v, t); err != nil {
			return "", err
		}
		return boardText(v), nil
	case "report":
		var out string
		err := callSocket("agent.report", map[string]string{"agent": agent, "status": a["status"], "summary": a["summary"]}, &out, t)
		return out, err
	case "ask_chief":
		var out string
		err := callSocket("agent.message", map[string]string{"from": agent, "to": "chief", "text": a["question"], "kind": "question"}, &out, t)
		return out, err
	case "message":
		var out string
		err := callSocket("agent.message", map[string]string{"from": agent, "to": a["to"], "text": a["text"]}, &out, t)
		return out, err
	case "link":
		var target string
		if err := callSocket("link", map[string]string{"agent": agent, "ref": a["ref"], "label": a["label"]}, &target, t); err != nil {
			return "", err
		}
		return "linked " + a["ref"] + " to " + target, nil
	case "learn":
		var out string
		err := callSocket("learn", map[string]string{"agent": agent, "scope": a["scope"], "repo": a["repo"], "text": a["text"], "why": a["why"]}, &out, t)
		return out, err
	}
	return "", fmt.Errorf("unknown tool %s", tool)
}

func chiefCall(agent, tool string, a map[string]string) (string, error) {
	const t = 15 * time.Second
	var out string
	switch tool {
	case "board":
		return mcpCall(agent, "board", a)
	case "request_create":
		var r Request
		if err := callSocket("request.add", map[string]any{"title": a["title"], "text": a["text"], "source": a["source"], "links": splitList(a["links"])}, &r, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("request %s recorded", r.ID), nil
	case "stream_create":
		prio, _ := strconv.Atoi(a["priority"])
		repos := splitList(a["repos"])
		if a["dir"] != "" { // older callers
			repos = append([]string{a["dir"]}, repos...)
		}
		var st Stream
		if err := callSocket("stream.add", map[string]any{"name": a["name"], "repos": repos, "goal": a["goal"], "priority": prio, "links": splitList(a["links"])}, &st, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("stream %s created (P%d, repos: %s)", st.ID, st.Priority, strings.Join(st.Repos, ", ")), nil
	case "task_create":
		var tk Task
		if err := callSocket("task.add", map[string]any{"by": agent, "stream": a["stream"], "title": a["title"], "brief": a["brief"],
			"repos": splitList(a["repos"]), "request": a["request"], "links": splitList(a["links"])}, &tk, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("task %s added to %s", tk.ID, tk.Stream), nil
	case "link":
		var target string
		if err := callSocket("link", map[string]string{"target": a["target"], "ref": a["ref"], "label": a["label"]}, &target, t); err != nil {
			return "", err
		}
		return "linked " + a["ref"] + " to " + target, nil
	case "task_update":
		var tk Task
		if err := callSocket("task.set", map[string]any{"by": agent, "id": a["task"], "status": a["status"], "note": a["note"]}, &tk, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("task %s is %s", tk.ID, tk.Status), nil
	case "worker_start":
		var r startResult
		if err := callSocket("worker.start", map[string]any{"by": agent, "task": a["task"]}, &r, t); err != nil {
			return "", err
		}
		if r.Queued != "" {
			return fmt.Sprintf("queued: %s is used in place by another worker; this worker starts by itself when it is free", r.Queued), nil
		}
		where := "in place"
		if r.Branch != "" {
			where = "worktree, branch " + r.Branch
		}
		return fmt.Sprintf("worker %s started on %s (%s)", r.Name, r.Task, where), nil
	case "worker_send":
		err := callSocket("agent.message", map[string]string{"from": agent, "to": a["worker"], "text": a["text"]}, &out, t)
		return out, err
	case "worker_peek":
		lines, _ := strconv.Atoi(a["lines"])
		if lines <= 0 {
			lines = 40
		}
		err := callSocket("worker.peek", map[string]any{"worker": a["worker"], "lines": lines}, &out, t)
		return out, err
	case "worker_stop":
		err := callSocket("worker.stop", map[string]string{"by": agent, "worker": a["worker"]}, &out, t)
		return out, err
	case "learn":
		err := callSocket("learn", map[string]string{"agent": agent, "scope": a["scope"], "text": a["text"], "why": a["why"]}, &out, t)
		return out, err
	case "lessons_list":
		err := callSocket("lessons.list", map[string]string{"scope": a["scope"]}, &out, t)
		return out, err
	case "lesson_update":
		err := callSocket("lesson.update", map[string]string{"id": a["id"], "text": a["text"]}, &out, t)
		return out, err
	case "lesson_delete":
		err := callSocket("lesson.delete", map[string]string{"id": a["id"]}, &out, t)
		return out, err
	case "rename":
		err := callSocket("rename", map[string]string{"target": a["target"], "name": a["name"]}, &out, t)
		return out, err
	case "archive":
		err := callSocket("archive", map[string]any{"by": agent, "target": a["target"], "restore": a["restore"] == "true"}, &out, t)
		return out, err
	case "pm_start":
		err := callSocket("pm.start", map[string]any{"streams": splitList(a["streams"])}, &out, t)
		return out, err
	case "pm_assign":
		err := callSocket("pm.assign", map[string]string{"pm": a["pm"], "stream": a["stream"]}, &out, t)
		return out, err
	case "ask_user":
		err := callSocket("agent.message", map[string]string{"from": agent, "to": "user", "text": a["question"], "kind": "question"}, &out, t)
		return out, err
	case "message":
		err := callSocket("agent.message", map[string]string{"from": agent, "to": a["to"], "text": a["text"]}, &out, t)
		return out, err
	}
	return "", fmt.Errorf("unknown tool %s", tool)
}

// mcpConfig is the --mcp-config JSON for one agent.
func mcpConfig(cccos, agentID, role string) string {
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"cccos": map[string]any{"type": "stdio", "command": cccos, "args": []string{"mcp", "-agent", agentID, "-role", role}},
	}})
	return string(b)
}

// pmTools are the chief's tools a PM needs, plus review and escalation.
func pmTools() []mcpTool {
	keep := map[string]bool{"board": true, "task_create": true, "task_update": true, "worker_start": true,
		"worker_send": true, "worker_peek": true, "worker_stop": true, "link": true, "learn": true, "message": true, "archive": true}
	var out []mcpTool
	for _, t := range chiefTools {
		if keep[t.Name] {
			out = append(out, t)
		}
	}
	return append(out,
		mcpTool{"review", "Your verdict on a task in review: approve (it becomes done; its branch is ready for the user to merge) or changes (your note goes back to the worker).",
			obj(map[string]any{"task": str("Task id."), "verdict": map[string]any{"type": "string", "enum": []string{"approve", "changes"}},
				"note": str("What you checked, or what must change.")}, "task", "verdict", "note")},
		mcpTool{"report_up", "Tell the chief what happened in your streams: done, blocked, decisions needed, branches ready to merge. Short.",
			obj(map[string]any{"text": str("The summary.")}, "text")},
		mcpTool{"ask_chief", "Ask the chief for a decision that isn't yours; the chief may ask the user. The answer arrives as a message.",
			obj(map[string]any{"question": str("The question, with options and your recommendation.")}, "question")},
	)
}

func pmCall(agent, tool string, a map[string]string) (string, error) {
	const t = 15 * time.Second
	var out string
	switch tool {
	case "review":
		err := callSocket("task.review", map[string]string{"by": agent, "task": a["task"], "verdict": a["verdict"], "note": a["note"]}, &out, t)
		return out, err
	case "report_up":
		err := callSocket("agent.message", map[string]string{"from": agent, "to": "chief", "text": a["text"], "kind": "report"}, &out, t)
		return out, err
	case "ask_chief":
		err := callSocket("agent.message", map[string]string{"from": agent, "to": "chief", "text": a["question"], "kind": "question"}, &out, t)
		return out, err
	}
	return chiefCall(agent, tool, a) // shared tools; the cockpit checks the stream is the PM's
}
