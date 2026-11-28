# Claude Code Chief of Staff

A chief of staff for your Claude Code sessions. The command is `cccos`.

`cccos` is a terminal cockpit for running many [Claude Code](https://code.claude.com/docs) sessions at once. The left side is a board of work streams, their tasks, and the agents doing them. The right side shows one live session, and you can type into it. A "chief" agent turns what you ask for into tasks, starts worker agents, answers their questions, and only comes to you for decisions that are yours.

![cccos: the board on the left, the chief on the right, getting a report from a worker](docs/screenshots/01-board.png)

With five Claude tabs open, you keep checking which one is stuck waiting on you. In `cccos`, every agent is a normal interactive `claude` process. You can watch any of them, type to any of them, and resume any of them later with plain `claude --resume`.

## Requirements

- macOS or Linux. On Windows, use WSL (see below): `cccos` needs Unix pseudo-terminals.
- [Claude Code](https://code.claude.com/docs) installed as `claude` on your `PATH`, and logged in
- Go 1.24 or newer, only if you build it yourself

## Install

**Prebuilt binary** (macOS and Linux, including WSL), from [Releases](https://github.com/oieduardorabelo/claude-code-chief-of-staff/releases):

```sh
os=$(uname -s | tr A-Z a-z); arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
tag=$(curl -fsSL https://api.github.com/repos/oieduardorabelo/claude-code-chief-of-staff/releases/latest | grep -o '"tag_name": *"[^"]*"' | cut -d'"' -f4)
curl -fsSL "https://github.com/oieduardorabelo/claude-code-chief-of-staff/releases/download/$tag/cccos_${tag}_${os}_${arch}.tar.gz" | tar -xz
sudo mv "cccos_${tag}_${os}_${arch}/cccos" /usr/local/bin/   # or anywhere on your PATH
cccos version
```

Each release has a `checksums.txt` to verify the download.

**With Go** (1.24 or newer):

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
2. Install `cccos` inside WSL with the prebuilt Linux binary or `go install`, as below.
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

Work rarely maps one-to-one onto repos, so `cccos` keeps these separate and links them many-to-many.

| | |
|---|---|
| **request** | Incoming work as it arrived: your ask, a ticket, a message. One request can turn into tasks in several streams, and you can trace what happened to it. |
| **stream** | A goal or initiative, priority P1 (high) to P3. It can span several repos, and one repo can host several streams. One-off asks live in a stream without repos. |
| **task** | One finishable piece of work in a stream, with a brief a worker can follow alone. It touches its stream's repos, or its own (one or several). |
| **repo** | A folder that work happens in. `cccos` registers folders the first time work touches them. |
| **link** | A ticket key or URL on a request, stream or task. Add it any time: work often starts local and gets a ticket later. |
| **worker** | A Claude session that `cccos` runs for one task. It reports back with `cccos` tools. |
| **PM** | A Claude session that runs one stream, or a few related ones: plans tasks, starts and steers workers, and reviews their work. It works from the stream's repo. |
| **chief** | A Claude session that plans, delegates and coordinates. It lives in `~/.cccos/chief` and never does work itself. |

Workers report progress, ask questions and message each other through an MCP server that `cccos` gives them. `cccos` types each message into the receiving session once that session is idle. If you have unsent text in its input box, the message waits.

### PMs, review and merging

The chief starts a PM when a stream has two or more open tasks or spans two or more repos; related streams can share one PM. One-off asks never get one. With a PM in place:

- Workers ask their PM, not the chief, and report to it.
- A worker's "done" puts the task in **review** (`◎`). The PM checks the work (reads the diff, runs the tests in the worker's worktree) and either approves it or sends changes back to the worker.
- The PM sends the chief short summaries; the chief talks to you.
- A PM rests (its session stops) when its streams have no open work, and wakes up when a message or new task arrives.

Nobody merges on their own. An approved task with a worker branch shows `⎇ ready to merge` in the inbox. Press `M M` on it (or run `cccos merge <task>`): `cccos` commits what the worker left in its worktree under the task's title, merges the branch into your current branch, and removes the worktree. If your checkout has uncommitted changes, or the merge conflicts, it stops and changes nothing.

### Parallel workers

Several workers can work in the same repo at once without touching each other's files:

- **Git repos Claude trusts** (you ran `claude` there once and accepted the trust prompt): each worker gets its own worktree and branch, created with Claude's `--worktree`, under `<repo>/.claude/worktrees/`. `cccos` hides that folder from `git status` in your clone only (`.git/info/exclude`). Workers leave their changes on their branch and never push or merge.
- **Git repos not trusted yet:** the first worker runs in place and shows Claude's trust prompt in its pane (`◆ needs you`). After you accept, later workers get worktrees.
- **Folders without git:** one worker at a time. The next one shows `⏳ waiting for <folder>` and starts by itself when the first one's task is done.

A task that touches several repos gets one main folder and the others through Claude's `--add-dir`, each isolated the same way. The board flags a repo with `⚠ N active` when several workers are in it, since their branches will need merging.

Links work the same in any environment: `cccos` stores them, and workers keep the linked tracker updated with whatever tools they have, for example a Jira or GitHub MCP server at user scope.

## Keeping the views clean

Finished work leaves the board without being deleted:

- A finished task archives itself a day after it's done, unless its worker branch still waits for your merge. A stream archives when all its tasks are archived. `z` archives or restores by hand, `Z` shows archived items, and the log and `cccos export` keep everything.
- Only the newest worker of a task shows; older stopped ones fold into one `+N older` row.
- The sessions view hides sessions that are workers or PMs (they're on the board). `z` hides any other session from the list, `Z` shows hidden ones. Claude's transcripts are never deleted or changed; to clean those up, use Claude Code's own `cleanupPeriodDays` setting.
- In the inbox, done tasks and plain messages disappear after a day. Questions, permission prompts and merges wait for you.

## Lessons

The team learns as it works. When a worker finds a durable fact (how to run the tests, a gotcha, where something lives) or you correct an agent, it calls `learn`, and every later agent starts with that lesson. The chief also learns your preferences and keeps lessons short and few: at most 30 per scope, merged when they overlap.

| scope | for | stored in |
|---|---|---|
| you | your preferences and rules | `~/.cccos/lessons/user/` |
| repo | facts about a repo | Claude's own project memory for that repo (`~/.claude/projects/<repo>/memory/cccos-*.md`) |
| stream | decisions for one goal | `~/.cccos/lessons/stream-<id>/` |
| role | how the chief, PMs or workers should work | `~/.cccos/lessons/role-<name>/` |

Repo lessons go into Claude's memory on purpose: plain `claude` in that repo knows them too, even without `cccos`, and nothing is written into the repo. `cccos` only touches its own `cccos-*` files and its own lines in `MEMORY.md`.

Lessons come from three places:

- **While working:** agents call `learn` when they hit something worth keeping.
- **When a task ends:** its worker gets one short question ("anything a future worker should know?") and records up to three lessons.
- **From your history:** `cccos` reads your past Claude transcripts locally, keeps only the signals (rules you stated, your corrections, commands that worked, each with its date), and asks Haiku for a few lessons per project plus your general preferences. Newer signals win over older ones, one-off instructions are skipped, and anything already in your `CLAUDE.md` is dropped. Folders like `~/Desktop` that hold many unrelated things only count toward your general preferences. This runs in the background at most once a day, and only reads new or changed sessions (`cccos -no-history` turns it off; `cccos learn-history -dry-run` shows what it would add).

Lessons are added automatically. Review them in view `5`: `e` edit, `E` open in `$EDITOR`, `d` delete, `u` undo, `a` add. `p p` copies a repo lesson into the repo's `CLAUDE.md`, for facts your whole team should share; that is the only way a lesson reaches a repo, and it's always your action. The inbox shows one `📘` digest for new lessons instead of one item each. The files are plain markdown, so you can also edit them in any editor.

## Views and keys

`1` board · `2` sessions · `3` inbox · `4` log · `5` lessons, or click a tab in the header

| key | does |
|---|---|
| `↑↓` `j k` · mouse wheel | move |
| `enter` | open the selected session on the right (starts or resumes it) |
| `tab` / `ctrl+]` · click | focus the right pane / back to the list |
| `\` | hide or show the right pane (sessions keep running) |
| `c` | the chief |
| `n` / `a` / `w` | new stream / add a task / start a worker on the task |
| `space` | change task status |
| `v` | group the board by stream or by repo |
| `M M` | merge a finished task's worker branch into your current branch |
| `z` / `Z` | archive or restore a task or stream / show archived (board); hide a session / show hidden (sessions) |
| `L` | add a link (ticket key or URL) to a task or stream |
| `m` | message the selected agent (in the inbox: reply) |
| `r` | rename (also renames the Claude session) |
| `A` (sessions view) | adopt a past Claude session as a worker |
| `x x` / `D D` | stop a worker / delete a task or stream |
| `q` | quit; running workers resume next time you start `cccos` |

In the right pane every key goes to Claude, except `ctrl+]`. The mouse wheel scrolls the session's history. To select text, hold `Shift` while dragging, or run `cccos -no-mouse`. On a MacBook, `fn`+`↑`/`↓` is Page Up/Down.

**Icons.** Agents: `★` chief, `▲` PM, `⚙` worker, `◌` starting, `●` working, `○` idle, `◆` needs you, `○ stopped`. Tasks: `·` todo, `◐` doing, `◎` review, `⏸` blocked, `✓` done, `✗` dropped. Inbox: `◆` needs you, `?` question, `⏸` blocked, `✉` message, `✓` done.

## Command line

The same actions are available from a shell. Agents use these too.

```
cccos [-no-chief] [-no-mouse] [-no-history]  open the cockpit
cccos board                            print the board
cccos request add <title> [-text T] [-source S] [-link REF]...
cccos stream add <name> [-repo DIR]... [-goal G] [-p 1|2|3] [-link REF]... [-none]
cccos task add <stream> <title> [-brief B] [-repo DIR]... [-request r1] [-link REF]...
cccos task set <task> <todo|doing|blocked|done|dropped> [-note N]
cccos link <task|stream|request> <ticket key or URL> [label]
cccos worker start <task>              start a worker (cockpit must be running)
cccos merge <task>                     commit a worker's worktree and merge its branch
cccos msg <to> <text>                  message chief, a worker, or user
cccos adopt <session id> [task]        make a past Claude session a worker
cccos rename <worker|task|stream|session> <name>
cccos learn <scope> <text> [-why W]    keep a lesson (user, repo:<name>, stream:<id>, role:<name>)
cccos lessons [scope]                  list lessons
cccos learn-history [-dry-run] [-all]  learn from your past Claude sessions
cccos export [-o file] [-days N]       board and journal as markdown
cccos sessions                         list all Claude sessions
```

## How it works

`cccos` is one Go binary with several roles:

- `cccos` is the cockpit. It runs each Claude session on its own pseudo-terminal and draws it with the [charmbracelet/x/vt](https://github.com/charmbracelet/x) terminal emulator, so it behaves the same in Ghostty, iTerm2, Terminal.app or anything else.
- `cccos hook` receives [Claude Code hooks](https://code.claude.com/docs/en/hooks) for prompts, tool calls, stops and permission requests, and turns them into live states and inbox items.
- `cccos mcp` is the MCP server each agent gets. Workers have `report`, `ask_chief`, `message`, `board`, `link`, `learn`. PMs have the task and worker tools for their own streams, plus `review`, `report_up` and `ask_chief`. The chief also has `request_create`, `stream_create`, `task_create`, `task_update`, `worker_start`, `worker_send`, `worker_peek`, `worker_stop`, `pm_start`, `pm_assign`, `link`, `learn`, `lessons_list`, `lesson_update`, `lesson_delete`, `rename` and `ask_user`.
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
