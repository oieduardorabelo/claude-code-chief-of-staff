package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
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
}

var chiefTools = []mcpTool{
	{"board", "The whole board: streams, tasks with status and notes, workers with live state " +
		"(working, idle, needs = waiting on a permission prompt only the user can answer, stopped).", obj(map[string]any{})},
	{"stream_create", "Create a stream: an area of work with a goal, in one project dir.",
		obj(map[string]any{"name": str("Short name, e.g. 'web app CI'."), "dir": str("Absolute project dir (~ allowed)."),
			"goal":     str("What done looks like for the stream."),
			"priority": map[string]any{"type": "integer", "enum": []int{1, 2, 3}, "description": "1 high .. 3 low"}},
			"name", "dir")},
	{"task_create", "Add a task to a stream. The brief is all a worker gets: goal, context, constraints, how to verify.",
		obj(map[string]any{"stream": str("Stream id from board()."), "title": str("Short imperative title."),
			"brief": str("Self-contained instructions for the worker.")}, "stream", "title", "brief")},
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
		if role == "chief" {
			return map[string]any{"tools": chiefTools}, nil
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
			if s, ok := v.(string); ok {
				args[k] = s
			} else {
				args[k] = fmt.Sprint(v)
			}
		}
		var text string
		var err error
		if role == "chief" {
			text, err = chiefCall(agent, p.Name, args)
		} else {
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
	}
	return "", fmt.Errorf("unknown tool %s", tool)
}

func chiefCall(agent, tool string, a map[string]string) (string, error) {
	const t = 15 * time.Second
	var out string
	switch tool {
	case "board":
		return mcpCall(agent, "board", a)
	case "stream_create":
		dir, err := absDir(a["dir"])
		if err != nil {
			return "", err
		}
		prio, _ := strconv.Atoi(a["priority"])
		var st Stream
		if err := callSocket("stream.add", map[string]any{"name": a["name"], "dir": dir, "goal": a["goal"], "priority": prio}, &st, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("stream %s created (P%d, %s)", st.ID, st.Priority, st.Dir), nil
	case "task_create":
		var tk Task
		if err := callSocket("task.add", map[string]any{"stream": a["stream"], "title": a["title"], "brief": a["brief"]}, &tk, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("task %s added to %s", tk.ID, tk.Stream), nil
	case "task_update":
		var tk Task
		if err := callSocket("task.set", map[string]any{"id": a["task"], "status": a["status"], "note": a["note"]}, &tk, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("task %s is %s", tk.ID, tk.Status), nil
	case "worker_start":
		var ag Agent
		if err := callSocket("worker.start", map[string]any{"task": a["task"]}, &ag, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("worker %s started on %s", ag.Label(), ag.Task), nil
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
		err := callSocket("worker.stop", map[string]string{"worker": a["worker"]}, &out, t)
		return out, err
	case "rename":
		err := callSocket("rename", map[string]string{"target": a["target"], "name": a["name"]}, &out, t)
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
