# Claude Code Chief of Staff

A chief of staff for your Claude Code sessions. The command is `cccos`.

`cccos` is a terminal cockpit for running many [Claude Code](https://code.claude.com/docs) sessions at once. The left side is a board of work streams, their tasks, and the agents doing them. The right side shows one live session, and you can type into it. A "chief" agent turns what you ask for into tasks, starts worker agents, answers their questions, and only comes to you for decisions that are yours.

![cccos: the board on the left, the chief on the right, getting a report from a worker](docs/screenshots/01-board.png)

With five Claude tabs open, you keep checking which one is stuck waiting on you. In `cccos`, every agent is a normal interactive `claude` process. You can watch any of them, type to any of them, and resume any of them later with plain `claude --resume`.

## Requirements

- macOS or Linux. On Windows, use WSL (see below): `cccos` needs Unix pseudo-terminals.
- [Claude Code](https://code.claude.com/docs) installed as `claude` on your `PATH`, and logged in
- Go 1.24 or newer, to build

## Install

```sh
go install github.com/oieduardorabelo/claude-code-chief-of-staff/cmd/cccos@latest
```

or from a clone:

```sh
git clone https://github.com/oieduardorabelo/claude-code-chief-of-staff
cd claude-code-chief-of-staff && go install ./cmd/cccos
```

### Windows (WSL)

Run `cccos` inside [WSL](https://learn.microsoft.com/windows/wsl/install), where it is a normal Linux program:

1. Install Claude Code inside your WSL distro and log in there. `cccos` starts the `claude` it finds in WSL, not a Windows one.
2. Install Go in WSL, then `go install` as below.
3. Run `cccos` in Windows Terminal. Mouse, scrolling and colors work there.

Keep your projects in the WSL file system (for example `~/code`), not under `/mnt/c`: file access from WSL is faster there. Copying a session id with `y` uses `clip.exe`, so it lands in the Windows clipboard.

## Quick start

```sh
cccos
```

1. The chief starts on the right. The first time, Claude asks whether you trust `~/.cccos/chief`. Answer yes in the pane.
2. Press `c` (or `tab`) to focus the chief, and say what you want, for example:
   *"In ~/code/web, add a GitHub Actions CI and fix the flaky orders test."*
3. The chief creates a stream and tasks, and starts a worker for each task. Watch them on the board.
4. When something needs you, like a permission prompt or a question the chief can't answer, the inbox tab shows `3 inbox ◆1`. Press `3`, pick the item, and press `enter` to jump to that session.
5. Ask the chief "brief me" at any time.

The chief is optional. Run `cccos -no-chief` and create streams, tasks and workers yourself from the board.

## Screenshots

The inbox only lists what needs you. Here the chief asks a question before it starts the last task:

![the inbox with a question from the chief](docs/screenshots/02-inbox.png)

Open any worker to see its session. This one wrote `refund()` with tests and reported back:

![a worker session open on the right](docs/screenshots/03-worker.png)

The log keeps the whole story: requests, workers starting, reports, restarts and stops.

![the event log](docs/screenshots/04-log.png)

These come from a real run. The chief got two rounds of requests for three small demo projects and did the rest.

## Concepts

| | |
|---|---|
| **stream** | An area of work with a goal and a project directory, priority P1 (high) to P3. |
| **task** | One finishable piece of work in a stream, with a brief a worker can follow alone. |
| **worker** | A Claude session that `cccos` runs in the stream's directory to do one task. It reports back with `cccos` tools. |
| **chief** | A Claude session that plans, delegates and coordinates. It lives in `~/.cccos/chief`, not in your projects. |

Workers report progress, ask questions and message each other through an MCP server that `cccos` gives them. `cccos` types each message into the receiving session once that session is idle. If you have unsent text in its input box, the message waits.

## Views and keys

`1` board · `2` sessions · `3` inbox · `4` log, or click a tab in the header

| key | does |
|---|---|
| `↑↓` `j k` · mouse wheel | move |
| `enter` | open the selected session on the right (starts or resumes it) |
| `tab` / `ctrl+]` · click | focus the right pane / back to the list |
| `\` | hide or show the right pane (sessions keep running) |
| `c` | the chief |
| `n` / `a` / `w` | new stream / add a task / start a worker on the task |
| `space` | change task status |
| `m` | message the selected agent (in the inbox: reply) |
| `r` | rename (also renames the Claude session) |
| `A` (sessions view) | adopt a past Claude session as a worker |
| `x x` / `D D` | stop a worker / delete a task or stream |
| `q` | quit; running workers resume next time you start `cccos` |

In the right pane every key goes to Claude, except `ctrl+]`. The mouse wheel scrolls the session's history. To select text, hold `Shift` while dragging, or run `cccos -no-mouse`. On a MacBook, `fn`+`↑`/`↓` is Page Up/Down.

**Icons.** Agents: `★` chief, `⚙` worker, `◌` starting, `●` working, `○` idle, `◆` needs you, `○ stopped`. Tasks: `·` todo, `◐` doing, `⏸` blocked, `✓` done, `✗` dropped. Inbox: `◆` needs you, `?` question, `⏸` blocked, `✉` message, `✓` done.

## Command line

The same actions are available from a shell. Agents use these too.

```
cccos [-no-chief] [-no-mouse]            open the cockpit
cccos board                              print the board
cccos stream add <name> [-dir D] [-goal G] [-p 1|2|3]
cccos task add <stream> <title> [-brief B]
cccos task set <task> <todo|doing|blocked|done|dropped> [-note N]
cccos worker start <task>                start a worker (cockpit must be running)
cccos msg <to> <text>                    message chief, a worker, or user
cccos adopt <session id> [task]          make a past Claude session a worker
cccos rename <worker|task|stream|session> <name>
cccos export [-o file] [-days N]         board and journal as markdown
cccos sessions                           list all Claude sessions
```

## How it works

`cccos` is one Go binary with several roles:

- `cccos` is the cockpit. It runs each Claude session on its own pseudo-terminal and draws it with the [charmbracelet/x/vt](https://github.com/charmbracelet/x) terminal emulator, so it behaves the same in Ghostty, iTerm2, Terminal.app or anything else.
- `cccos hook` receives [Claude Code hooks](https://code.claude.com/docs/en/hooks) for prompts, tool calls, stops and permission requests, and turns them into live states and inbox items.
- `cccos mcp` is the MCP server each agent gets. Workers have `report`, `ask_chief`, `message`, `board`. The chief also has `stream_create`, `task_create`, `task_update`, `worker_start`, `worker_send`, `worker_peek`, `worker_stop`, `rename` and `ask_user`.
- The CLI and the hooks talk to the running cockpit over a unix socket (`~/.cccos/cccos.sock`).

State lives in `~/.cccos`, or wherever `CCCOS_HOME` points. `state.json` holds the board and `events.jsonl` the journal.

### What cccos changes outside `~/.cccos`

- Sessions that `cccos` starts get extra command-line flags. `--settings` adds the hooks, `--mcp-config` the `cccos` tools, `--append-system-prompt` the agent's role, and `--allowedTools` lets them call the `cccos` tools without asking. `--name` sets the session name. `cccos` doesn't modify your `~/.claude` settings.
- `cccos` keeps session names in sync with Claude, so `claude --resume` shows the same names. For a running session it types `/rename <name>`. For a stopped one it appends to the transcript the same one-line `custom-title` record that `/rename` writes. It never edits or deletes anything else in `~/.claude`.

## Things to know

- The chief never does work itself, and `cccos` enforces it: it starts with no built-in tools (no shell, files, web or subagents) and none of your other MCP servers, only the `cccos` tools. Every ask, even a one-line fix, becomes a task for a worker.
- Agents run with your normal Claude Code permission mode. The chief starts and messages workers on its own. Its prompt tells it to check with you before starting more than three workers, and before pushes, deploys, deletes, spending money or messaging people. That rule lives in the prompt. `cccos` doesn't enforce it, so pick your permission mode with that in mind.
- Every agent uses your Claude usage. An idle agent costs nothing.
- Closing `cccos` stops its agents. Next time you start it, `cccos` resumes the ones that were running.
- `shift+enter` arrives as plain `enter`. For a new line, type `\` then `enter`, or use `alt+enter`.
- Copying to the clipboard from inside a session (OSC 52) doesn't reach your terminal yet.

## Development

```sh
go test ./...
go vet ./...
```

## License

[MIT](LICENSE)
