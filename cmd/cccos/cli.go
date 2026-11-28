package main

import (
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

const usage = `cccos — Claude Code Chief of Staff

  cccos [-no-chief] [-no-mouse]         open the cockpit, with the chief on the right
                                        (-no-mouse: plain text selection, no wheel)
  cccos board                           print the board
  cccos request add <title> [-text T] [-source S] [-link REF]
                                        record incoming work (an ask, a ticket)
  cccos stream add <name> [-repo DIR]... [-goal G] [-p 1|2|3]
                                        a goal; may span repos (-none: no repo)
  cccos task add <stream> <title> [-brief B] [-repo R]... [-request r1]
  cccos task set <task> <status> [-note N]
                                        status: todo|doing|blocked|done|dropped
  cccos link <task|stream|request> <ref> [label]
                                        attach a ticket key or URL
  cccos worker start <task>             start a worker in the running cockpit
  cccos merge <task>                    commit a worker's worktree, merge its branch
  cccos msg <to> <text> [-from F]       message an agent (chief, w-1a2b, user)
  cccos adopt <session id> [task]       make a past session a worker (no task = new)
  cccos rename <target> <name>          worker, task, stream or session; synced to Claude
  cccos learn <scope> <text> [-why W]  keep a lesson: user, repo:<name>, stream:<id>, role:<name>
  cccos lessons [scope]                 list lessons (ids, source, date)
  cccos learn-history [-dry-run] [-all] [-apply F]  learn from past sessions
  cccos export [-o file] [-days N]      board and journal as markdown
  cccos sessions                        list all Claude sessions
  cccos version                         print the version

State lives in ~/.cccos (override with CCCOS_HOME).`

// version is set at release time (-ldflags "-X main.version=v1.2.3").
var version = "dev"

func main() {
	if len(os.Args) < 2 || strings.HasPrefix(os.Args[1], "-no-") {
		for _, a := range os.Args[1:] {
			switch a {
			case "-no-chief":
				noChief = true
			case "-no-mouse":
				noMouse = true
			case "-no-history":
				noHistory = true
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
	case "request":
		err = cmdRequest(os.Args[2:])
	case "learn":
		err = cmdLearn(os.Args[2:])
	case "merge":
		err = cmdMerge(os.Args[2:])
	case "learn-history":
		err = cmdLearnHistory(os.Args[2:])
	case "lessons":
		err = cmdLessons(os.Args[2:])
	case "link":
		err = cmdLink(os.Args[2:])
	case "sessions", "list", "-list":
		err = cmdSessions()
	case "version", "-v", "--version":
		fmt.Println("cccos", currentVersion())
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

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// absRefs turns folder-looking refs into absolute paths; ids stay as they are.
func absRefs(refs []string) ([]string, error) {
	var out []string
	for _, r := range refs {
		if strings.HasPrefix(r, "/") || strings.HasPrefix(r, "~") || strings.HasPrefix(r, ".") {
			d, err := absDir(r)
			if err != nil {
				return nil, err
			}
			r = d
		}
		out = append(out, r)
	}
	return out, nil
}

func cmdStream(args []string) error {
	if len(args) == 0 || args[0] != "add" {
		return fmt.Errorf("usage: cccos stream add <name> [-repo DIR]... [-goal G] [-p 1|2|3] [-link REF]... [-none]")
	}
	fs := flag.NewFlagSet("stream add", flag.ContinueOnError)
	var repos, links multi
	fs.Var(&repos, "repo", "repo folder or id (repeatable); default: current folder")
	dir := fs.String("dir", "", "same as -repo (older name)")
	none := fs.Bool("none", false, "no repo (e.g. a stream for one-off asks)")
	goal := fs.String("goal", "", "what this stream should achieve")
	prio := fs.Int("p", 2, "priority 1 (high) .. 3 (low)")
	fs.Var(&links, "link", "ticket key or URL (repeatable)")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("stream name required")
	}
	if *dir != "" {
		repos = append(multi{*dir}, repos...)
	}
	if len(repos) == 0 && !*none {
		cwd, _ := os.Getwd()
		repos = multi{cwd}
	}
	rs, err := absRefs(repos)
	if err != nil {
		return err
	}
	var st Stream
	if err := call("stream.add", map[string]any{"name": strings.Join(pos, " "), "repos": rs, "goal": *goal, "priority": *prio, "links": []string(links)}, &st); err != nil {
		return err
	}
	where := "no repo"
	if len(st.Repos) > 0 {
		where = "repos: " + strings.Join(st.Repos, ", ")
	}
	fmt.Printf("stream %s created (%s)\n", st.ID, where)
	return nil
}

func cmdRequest(args []string) error {
	if len(args) == 0 || args[0] != "add" {
		return fmt.Errorf("usage: cccos request add <title> [-text T] [-source S] [-link REF]...")
	}
	fs := flag.NewFlagSet("request add", flag.ContinueOnError)
	text := fs.String("text", "", "the ask in full")
	source := fs.String("source", "user", "where it came from")
	var links multi
	fs.Var(&links, "link", "ticket key or URL (repeatable)")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("request title required")
	}
	var r Request
	if err := call("request.add", map[string]any{"title": strings.Join(pos, " "), "text": *text, "source": *source, "links": []string(links)}, &r); err != nil {
		return err
	}
	fmt.Printf("request %s recorded\n", r.ID)
	return nil
}

func cmdLink(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: cccos link <task|stream|request> <ticket key or URL> [label]")
	}
	var target string
	if err := call("link", map[string]string{"target": args[0], "ref": args[1], "label": strings.Join(args[2:], " ")}, &target); err != nil {
		return err
	}
	fmt.Printf("linked %s to %s\n", args[1], target)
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
		request := fs.String("request", "", "request id this task comes from")
		var repos, links multi
		fs.Var(&repos, "repo", "repo folder or id this task touches (repeatable); default: the stream's")
		fs.Var(&links, "link", "ticket key or URL (repeatable)")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 2 {
			return fmt.Errorf("usage: cccos task add <stream> <title> [-brief B] [-repo R]... [-request r1] [-link REF]...")
		}
		rs, err := absRefs(repos)
		if err != nil {
			return err
		}
		var t Task
		if err := call("task.add", map[string]any{"stream": pos[0], "title": strings.Join(pos[1:], " "), "brief": *brief,
			"repos": rs, "request": *request, "links": []string(links)}, &t); err != nil {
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
	var r startResult
	if err := call("worker.start", map[string]any{"task": args[1]}, &r); err != nil {
		return err
	}
	if r.Queued != "" {
		fmt.Printf("queued: waiting for %s (used in place by another worker); it starts by itself\n", r.Queued)
		return nil
	}
	fmt.Printf("worker %s started on %s (session %s)\n", r.Name, r.Task, r.ID)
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
	repoName := map[string]string{}
	for _, r := range v.Repos {
		repoName[r.ID] = r.Name
	}
	names := func(ids []string) string {
		var n []string
		for _, id := range ids {
			n = append(n, repoName[id])
		}
		return strings.Join(n, ", ")
	}
	for _, a := range v.Agents {
		if a.Role == "chief" {
			fmt.Fprintf(&b, "chief  %s\n", runState(a))
		}
	}
	archived := 0
	for _, t := range v.Tasks {
		if t.Archived {
			archived++
		}
	}
	for _, st := range v.Streams {
		if st.Archived {
			continue
		}
		goal := ""
		if st.Goal != "" {
			goal = " — " + st.Goal
		}
		name := st.ID
		if slug(st.Name) != st.ID {
			name += " (" + st.Name + ")"
		}
		where := "no repo"
		if len(st.Repos) > 0 {
			where = "repos: " + names(st.Repos)
		}
		if st.PM != "" {
			if pm := agents[st.PM]; pm != nil {
				where += "; pm: " + pm.Name + " " + runState(pm)
			}
		}
		fmt.Fprintf(&b, "%s P%d%s  [%s]", name, st.Priority, goal, where)
		if len(st.Links) > 0 {
			fmt.Fprintf(&b, "  links: %s", linksText(st.Links))
		}
		b.WriteString("\n")
		for _, t := range v.Tasks {
			if t.Stream != st.ID || t.Archived {
				continue
			}
			var extra []string
			if len(t.Repos) > 0 {
				extra = append(extra, "repos: "+names(t.Repos))
			}
			if t.Request != "" {
				extra = append(extra, "from "+t.Request)
			}
			if len(t.Links) > 0 {
				extra = append(extra, "links: "+linksText(t.Links))
			}
			if r := v.Waiting[t.ID]; r != "" {
				extra = append(extra, "waiting for "+r)
			}
			ex := ""
			if len(extra) > 0 {
				ex = "  [" + strings.Join(extra, "; ") + "]"
			}
			note := ""
			if t.Note != "" {
				note = "  · " + t.Note
			}
			fmt.Fprintf(&b, "  %-4s %-8s %s%s%s\n", t.ID, t.Status, t.Title, ex, note)
			for _, id := range t.Agents {
				if a := agents[id]; a != nil {
					where := "in place"
					if a.Branch != "" {
						where = "branch " + a.Branch
					} else if a.Repo == "" {
						where = "scratch"
					}
					fmt.Fprintf(&b, "         %s %s (%s)\n", a.Name, runState(a), where)
				}
			}
		}
	}
	// repos with more than one running worker: their branches will need merging
	active := map[string][]string{}
	open := map[string]bool{}
	for _, t := range v.Tasks {
		open[t.ID] = t.Status != "done" && t.Status != "dropped"
	}
	for _, a := range v.Agents {
		if a.Running && a.Repo != "" && open[a.Task] {
			active[a.Repo] = append(active[a.Repo], a.Name)
		}
	}
	for _, r := range v.Repos {
		if ws := active[r.ID]; len(ws) > 1 {
			fmt.Fprintf(&b, "! %s has %d active workers: %s\n", r.Name, len(ws), strings.Join(ws, ", "))
		}
	}
	if archived > 0 {
		fmt.Fprintf(&b, "(%d finished tasks archived and not shown)\n", archived)
	}
	if len(v.Requests) > 0 {
		b.WriteString("requests:\n")
		for _, r := range v.Requests {
			var tasks []string
			for _, t := range v.Tasks {
				if t.Request == r.ID {
					tasks = append(tasks, t.ID+" "+t.Status)
				}
			}
			links := ""
			if len(r.Links) > 0 {
				links = "  links: " + linksText(r.Links)
			}
			fmt.Fprintf(&b, "  %-4s %s  -> %s%s\n", r.ID, r.Title, strings.Join(tasks, ", "), links)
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

func cmdMerge(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: cccos merge <task>   (commits the worker's worktree and merges its branch)")
	}
	var out string
	if err := call("task.merge", map[string]string{"task": args[0]}, &out); err != nil {
		return err
	}
	fmt.Println(out)
	return nil
}

// currentVersion is the release stamp, or the module version Go recorded
// for go install builds.
func currentVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return version
}
