package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

const usage = `cccos — Claude Code Chief of Staff

  cccos [-no-chief] [-no-mouse]         open the cockpit, with the chief on the right
                                        (-no-mouse: plain text selection, no wheel)
  cccos board                           print the board
  cccos stream add <name> [-dir D] [-goal G] [-p 1|2|3]
  cccos task add <stream> <title> [-brief B]
  cccos task set <task> <status> [-note N]
                                        status: todo|doing|blocked|done|dropped
  cccos worker start <task>             start a worker in the running cockpit
  cccos msg <to> <text> [-from F]       message an agent (chief, w-1a2b, user)
  cccos adopt <session id> [task]       make a past session a worker (no task = new)
  cccos rename <target> <name>          worker, task, stream or session; synced to Claude
  cccos export [-o file] [-days N]      board and journal as markdown
  cccos sessions                        list all Claude sessions

State lives in ~/.cccos (override with CCCOS_HOME).`

func main() {
	if len(os.Args) < 2 || strings.HasPrefix(os.Args[1], "-no-") {
		for _, a := range os.Args[1:] {
			switch a {
			case "-no-chief":
				noChief = true
			case "-no-mouse":
				noMouse = true
			default:
				fmt.Fprintf(os.Stderr, "cccos: unknown flag %s\n\n%s\n", a, usage)
				os.Exit(2)
			}
		}
		runTUI()
		return
	}
	var err error
	switch os.Args[1] {
	case "board":
		err = cmdBoard()
	case "stream":
		err = cmdStream(os.Args[2:])
	case "task":
		err = cmdTask(os.Args[2:])
	case "worker":
		err = cmdWorker(os.Args[2:])
	case "hook":
		err = cmdHook()
	case "mcp":
		err = cmdMCP(os.Args[2:])
	case "msg":
		err = cmdMsg(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "adopt":
		err = cmdAdopt(os.Args[2:])
	case "rename":
		err = cmdRename(os.Args[2:])
	case "sessions", "list", "-list":
		err = cmdSessions()
	case "help", "-h", "--help":
		fmt.Println(usage)
	default:
		err = fmt.Errorf("unknown command %q\n\n%s", os.Args[1], usage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cccos:", err)
		os.Exit(1)
	}
}

// noChief skips starting the chief agent.
var noChief bool

func runTUI() {
	st, err := OpenStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cccos:", err)
		os.Exit(1)
	}
	ln, err := listen()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cccos:", err)
		os.Exit(1)
	}
	defer func() { ln.Close(); os.Remove(socketPath()) }()

	opts := []tea.ProgramOption{tea.WithAltScreen()}
	if !noMouse {
		opts = append(opts, tea.WithMouseCellMotion())
	}
	prog = tea.NewProgram(newModel(st), opts...)
	res, err := prog.Run()
	if m, ok := res.(model); ok {
		running := map[string]bool{}
		for id, p := range m.panes {
			running[id] = true
			p.close()
		}
		st.SetResume(running) // resumed on next launch
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cccos:", err)
		os.Exit(1)
	}
}

// parse splits args into positionals and flags, so flags may come anywhere
// ("cccos task add web 'fix x' -brief y").
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos, nil
}

func cmdStream(args []string) error {
	if len(args) == 0 || args[0] != "add" {
		return fmt.Errorf("usage: cccos stream add <name> [-dir D] [-goal G] [-p 1|2|3]")
	}
	fs := flag.NewFlagSet("stream add", flag.ContinueOnError)
	cwd, _ := os.Getwd()
	dir := fs.String("dir", cwd, "project dir for the stream's workers")
	goal := fs.String("goal", "", "what this stream should achieve")
	prio := fs.Int("p", 2, "priority 1 (high) .. 3 (low)")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("stream name required")
	}
	d, err := absDir(*dir)
	if err != nil {
		return err
	}
	var st Stream
	if err := call("stream.add", map[string]any{"name": strings.Join(pos, " "), "dir": d, "goal": *goal, "priority": *prio}, &st); err != nil {
		return err
	}
	fmt.Printf("stream %s created (%s)\n", st.ID, st.Dir)
	return nil
}

func cmdTask(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cccos task add|set ...")
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("task add", flag.ContinueOnError)
		brief := fs.String("brief", "", "what the worker should do, in detail")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 2 {
			return fmt.Errorf("usage: cccos task add <stream> <title> [-brief B]")
		}
		var t Task
		if err := call("task.add", map[string]any{"stream": pos[0], "title": strings.Join(pos[1:], " "), "brief": *brief}, &t); err != nil {
			return err
		}
		fmt.Printf("task %s added to %s\n", t.ID, t.Stream)
	case "set":
		fs := flag.NewFlagSet("task set", flag.ContinueOnError)
		note := fs.String("note", "", "short progress note or result")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 1 {
			return fmt.Errorf("usage: cccos task set <task> <status> [-note N]")
		}
		status := ""
		if len(pos) > 1 {
			status = pos[1]
		}
		var t Task
		if err := call("task.set", map[string]any{"id": pos[0], "status": status, "note": *note}, &t); err != nil {
			return err
		}
		fmt.Printf("task %s is %s\n", t.ID, t.Status)
	default:
		return fmt.Errorf("unknown task command %q", args[0])
	}
	return nil
}

func cmdWorker(args []string) error {
	if len(args) < 2 || args[0] != "start" {
		return fmt.Errorf("usage: cccos worker start <task>")
	}
	var a Agent
	if err := call("worker.start", map[string]any{"task": args[1]}, &a); err != nil {
		return err
	}
	fmt.Printf("worker %s started on %s (session %s)\n", a.Label(), a.Task, a.ID)
	return nil
}

func cmdBoard() error {
	var v boardView
	if err := call("board", nil, &v); err != nil {
		return err
	}
	fmt.Print(boardText(v))
	return nil
}

func boardText(v boardView) string {
	if len(v.Streams) == 0 {
		return "empty board\n"
	}
	var b strings.Builder
	agents := map[string]*boardAgent{}
	for _, a := range v.Agents {
		agents[a.ID] = a
	}
	for _, a := range v.Agents {
		if a.Role == "chief" {
			fmt.Fprintf(&b, "chief  %s\n", runState(a))
		}
	}
	for _, st := range v.Streams {
		goal := ""
		if st.Goal != "" {
			goal = " — " + st.Goal
		}
		name := st.ID
		if slug(st.Name) != st.ID {
			name += " (" + st.Name + ")"
		}
		fmt.Fprintf(&b, "%s P%d%s  [%s]\n", name, st.Priority, goal, st.Dir)
		for _, t := range v.Tasks {
			if t.Stream != st.ID {
				continue
			}
			note := ""
			if t.Note != "" {
				note = "  · " + t.Note
			}
			fmt.Fprintf(&b, "  %-4s %-8s %s%s\n", t.ID, t.Status, t.Title, note)
			for _, id := range t.Agents {
				if a := agents[id]; a != nil {
					fmt.Fprintf(&b, "         %s %s\n", a.Name, runState(a))
				}
			}
		}
	}
	return b.String()
}

func runState(a *boardAgent) string {
	if a.State != "" {
		return a.State
	}
	if a.Running {
		return "running"
	}
	return "stopped"
}

func cmdMsg(args []string) error {
	fs := flag.NewFlagSet("msg", flag.ContinueOnError)
	from := fs.String("from", "user", "sender: user, or your agent name")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return fmt.Errorf("usage: cccos msg <to> <text>")
	}
	var out string
	if err := call("agent.message", map[string]any{"from": *from, "to": pos[0], "text": strings.Join(pos[1:], " ")}, &out); err != nil {
		return err
	}
	fmt.Println(out)
	return nil
}

func cmdSessions() error {
	ss, err := ScanSessions()
	if err != nil {
		return err
	}
	m := model{home: home()}
	for _, s := range ss {
		live := " "
		if s.Live {
			live = "*"
		}
		fmt.Printf("%s %-5s %-36s %-24s %s\n", live, ago(s.Updated()), s.ID,
			runewidth.Truncate(m.shortProject(s), 24, "…"), runewidth.Truncate(s.DisplayTitle(), 70, "…"))
	}
	return nil
}

func cmdAdopt(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: cccos adopt <session id> [task]   (no task = create one from the session)")
	}
	task := ""
	if len(args) == 2 {
		task = args[1]
	}
	var a Agent
	if err := call("agent.adopt", map[string]string{"session": args[0], "task": task}, &a); err != nil {
		return err
	}
	fmt.Printf("session %s is now worker %s on %s\n", a.ID, a.Label(), a.Task)
	return nil
}
