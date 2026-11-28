package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

// One JSON line per request and per response over a unix socket.
type rpcReq struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// rpcCtx is what a handler can touch. m is nil when cccos (the TUI) is not
// running and the CLI edits the store directly.
type rpcCtx struct {
	store *Store
	m     *model
}

type handler func(c *rpcCtx, p json.RawMessage) (any, error)

var errNeedTUI = errors.New("cccos is not running: start `cccos` first")

func socketPath() string { return filepath.Join(cosHome(), "cccos.sock") }

// legacySocket is where cockpits from before the rename listen.
func legacySocket() string { return filepath.Join(cosHome(), "cos.sock") }

var handlers = map[string]handler{
	"board": func(c *rpcCtx, _ json.RawMessage) (any, error) {
		return c.board(), nil
	},
	"stream.add": func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct {
			Name, Dir, Goal string
			Repos, Links    []string
			Priority        int
		}
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		repos := a.Repos
		if a.Dir != "" {
			repos = append([]string{a.Dir}, repos...)
		}
		return c.store.AddStreamRepos(a.Name, repos, a.Goal, a.Priority, toLinks(a.Links))
	},
	"task.add": func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct {
			Stream, Title, Brief, Request, By string
			Repos, Links                      []string
		}
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m != nil {
			if err := c.m.pmGuard(a.By, a.Stream); err != nil {
				return nil, err
			}
		}
		return c.store.AddTaskFull(a.Stream, a.Title, a.Brief, a.Repos, a.Request, toLinks(a.Links))
	},
	"request.add": func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct {
			Title, Text, Source string
			Links               []string
		}
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		return c.store.AddRequest(a.Title, a.Text, a.Source, toLinks(a.Links))
	},
	"link": func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Target, Ref, Label, Agent string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if a.Target == "" && a.Agent != "" { // a worker linking its own task
			if ag := c.store.Agent(a.Agent); ag != nil {
				a.Target = ag.Task
			}
		}
		return c.store.LinkTo(a.Target, a.Ref, a.Label)
	},
	"task.set": func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ ID, Status, Note, By string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if t := c.store.Task(a.ID); t != nil && c.m != nil {
			if err := c.m.pmGuard(a.By, t.Stream); err != nil {
				return nil, err
			}
		}
		t, err := c.store.SetTask(a.ID, a.Status, a.Note)
		if err == nil && c.m != nil {
			c.m.maybeRetro(t.ID)
		}
		return t, err
	},
	"delete": func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Kind, ID string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		return nil, c.store.Delete(a.Kind, a.ID)
	},
	"worker.start": func(c *rpcCtx, p json.RawMessage) (any, error) {
		var a struct{ Task, By string }
		if err := json.Unmarshal(p, &a); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		if t := c.store.Task(a.Task); t != nil {
			if err := c.m.pmGuard(a.By, t.Stream); err != nil {
				return nil, err
			}
		}
		ag, err := c.m.startWorker(a.Task, false)
		var q errQueued
		if errors.As(err, &q) {
			return startResult{Queued: q.repo}, nil
		}
		if err != nil {
			return nil, err
		}
		return startResult{Agent: ag, Name: ag.Label()}, nil
	},
}

// startResult is a started worker, or the folder it is queued for.
type startResult struct {
	*Agent
	Name   string `json:"name,omitempty"`
	Queued string `json:"queued,omitempty"`
}

type boardAgent struct {
	*Agent
	Name    string `json:"name"`
	Running bool   `json:"running"`
	State   string `json:"state,omitempty"`
}

type boardView struct {
	Repos    []*Repo           `json:"repos"`
	Requests []*Request        `json:"requests,omitempty"`
	Streams  []*Stream         `json:"streams"`
	Tasks    []*Task           `json:"tasks"`
	Agents   []*boardAgent     `json:"agents"`
	Waiting  map[string]string `json:"waiting,omitempty"` // task id -> repo it waits for
}

func (c *rpcCtx) board() boardView {
	v := boardView{Repos: c.store.Repos, Requests: c.store.Requests, Streams: c.store.Streams, Tasks: c.store.Tasks,
		Waiting: map[string]string{}}
	if c.m != nil {
		for _, w := range c.m.waiting {
			v.Waiting[w.task] = w.repo
		}
	}
	for _, a := range c.store.Agents {
		ba := &boardAgent{Agent: a, Name: a.Label()}
		if c.m != nil {
			_, ba.Running = c.m.panes[a.ID]
			if ba.Running {
				ba.State = c.m.stateOf(a.ID).State
			}
		}
		v.Agents = append(v.Agents, ba)
	}
	return v
}

// ---------- server (inside the TUI) ----------

type rpcMsg struct {
	req   rpcReq
	reply chan rpcResp
}

func handle(c *rpcCtx, req rpcReq) rpcResp {
	h, ok := handlers[req.Method]
	if !ok {
		return rpcResp{Error: "unknown method " + req.Method}
	}
	res, err := h(c, req.Params)
	if err != nil {
		return rpcResp{Error: err.Error()}
	}
	b, _ := json.Marshal(res)
	return rpcResp{Result: b}
}

// listen starts the socket server. Requests are handed to the bubbletea
// loop so they run on the same goroutine as the UI.
func listen() (net.Listener, error) {
	p := socketPath()
	for _, sp := range []string{p, legacySocket()} {
		if c, err := net.DialTimeout("unix", sp, 300*time.Millisecond); err == nil {
			c.Close()
			return nil, fmt.Errorf("cccos is already running (%s)", sp)
		}
	}
	_ = os.Remove(p)
	ln, err := net.Listen("unix", p)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveConn(conn)
		}
	}()
	return ln, nil
}

func serveConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	enc := json.NewEncoder(conn)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var req rpcReq
			var resp rpcResp
			if json.Unmarshal(line, &req) != nil {
				resp = rpcResp{Error: "bad request"}
			} else {
				ch := make(chan rpcResp, 1)
				prog.Send(rpcMsg{req, ch})
				resp = <-ch
			}
			if enc.Encode(resp) != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// ---------- client ----------

// call runs a method on the running cccos, or directly on the store when
// cccos is not running.
func call(method string, params any, out any) error {
	pb, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req := rpcReq{Method: method, Params: pb}
	resp, err := roundTrip(req, 30*time.Second)
	if err == errNoSocket {
		st, err := OpenStore()
		if err != nil {
			return err
		}
		resp = handle(&rpcCtx{store: st}, req)
	} else if err != nil {
		return err
	}
	return decodeResp(resp, out)
}

// callSocket is call without the offline fallback, with a deadline.
func callSocket(method string, params any, out any, timeout time.Duration) error {
	pb, err := json.Marshal(params)
	if err != nil {
		return err
	}
	resp, err := roundTrip(rpcReq{Method: method, Params: pb}, timeout)
	if err != nil {
		return err
	}
	return decodeResp(resp, out)
}

var errNoSocket = errors.New("cccos is not running")

func roundTrip(req rpcReq, timeout time.Duration) (rpcResp, error) {
	var resp rpcResp
	conn, err := net.DialTimeout("unix", socketPath(), time.Second)
	if err != nil {
		// an older cockpit (before the rename) may be the one running
		if conn, err = net.DialTimeout("unix", legacySocket(), time.Second); err != nil {
			return resp, errNoSocket
		}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return resp, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return resp, fmt.Errorf("no reply from cccos: %w", err)
	}
	return resp, json.Unmarshal(line, &resp)
}

func decodeResp(resp rpcResp, out any) error {
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}
