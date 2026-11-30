# CLAUDE.md

Guidance for Claude Code when working in this repository.

## What cav is

`cav` (Claude Agents View) is a terminal UI — built with Bubble Tea / Lip Gloss —
for managing Claude Code **background sessions**: list, create, delete, rename,
search, preview, and open them. It's a richer, self-controlled
alternative to the built-in `claude agents` view (the gaps it fills: custom
ordering, content search, a markdown preview pane, and resilience to the daemon
dropping sessions after a laptop sleep).

Module path: `github.com/omeryahud/cav`. Single binary, no runtime config required.

## Build / install / run

```bash
go build -o cav .          # local build (gitignored)
go install .               # installs to ~/go/bin/cav (on PATH via ~/.zshrc)
go vet ./...               # keep clean
cav                        # run (or ~/go/bin/cav)
```

**Stale-binary gotcha (important):** a running Bubble Tea TUI keeps the code it
launched with — it does *not* pick up a rebuild. After `go install`, the user
must quit (`q`) and relaunch `cav`. Most "the fix doesn't work" reports trace
back to viewing an old running instance. When in doubt, check:
`ps -eo pid,lstart,args | grep '[c]av'` and compare to `~/go/bin/cav`'s mtime.

Dev render-test without a TTY of your own: run cav in an isolated tmux server
(`tmux -L cavtest new-session -d -x 150 -y 30 -c <dir> "$PWD/cav"`), let it
paint (a slow command like `go build -a` works as a delay), then
`tmux -L cavtest capture-pane -p -t 0`. Always `tmux -L cavtest kill-server`
after.

## Package layout

- `main.go` — entry; constructs `ui.New()` and runs the Bubble Tea program (alt-screen).
- `internal/claude/` — the only place that talks to the `claude` CLI and the
  on-disk daemon/job state.
  - `types.go` — `Session` (mirrors `claude agents --json`).
  - `client.go`: `List`, `Stop`, `Create`, `OpenShell`, `ShellCmd`,
    `LogsShellCmd`, `Logs`, `Roster`/`LoadRoster`/`JobID`, `JobState`,
    `JobRecord`/`ScanJobs`.
  - `sessions.go`: `LiveSessions`/`LiveSession`, the live workers read from
    claude's process records with no CLI call.
  - `watch.go`: `Watcher`, a one-second `stat` check of every file cav reads,
    and file events (fsnotify) on the process records to make those faster.
  - `tools.go`: `runTool`, the one way cav runs `ps`, `pgrep` and git queries
    (a time limit, and "no answer" kept apart from "nothing"), and `OtherCavs`.
  - `attached.go`: `AttachTargets`, the process scan auto-stop uses.
  - `git.go` — git worktree access for the directory tree (`RepoRoot`,
    `Worktrees`, `DefaultBranch`, `AddWorktree`, `RemoveWorktree`).
- `internal/ui/` — the Bubble Tea app.
  - `model.go` — `Model`, messages, commands (incl. the `doRefresh` merge run by
    the background `refreshLoop`), the `statusOf`/`statusRank`/`bucketLabel`
    status model, and filter/sort helpers.
  - `source.go`: `sessionSource`, which decides when a refresh must start
    `claude agents` and when the process records are enough.
  - `autostop.go`: auto-stop (see **Auto-stop**).
  - `update.go` — `Update` + per-mode key handlers.
  - `view.go` — layout + rendering, Lip Gloss styles, and `renderSnippets`
    (markdown → ANSI via glamour).
- `internal/config/` — all tunable settings, loaded from `~/.config/cav/config.json`
  (defaults = the old compile-time constants); also owns `config.Dir()`, the one
  place that resolves the XDG-aware config directory for every store below.
- `internal/names/` — cav-local rename overrides (`~/.config/cav/names.json`).
- `internal/labels/` — cav-local searchable per-session labels, edited with `L` (`~/.config/cav/labels.json`).
- `internal/dismiss/` — cav-local set of sessions hidden with `d` (`~/.config/cav/dismissed.json`).
- `internal/forks/` — cav-local fork tree: forked child's jobId → parent sessionId (`~/.config/cav/forks.json`).
- `internal/unpark/` — cav-local set of stopped sessions brought back to the main pane with `b` (`~/.config/cav/unparked.json`).
- `internal/entered/` — cav-local record of when each session was last opened from cav, backing the recently-entered sort (`~/.config/cav/entered.json`).
- `internal/seen/` — persisted cache of the last name seen per session, so names survive restart + transient daemon drops (`~/.config/cav/seen.json`).
- `internal/dirs/` — portable directory candidates for the "new session" picker.
- `internal/preview/` — transcript snippet extraction for the markdown preview
  (non-live sessions).
- `internal/termview/` — reconstructs a live session's terminal screen from
  `claude logs` output via a vt10x emulator, rendered (with color) for the preview.

## How sessions are sourced (the critical knowledge)

There are **four** data sources, and they disagree. Getting this right was the
bulk of the work. Don't "simplify" back to a single source.

1. **`claude agents --json`** — *live daemon workers only*. Fields per element:
   `pid, cwd, kind ("background"|"interactive"), startedAt (epoch ms),
   sessionId, name, status ("idle"|"busy")`. `name`/`status` exist only for
   background sessions. After a laptop sleep the daemon drops workers, so this
   list shrinks and sessions "disappear". ⚠️ Newer claude (seen in 2.1.299)
   also lists sessions that have **no process**: `status` and `pid` are null
   for them (and each entry gains `id`, the job id, and `state`). So "is in
   this list" does not mean "has a worker": `hasLiveWorker` (`Status != ""`)
   is the test for a real process (about 0.7 to 0.9 GB of RAM each, measured).

2. **`~/.claude/jobs/<jobId>/state.json`** — *durable per-job record*, survives
   sleep. Fields used: `sessionId, cwd, worktreePath, name, state, updatedAt`
   (RFC3339). The **directory name is the job id**. `state` ∈
   `working | done | blocked | stopped | error | ...`. ⚠️ Its `sessionId` field
   can be **stale after a `/branch`** — it holds the *original* session id, not
   the current one. ⚠️ For a session running in a git worktree, `cwd` is the
   repo **base** and `worktreePath` is where the session actually runs. The live
   daemon reports the worktree while the session runs but **falls back to the
   base once the session is done**, so `doRefresh` rewrites every session's cwd
   to its `worktreePath` when the job record has one (`applyWorktreePaths`,
   applied to live and on-disk sessions alike). Without this a worktree session
   nests under the repo root instead of its worktree (a done live session), or
   only after it is opened (an on-disk session after a restart).

3. **`~/.claude/daemon/roster.json`** — `workers` keyed by **job id**, each with
   the **current** `sessionId`. This is the authoritative live
   `sessionId → jobId` mapping, *especially after a branch/fork* where (2) lags.

4. **`~/.claude/sessions/<pid>.json`**: the record a claude session process
   keeps of itself (workers and interactive sessions; an attach client keeps
   none). For a background worker (`kind: "bg"`, not `spare`) it holds
   `pid, procStart, jobId, sessionId, cwd, name, startedAt, status,
   statusUpdatedAt`: the same fields `agents --json` prints for a live worker
   (compared on real data), plus **when the status last changed**.
   `claude.LiveSessions` reads them. The status is mapped as the CLI maps it
   (`listedStatus`): `idle` and `waiting` stay, anything else is `busy`. That
   includes **no status yet**: a worker that starts cold writes its record
   without one for about a second. A record whose pid is gone or was reused is
   skipped. The pid is checked with `kill 0` on every read, and its start time
   with **one `ps` for all workers** (`liveProcesses`), again every
   `recheckProcess` (1 min), because a pid can go to another process. Both
   answers are remembered, "not the same process" too. When one worker needs
   a new check, all are checked in that run, so `ps` runs once a minute, not
   once per worker. `ps`, `pgrep` and the git queries all run through
   `runTool` with one time limit (`toolTimeout`, 5s): the refresh loop waits
   for them, so one that hangs is cut off, also when it is a wrapper whose
   child keeps the output open (`WaitDelay`). **No answer is never read as
   "nothing there"**: a `ps` that fails in any way gives no start times, a
   `pgrep` that fails is an error (only exit 1 means "none"), a git that is
   cut off keeps the worktrees cav knew (see **Worktree discovery**), and the
   count of other cavs keeps its last value. A program that **ends well** while
   a child of it keeps the output open gave its whole answer (`ended`): that
   holds for the tools and for every claude call with a time limit
   (`claudeCmd`: agents, stop, logs, `--bg`), so a daemon that a claude call
   starts cannot hold a stop round or a create for ever. `claude agents` has
   its own limit (`listTimeout`, 8s), which starts after the records are read,
   so a slow `ps` does not take time from it. The same `ps` is asked about **cav
   itself**: when cav is missing from the answer, `ps` failed and cav cannot
   tell (`ok = false`); when cav is listed, a pid `ps` leaves out has ended. A
   stale record must never be trusted because `ps` failed: auto-stop acts on
   what is listed. `parkedView` follows the same rule (see **Auto-stop**). A
   number above `maxPID` is no pid (kill reads only its low 32 bits, which can
   be another process), so such a record is skipped. A record
   that does not parse is skipped when its process (the file name is the pid)
   has ended. For a running process it is read once more (`retryRecord`:
   records are rewritten in place, so a read can land in a write).
   ⚠️ These files are internal to claude, not a documented interface. When cav
   cannot tell, `LiveSessions` reports `ok = false` and that refresh asks the
   CLI: the directory or a record cannot be read, a record of a running
   process still does not parse, or a worker has no session id or a job id
   that is not 8 hex digits (`workerJobID`; the id is used as a directory
   name, so `..` must never pass).

**`attach` / `stop` / `logs` key on the JOB ID** (the short id = jobs/ dir name =
roster worker key), **NOT the full session UUID**. They coincide for most
sessions but differ after branch/respawn (e.g. session `72cdfc0f` ↔ job
`cc12801d`). Passing the session id yields `No job matching ...`.

`doRefresh` (in `model.go`) merges them in a background goroutine
(`refreshLoop`); results flow to the update loop via a channel (`waitRefresh`),
which re-arms itself each time. **A refresh is driven by file events, not by a
timer** (`claude.Watcher`): the refresh loop sleeps until the watcher reports
a change, `r` is pressed, or `eventInterval` passes (`list.safetyPollMs`, 60s;
`list.idleRefreshMs`, 10s, when auto-stop is on, because only a process scan
tells who is attached, and auto-stop needs it steadily). A keypress alone
starts no refresh.
The watcher itself wakes once a second for its stat check, which starts no
process. It has two parts:
- **fsnotify (kqueue) only for the process records** in `sessions/`. A status
  change rewrites a record in place, cav wants it at once, and an in-place
  write is the one thing fsnotify follows well. It holds one open file per
  entry of that directory (8 here). It only makes things faster: the stat
  check below sees every change of a record too.
- **A `stat` every second** (`statEvery`, `Watcher.filesChanged`) for
  everything: the job records `jobs/<id>/state.json` of the sessions that had
  a worker while this cav runs, `daemon/roster.json`, cav's own
  `unparked.json` (each replaced by a rename), the directories `jobs/` and
  `daemon/attach-journal/` (a job or an attach comes or goes), and the process
  records (`recordsChanged`): each record by its stamp, and their names when
  the directory's stamp moved. A stamp is the inode, size and modification
  time; a directory's stamp moves when an entry comes, goes or is replaced.
  When the records directory cannot be read once, the check keeps the names
  it knew and still looks at each of them.
  fsnotify can lose a record: its end, when it lived
  too short to be opened, and all later changes under that file name, which
  a new claude with the same pid uses again (reproduced: a status change
  showed "idle" 15s later). When fsnotify does report a record, `sawRecords`
  notes how the records look first, so one change starts one refresh. A key
  file lies next to each record: it is in neither the records nor the events
  that count, so it can neither start a refresh nor hide a record's end.
  ⚠️ Do not put any of these back under fsnotify. On kqueue it opens every
  file of a watched directory and loses the ones that are replaced by a
  rename or live only a moment, and each lost file stays open for good:
  - A job record: after 40 quick replaces, 5 of 5 later ones gave no event.
    Setting the watch again by hand (`Remove` then `Add`) raced fsnotify's
    own goroutine and leaked 20 to 40 open files per hour per busy session.
  - The attach journal: an entry is replaced a few times, renamed to
    `*.claimed` and deleted within a moment. Four cavs that ran for an hour
    held 14, 9, 7 and 5 open files for 4 entries, about one per attach.
  The stat check opens nothing but the records directory, to read its names:
  when its stamp moved, and on each record event. One thing stays: a record
  that lives under about half a second (a worker that dies at start) can
  leave one open file inside fsnotify. That is rare and inside the library.

The details that matter:
- **One write, one refresh.** After an event the loop waits
  `list.minRefreshMs` (`settle`) and takes the events that came meanwhile, so
  it refreshes once and reads the finished file.
- **`Watcher.Repair` runs before every refresh** and watches `sessions/`
  again when that directory was removed and made again. cav never removes a
  watch. `NewWatcher` fails when it cannot watch `sessions/`, and cav then
  polls. What the stat check covers needs no repair: a file or directory that
  is not there yet is checked from the moment it appears.
- **A job is checked from the moment its worker shows in the records**, before
  the listing and the job files are read (`sessionSource.track`), and it stays
  checked after the worker ends, because claude still writes the last state
  then. It is dropped when its directory is gone.
- **Speed.** A record's change shows after `list.minRefreshMs`. What the stat
  check covers shows up to a second later. fsnotify opens every new record
  before it reports the next event; that open took 0.2 to 1.5s on one day
  (load 6 to 30, an endpoint scanner busy) and 0.5 to 2ms on another, so
  tests wait up to 5s for an event.
- **What neither part covers** shows at the next refresh, so up to
  `eventInterval` late: "N other cavs running", a worktree made outside cav,
  the retry after a failed git scan, and the job record of a session that had
  no worker while this cav runs (it is not stat-checked).

**Why:** one `claude agents --json` costs about 2.5s, 0.35 CPU-s and 164 MB of
peak memory (measured), and the old loop started one on every refresh, back to
back while the user typed. `sessionSource` (`source.go`) now starts it only
when it must: at the first refresh, when the worker set changes (a worker
started or ended), on `r`, and once per `list.safetyPollMs` as a cross-check.
Between those, the live workers come from the process records and
`mergeListing` keeps the last listing's order and its entries with no process
(the daemon lists sessions that have none). A listing that fails keeps the
previous one and is tried again after `listRetry` (10s), not at every
refresh: under load each try costs seconds. **A failed listing is not an
empty one**: the refresh says so (`refreshResult.noListing`), the header
shows `claude agents failed: retrying`, and until a listing works cav takes
no session for "not listed" (see **Open / resume**). A listing that works
is kept whichever way it came, also from a refresh that had to ask the CLI
because the records could not be read: the next refresh merges with it.
Measured on
this machine: one `claude` start in 80s, where the polling build started one
per refresh. A one-second UI tick (`tickMsg`, `needsTick`) does what a refresh
used to do on time. It runs only while a footer note shows (it expires the
note), the preview is open (it reloads it), a listed age still counts in
seconds (it redraws), `cav -n -a` waits for its worker (it opens the
session, or ends the wait), a new session waits to be highlighted (see the
create flows), or `cav -o` waits to open its session. The preview of a live session starts `claude logs`, so
`reloadPreview` never starts a load while one runs (`prevReq`, cleared when the
load returns), and once the user is away (`list.idleAfterMs`) it reloads every
`list.idleRefreshMs`, not every `preview.refreshMs`.

**Fallback (no process records, older claude):** the loop polls as before:
back to back while the user is active, and after `list.idleAfterMs` (60s)
without a keypress it naps `list.idleRefreshMs` (10s) between polls
(`idleDelay`/`activity`; every keypress stamps `act.touch()`, which wakes a nap
through a buffered channel, drained-and-rechecked to dodge the stamp/token
race). The header shows `zzz` while napping (polling mode only). With no
watcher the source asks the CLI on every poll (`sessionSource.polling`): the
CLI call is what paces the loop, and reading the records back to back would
spin. The loop tries to start the watcher again on every refresh, so it turns
to file events as soon as the records appear. A single refresh that cannot
read the records (`ok = false`) also polls, but its nap still ends on a file
event and on `r`. The header always
shows "N other cavs running" (`countOtherCavs`, a per-refresh `pgrep -x cav`
through `claude.OtherCavs`; when pgrep gives no answer the last count stands).
The merge:
1. List live sessions; build `sessionId → jobId`. Newer claude gives the job id
   in the listing itself (`id`, `Session.JobID`): that wins. Without it, use
   `LoadRoster` (authoritative, correct post-branch) **plus** the on-disk job
   dirs (`ScanJobs`) as a fallback —
   the daemon roster is often incomplete (it may list only a few of the live
   workers), so without the fallback most live sessions would be unattachable
   ("not registered with the daemon"). State comes from `JobState(jobId)`.
2. Add on-disk `ScanJobs` records **not** already covered by a live session
   (dedup by sessionId *and* job id — a branched session shares its job with the
   live one). **No age window:** every session stays visible until the user hides
   it with `d` (which moves it to the stopped window), so nothing silently
   disappears — this keeps stopped and sleep-dropped sessions visible and
   resumable, and (crucially) stops the flicker where a live-but-idle session
   whose on-disk `updatedAt` was stale vanished the moment the flaky daemon
   dropped it from one `agents --json` poll.
3. **Interactive** sessions (`kind:"interactive"` from `agents --json` — a plain
   `claude` REPL, a `!` bash command, or an agent-mode/stream-json child) are
   **filtered out** in `doRefresh` (step 1), so they never enter `m.all`. cav
   manages background sessions; these carry no name/status and aren't attachable
   here, so they were just noise. (`notAttachableReason` keeps a defensive
   interactive branch in case one ever leaks in via a job dir.)

Transcripts live at `~/.claude/projects/<encoded-cwd>/<sessionId>.jsonl`; the
encoding is lossy, so `internal/preview` **globs by `<sessionId>.jsonl`** rather
than reconstructing the path. Read the **tail** (not a whole-file scan): a single
huge line stalls `bufio.Scanner`.

## Status model (`statusOf`)

Status combines the live busy/idle signal with the job lifecycle state. **Key
insight:** `state == "working"` means the session is *alive*, NOT executing —
only `agents` status `busy` means actually running.

| condition | bucket | dot |
|---|---|---|
| agents status `busy` | `running` | ● green |
| state `blocked`/`waiting`/`needs_input`/`paused` | `waiting` (for input) | ◆ orange |
| state `error`/`failed` | `error` | ✗ red |
| state `working`/`idle`/`ready` and not busy | `idle` | ○ dim |
| state `done`/`complete` | `complete` | ✓ cyan |
| state `stopped` | `stopped` | ◌ dim |
| interactive / unknown | (other) | · dim |

Bucket sub-headers and dots are color-coded and kept in sync. Rows in the
running/waiting/complete/error buckets also get a **full-row background hue**
(`statusBg` in `view.go`, `colors.*Bg` in config.json) so active states are
visible at a glance.

## UI behavior

- **Directory pane** (left, `dirPane.widthPercent` of the width, default 25%;
  `0` hides it, and it also hides below 60 columns) is a **tree**
  (`buildDirTree` in `dirpane.go`): an `all` row, then one grouping per git
  repo that has an active session, then non-git session directories as flat
  rows. Under a repo the tree shows its **git worktrees** (from
  `git worktree list`, main plus each linked one, linked marked `⑂`) and its
  **session subdirectories** nested by path, so a session in `repo/pkg/api`
  appears under `repo → pkg → api`. The repo's **main checkout is the top
  row** (labeled with the repo name); linked worktrees and subdirs nest under
  it. A worktree that lives **outside** the main checkout's directory (no path
  prefix in common) is reparented under the main checkout anyway, so every
  worktree of a repo nests together rather than orphaning at the top level.
  Every node path is unique (the repo and its main checkout are one row), so
  tab reaches every worktree. Two top-level rows whose leaf names collide
  (e.g. two different `substrate` repos) are relabeled `parent/leaf`
  (`disambiguateTopLevel`).
  Empty worktrees (no session) are shown too, so `.`/`W` can target them.
  A session whose record has **no cwd** gets no row and counts only under
  `all`: as a tree path, `""` also means "no parent", which made `repoNodes`
  recurse without end.
  Counts are **subtree totals**. `tab`/`shift+tab` walk visible rows
  (`cycleDir`); the position is remembered in `m.dirIdx` so a node briefly
  dropping out of a refresh doesn't snap the cursor back to the top
  (`selectedNodeIndex` falls back to the remembered row, not 0). `space` folds
  a node (`toggleFold`, `m.dirCollapsed`). The
  right list is scoped to the selection's **subtree** (`m.dirSel`, prefix
  match `under()` in `recompute`); the title reads `N of M` and rows drop the
  `dir/` prefix. `/` and `f` narrow both panes via the shared `passesFilter`.
  A selection whose subtree empties out falls back to `all` — unless it is a
  known (possibly empty) worktree (`isWorktreePath`), which stays selectable.
  The **launch directory** (`Options.LaunchDir` from `main`) is always a row
  and is selected from startup (`dirSel` is set in `New`): `buildDirTree` pins
  it into the count map with 0 when it has no sessions, `doRefresh` resolves
  its repo alongside the session cwds so it nests correctly, the empty-selection
  fallback exempts it (like a worktree), and the empty right pane says
  `press . to start one here`. On the first refresh a one-shot
  (`startupLayout`) applies `dirPane.startCollapsed` and then `revealPath`
  expands the launch directory's ancestors so it is never hidden in a folded
  repo.
- **Worktree discovery** runs in the background refresh (`scanWorktrees`):
  a cwd's repo is cached permanently as its **main checkout** (`MainRoot` =
  the first `git worktree list` entry), **not** `git rev-parse
  --show-toplevel` — inside a linked worktree that returns the worktree's own
  path, which would orphan the repo's other worktrees as stray top-level
  `⑂ main`/`⑂ master` rows. Keying by the main checkout groups every worktree
  of a repo under one node. A **resolved** cwd is cached permanently, but a cwd
  that resolves to empty (not a repo, **or a transient git failure**) is retried
  on the next 15s full scan, so a repo and its worktrees don't vanish for the
  whole run when git is briefly unavailable right after a laptop restart.
  `git worktree list` per repo is throttled to at
  most every 15s (repos new since the last scan are filled in immediately).
  **A git that gives no answer changes nothing on the screen**: `Worktrees`
  reports it apart from "no worktrees" and `scanWorktrees` keeps the cached
  list (before, one slow git made the worktrees vanish and the selection fall
  back to `all`). A repo whose directory is gone has no worktrees: that is
  an answer. Each half of the git scan of one refresh (`reposOf`,
  `worktreesOf`) has a budget (`gitBudget`, 5s, `gitTimer`): past it that
  half asks no more and shows what it knows, so a git that hangs costs one
  wait per refresh, not one per directory. git is asked once per directory,
  however many sessions share it. Directories cav has not asked
  about yet come first, and the ones that gave an empty answer last, so one
  directory where git hangs for good cannot keep new ones out of the tree.
  A new repo whose worktree list gives no answer is known from then on, with
  no worktrees, and only a full scan asks again: asked at every refresh, it
  would keep later repos out and the loop would never rest.
  When the budget ended before a new directory or repo was asked about
  (`wtScanShort`), the next refresh comes after `scanRetry` (2s) at the
  latest. That is before the next full scan is due unless git took very
  long, so it asks only about what is new. A repo cav knows whose
  `git worktree list` hangs now can still keep the repos sorted after it
  from being listed again by a full scan: they keep their old lists.
  All git access is in `internal/claude/git.go` (`RepoRoot`, `MainRoot`,
  `Worktrees`, `DefaultBranch`, `BranchAt`, `AddWorktree`, `RemoveWorktree`);
  `execGit` is a package var the tests stub, with a real-git integration test
  for the worktree lifecycle and the from-inside-a-worktree grouping.
- **Create worktree** (`W`): on the selected node's repo, runs the required
  name step, then `git worktree add -b <name> <repo>/.claude/worktrees/<name>
  <base>`. The base branch follows the node: a worktree node bases on **its
  own branch**, anything else on the repo's **default branch**
  (`worktreeBase` + `DefaultBranch`). The new worktree is surfaced immediately
  and selected; press `.` to start a session in it. `W` off a non-git node
  reports and does nothing, and so does `W` when git cannot tell the default
  branch in time (a guess could base the worktree on the wrong branch).
  git changes no file cav watches, so `W` and `X` ask for a refresh
  (`changeWorktree`, `activity.refreshAgain`, a full worktree scan) and keep
  what they did (`wtChange`) until a refresh shows the same: a refresh that
  started before the key would else drop the new worktree and its selection,
  and `.` would start the session in the wrong directory.
- **Delete worktree** (`X`): removes the selected **linked** worktree
  (`git worktree remove`, no `--force`, so git refuses a dirty one; the branch
  is kept). Refused on the main checkout, and refused only while **active**
  sessions run under it (`sessionsUnderByState`) — remove those first with `D`.
  A worktree with no active sessions is deletable even if stopped sessions
  linger under it (git's dirty check already guards uncommitted work); the
  confirm then warns that those stopped sessions won't resume afterward.
- The session area itself is unchanged: `sessionArea` renders the list, or
  list + preview when the remaining width still clears `preview.minWidth`.
- **Grouping** (`o` cycles four `groupMode`s): **status→dir** (default; by
  status, then cwd) → **recent** (flat, most recently entered first) → **none**
  (flat, alphabetical) → **dir→status** (by cwd, then status). The startup mode
  is `list.grouping` in config.json (`dir-status`|`status-dir`|`recent`|
  `alphabetical`, default `status-dir`, mapped by `groupingFromConfig`).
  A directory header is the **name** (bold) with the **full path faint on its own
  line**; a status header is the color-coded bucket label. Whichever key is the
  *secondary* one is shown indented under the primary. Only the two dir/status
  modes draw headers (`grouping.grouped()`); the flat modes render a plain list
  via `flatVisual`. **Recent** orders by the cav-local last-entered timestamp
  (`internal/entered`, stamped in `openCurrent` when you open a session, so it
  reflects when *you* stepped in — nothing on disk records that); sessions never
  entered have no timestamp and sort last, alphabetically among themselves.
  The header flags the grouping only when it differs from the **configured
  default** (`m.groupDefault`) — `group:dir→status` / `group:status→dir` /
  `recently entered` / `alphabetical`; the resting mode shows nothing. Rows show
  **dirname/name · status · age** — the cwd's leaf dir is prefixed onto every
  session name (`rowName`, a display-only decoration computed from the cwd, so it
  applies to all sessions and isn't part of the editable rename) — no conversation
  snippet (that lives in the preview pane); cav doesn't read transcripts
  per-refresh for the list. The name itself (`displayName`) is the rename override,
  else the current daemon/on-disk name, else the **last name cav saw** for that
  session (the persisted `seen` cache — `~/.config/cav/seen.json`, loaded on
  startup — so a transient drop from `agents --json` / state.json, or a fresh
  launch, doesn't blank the row to the short id), else the short id.
  The **name column width** (`nameColWidth`) depends on the preview pane: with
  it on, space is tight, so the column is capped (50) and long names truncate;
  with it off, the column stretches to the **longest visible row label** so
  every name fits (bounded by width-18 to keep the status/age columns).
  `rowLabel` builds the cell text (tree indent + name + `#labels`) and is shared
  by the width calc and `rowLine` so they can't drift.
- **Stopped window:** stopped sessions live in a **separate window**, not the main
  list. `s` switches between the main (active) window and the stopped window.
  Selecting a stopped session and pressing `↵`/`→` **resumes** it (see Open/resume)
  and returns to the main window. Both ways a session leaves the main list land it
  here: stopping a live one (`claude stop`) and removing a finished/dropped one
  with `d` (a cav-local mark — see **Remove**). `isStopped` decides membership.
  `b` brings the selected stopped session **back to the main pane** as-is (keeping
  its status; it nests into the fork tree there) — a cav-local `unparked` mark
  (`~/.config/cav/unparked.json`) that overrides `isStopped`. `d` clears the mark,
  returning it to the stopped window; `b`/`d` are inverses and both persist.
  The stopped window **keeps the fork tree** even when a child's parent isn't
  stopped: a hidden forked child whose parent is still active (in the main pane)
  shows the parent as a faint, **non-selectable "ghost" context row** (`↑ main`)
  with the child nested below it (`└─`). The ghost is render-only — it's not in
  `m.view`, so the cursor and all key actions only ever touch the real stopped
  session. `applyForkTree` returns the ghost map (`m.ghostParent`, first child of
  a group → its parent session, resolved from `m.all`); only the stopped view
  populates it. `groupedVisual`/`flatVisual` draw the ghost just above the branch.
- **Preview pane** (right, 50% width, `p` toggles; **hidden on startup** by
  default; `preview.startOn` in config.json shows it from launch), reloaded by
  the UI tick every `preview.refreshMs` (2s) while the user is active and every
  `list.idleRefreshMs` once they are away, never while a load still runs
  (`reloadPreview`), so `claude logs` isn't hammered; a selection change
  reloads it immediately:
  - For a session with a **live worker**, it shows the **actual terminal screen**:
    cav pulls `claude logs` (the raw recent terminal output) and reconstructs it
    through a **vt10x emulator** (`internal/termview`), rendered with color. The
    emulator runs at a generous size (≥ the session's own width) so the session's
    layout reconstructs faithfully; each row is then **word-wrapped to the pane
    width** (breaking at spaces, not mid-word) so no horizontal content is lost.
    Note the session renders at its own width and cav can't resize it, so wrapped
    lines still have short remainders. The wrapped screen can be taller than
    the pane, so it's **bottom-anchored** to the latest content. It's a ~2s snapshot
    (no held `attach`), not keystroke-live.
  - For a session with **no live worker** (done/complete/stopped, or sleep-dropped),
    there's no terminal to show, so it falls back to the **recent conversation
    rendered from markdown via glamour** (role-labelled user=green,
    assistant=lavender, bottom-anchored).
  - Rendered async and cached; the cache is cleared on resize (width *or* height,
    since the live view depends on both). Preview text is **sanitized at the cache
    write** (`sanitizePreview`: tabs → spaces, stray CR/BS/FF/VT dropped; ANSI kept)
    and every preview line is **ANSI-aware hard-clipped to the pane width** in
    `joinColumns` — glamour doesn't wrap code-block lines and the terminal expands
    tabs past the measured width, so an unclipped over-wide line overflows the
    terminal row and shears the whole layout (the "highlight X and the view
    distorts" bug). Don't remove either layer.
  - **Scrollable:** `ctrl+u`/`ctrl+d` (half page) scroll the pane (`pgup`/`pgdn`
    now navigate the list instead). It's bottom-anchored with an upward offset (`previewScroll`);
    the header shows `↑`/`↑↓`/`↓` for which way more content exists, and the offset
    resets to the bottom whenever the selected session changes.
- **Open / resume** (`↵` or `→`) attaches as it is, or respawns first
  (`attachesBare`). It attaches when the session is in the `live` set from
  `doRefresh`, which holds every
  session the daemon lists, **also the ones with no process** (a bare attach
  wakes those, and that is most sessions on a normal day: 14 of 18 when
  measured), or a worker record that shows a process at that moment
  (`workerRuns`: the list can be one refresh behind for a session that was
  just made), or cav cannot tell: the last listing failed (`m.noListing`), or
  the process records are there but cannot be read now (`recordsKept`, a
  `ps` that was cut off). Only a session that is known to be neither listed
  nor running is respawned. `openCurrent` picks once
  (`claude.OpenShell(id, title, respawn)`), and every way to open (popup,
  pane, scratch session, plain handoff) runs that one script.
  ⚠️ `claude respawn` **forces a restart** (read in the 2.1.332 binary: it
  stops a live worker first, and it skips the checks a wake makes, so a
  session whose transcript is gone runs its first prompt again). A bare
  `claude attach` wakes a job with no process and leaves a live worker
  alone. So never let anything but "not listed and no worker" mean
  "respawn": not "the records show no process" (that is most sessions) and
  not the job record (it can lag). On 2.1.332 the attach alone may be enough
  for every session; cav keeps the respawn for unlisted ones because that
  path is the one proven in daily use. It refuses with a note while
  an auto-stop round is stopping that very session (`whyNotOpen`): the attach
  would be cut off under the user.
  - **Inside tmux** (`$TMUX` set, `attach.tmuxScratch` on — the default), the
    attach opens in a **floating popup over cav** (`tmux display-popup -E`,
    titled with the session name (the title is a tmux format, so each `#` in
    a name is doubled: `#(...)` in a format runs a command), sized by
    `attach.popupWidth/Height`, env via
    `-e`) — the scratch-pad pattern. cav is never suspended: it keeps rendering
    beneath (refresh throttled by the idle backoff), and when the attach ends
    (`←`, ctrl+z, exit) the popup closes — **instant return, no repaint**. The
    popup command blocks in a goroutine, so its return IS the exit callback
    (back-note + re-highlight). Popups can't nest: if cav itself runs inside a
    popup, pick another flavor via `attach.tmuxStyle`: `"pane"` opens the
    session in a **split of the same window** (`split-window -h -l
    attach.paneSize`, default 75% — cav keeps rendering alongside at reduced
    width and re-expands when the pane closes; `watchPaneCmd` polls the pane id
    for the callback; with `attach.paneZoom` the pane is zoomed on open —
    fullscreen session, cav hidden beneath, `prefix+z` toggles the split back,
    and the window unzooms itself when the pane closes). Pane/scratch closes are **instant on ←** via
    `armFastClose`: detaching makes `claude attach` run multi-second cleanup
    flushes before exiting, so a `pipe-pane` byte-matcher (perl `sysread`, not
    grep — the sequence has no trailing newline) watches for the
    leave-alt-screen `ESC[?1049l` that starts every detach and `kill-pane`s
    right there. Two embedding traps in that trigger: tmux format-expands the
    pipe command (a lone `%` in the pane id gets eaten — escape as `%%`), and
    pipe jobs run without `$TMUX` (address the server by explicit socket,
    `tmux -S`). `remain-on-exit off` is forced per pane so a lingering dead
    pane can't wedge the watcher. And `"switch"` uses a disposable session
    (`cav-scratch-<jobId>`, `detach-on-destroy off`) with `switch-client` and
    `watchScratchCmd` polling `has-session`. Any scratch/popup/pane failure
    surfaces and the classic handoff below still works.
  - **Outside tmux** (or scratch disabled): a live worker hands the current
    terminal to `claude attach <jobId>` via `tea.ExecProcess`; on exit, cav
    resumes in place. You can't attach to a session already attached elsewhere
    (e.g. the one you're typing in).
  - **Stepping out never moves the cursor.** Every exit path (the ExecProcess
    callback and the popup/pane/scratch watchers) carries only the back-note,
    with no `selectJob`, so the highlight stays wherever the user has it.
    The `selectJobID` highlight-on-appear mechanism belongs to create, fork
    and clone, which target new sessions, and to a resume from the stopped
    window: the main window does not list that session yet, so the cursor
    goes to it when it shows there. The wait of a highlight has no limit
    while its own job is open from this cav (`m.openJobs`) and does not run
    yet, and it starts again at the step-out: a respawn can take long, and
    outside tmux cav stands still for the whole attach. Such a session gets
    the cursor when it shows, however late. ⚠️ Only that job, and only
    until it runs: with a pane open for hours, the highlight of any other
    new session, and of a resumed one that runs but that a filter or the
    directory selection hides, must give up on time, or the cursor jumps
    much later. A highlight acts in
    the main window only (`s` back to it lands one that waited), and ends
    when the user opens that session by hand. The wait for a new session
    counts from when `claude --bg` returned (`createdMsg.at`, `waitFrom`),
    not from when cav handles the message: outside tmux that can be an
    attach later, and such an old create leaves a waiting highlight alone
    (`selectNew`).
  - **No live worker** (stopped / done / sleep-dropped: the daemon does not
    list the job. On older claude a bare `claude attach` then failed with
    "No job matching"; 2.1.332 wakes the job, see the warning above) → opened with
    `OpenShell` with `respawn`: `claude respawn <jobId> && claude attach <jobId>`. `respawn`
    restarts the session **in place** (same job id, from the stored
    respawnFlags/resumeSessionId), after which attach succeeds — the same revive
    the native agent view does. From the stopped window, resuming returns to main.
  - Both paths run attach under the **`attachWatch` watchdog** (`attachWatch` in
    `internal/claude/client.go`): since claude ~2.1.2xx, detaching with `←`
    doesn't exit the attach — it relaunches the **native agent view** on the same
    terminal (observed: the attach pid exec-replaces itself with `claude agents`),
    which would cover a suspended cav until quit by hand; no CLI flag disables
    just that. The watchdog polls the attach pid (and children) and kills it the
    moment its args become `… agents`, so `←` lands back in cav (the view is at
    most a brief flash; the session itself keeps running). Two load-bearing sh
    details, don't "clean them up": the attach is backgrounded **with `<&0`**
    (a non-interactive shell gives a background command /dev/null stdin
    otherwise, making attach exit instantly) — and NOT `</dev/tty` (macOS can't
    kqueue-poll /dev/tty, so node would never see keystrokes). A watchdog kill is
    reported as exit 0; other exits keep their status. After a kill the wrapper
    **flushes the terminal input buffer** (pop kitty flags with `CSI < u`, short
    sleep, `tcflush`) before cav resumes: the killed view had just issued startup
    queries and the terminal's replies would otherwise reach cav as keystrokes —
    OSC color replies carry hex letters, so a stray `d`/`f`/`b` opened the
    remove-confirm ("Remove … to the stopped window?" appearing by itself), the
    search prompt, etc. The wrapper also sets the **terminal title to the
    session's display name** while attached (`CAV_TITLE`): push the old title on
    the xterm title stack (`CSI 22;0t`), set ours (`OSC 0`), pop on the way out
    (`CSI 23;0t`) — terminals without a title stack (tmux) just keep the
    last-set name; the attached session's own stream may retitle mid-session
    (Claude Code does), which cav doesn't fight.
- The footer **status note auto-expires** after `statusTTL` (~6s) — the refresh
  loop clears an unchanged note ("moved … to the stopped window", "renamed", …)
  so moment-feedback doesn't linger as if it were state. Errors persist until
  the user acts.
- **Remove** (`d`): both branches move the session to the **stopped window**, out
  of the main list. With a **live worker** (status from `agents --json`), runs
  `claude stop` (optimistic, reconciled on refresh). With **no** live worker
  (done/complete/error, or sleep-dropped), `claude stop` is a no-op, so cav instead
  **marks it in a cav-local set** (`~/.config/cav/dismissed.json`); `isStopped` then
  keeps it in the stopped window (out of the main list) — visible and resumable
  there, surviving restart — needing only the session id, so it works without a job
  id. Non-destructive: the session stays on disk; undo by editing that file. The
  confirm prompt names which action will run.
- **Remove directory** (`D`): does the `d` action for **every** session in a
  directory at once — the directory selected in the pane, or the highlighted
  session's when on `all` — moving them all to the stopped window
  (`removeOne`, the extracted per-session helper `d` also uses). A confirm
  prompt names the directory and count and warns how many are busy. Fully
  reversible: the whole directory shows up in the stopped window (`s`),
  recoverable with `b` or resume. Nothing on disk is deleted; the real
  directory is never touched. The emptied selection falls back to `all`.
- **Power save** (`x` / `z` / `Z`): stops session **processes** to spare the
  battery — `x` the highlighted session only, `z` every live worker that isn't
  busy ("waiting" counts as idle; it isn't executing), `Z` all of them, busy
  included (the bulk confirm shows the busy count; `x` on a busy session warns
  "it's BUSY — aborts its work", so interrupting work is a knowing choice).
  All confirm (y/n); bulk target counts are computed fresh each frame
  (`killTargets`) so the prompt can't go stale against the continuous refresh,
  while `x` snapshots its target (`pendingKill="one"` + `m.pending`) so a
  refresh reorder can't retarget it. Unlike `d`, the stopped sessions
  **stay in the main pane**: each target gets an `unparked` mark (persisted),
  which overrides the stopped-window classification — they show as ◌ stopped
  in place, and `↵` respawns one where it stands. `x` on a session with no
  live worker just says so. Conversations are kept; this only kills processes.
  Main window only; the daemon's spare-process pool is out of cav's hands
  (it's on-demand and exits when cav does). `killTargets` counts only sessions
  with a real worker (`hasLiveWorker`), not everything `agents --json` lists.
- **Auto-stop** (`autoStop.afterMs`, off by default; `internal/ui/autostop.go`):
  cav stops the worker of a session that has sat idle for that long, exactly
  as `z` would (`claude stop`, `unparked` mark, stays in the main pane as
  ◌ stopped, `↵` respawns). Its state between refreshes is `m.auto`
  (`autoStopState`). It stops **one session per refresh**, and none
  while a stop is still running (`busy`), so every stop is picked
  from fresh data: a session opened and left while a batch is worked through
  is seen. `autoStopTargets` picks a session only when **all** hold: its
  worker's status is exactly `idle` (`idleWorker`; busy or any status cav does
  not know is left alone, while `z` keeps its looser "not busy" rule); its
  last use is old enough; **no terminal is attached**; it has **no background
  work in flight**; it was not just removed with `d` (`m.justStopped`); and
  claude itself names the job (`Session.JobID`, the `jobId` of the worker's
  process record or the `id` field of `agents --json`, must equal the roster's
  job id: a job id guessed from the
  on-disk records can belong to another session when two records share a
  session id). A session waiting for input counts as idle, on purpose. The
  inputs:
  - *Last use* (`idleSince`) = the latest of **when the worker became idle**
    (`Session.StatusSince`, from its process record: exact, with no polling;
    a session without it, listed by the CLI on an older claude, is never
    stopped), `state.json`'s `updatedAt` (it can hold still through a whole
    long turn, so it is not enough alone), the worker's start (a wake resets
    the clock), the last time cav saw the job **in use** (`lastInUse`), and
    the **watch floor** (`floor`). A record with no parsable `updatedAt` is
    never stopped.
  - *In use* (`stampInUse`, `markInUse`): a terminal is attached, or the job
    runs background work. No file tells when those end, only a scan does, and
    what a scan sees end ended somewhere before it, so a
    job in use now **or at the previous refresh** (`wasInUse`) is stamped
    with the handling time. The window therefore runs from the first refresh
    that sees the job free: a poll too long, never too short. cav's own flows
    stamp exactly: `openCurrent` on open, every exit path (attach end,
    popup, pane, scratch) through `steppedOut` (`actionMsg.leftJob`), and a
    stop round that finds its target in use (`autoStopDone`: no refresh may
    ever see that use). A stamp only moves forward. An attach from another
    terminal that starts and ends between two polls, with no round running, is
    never seen at all.
  - *Watch floor*: cav knows who was attached only while it was polling, so
    idle time from before its unbroken watch does not count. `keepWatch` moves
    the floor forward when a cav starts, when two refreshes are further apart
    than `list.idleRefreshMs` + 30s (a suspended cav, a laptop sleep), when a
    refresh **cannot tell** (`watchedJobs` gives no attached set: `claude
    agents` failed, so there are no statuses, the process scan failed, or an
    agents view is open; the header then shows `auto-stop paused: <reason>`
    from `watchErr`), and when a refresh is **stale**: every result carries
    `at` (taken when the listing is in hand; the statuses are never newer
    than it: in event mode they were read from the process records just
    before, and `recheck` reads the record again before a stop) and `done`
    (when the refresh finished), and one handled more than `autoStopMaxAge`
    (5s, plus `list.minRefreshMs`) after `done` is ignored. That happens
    because the refresh
    channel is unbuffered and `tea.ExecProcess` (attach outside tmux, the logs
    pager) blocks the update loop, so the first result after stepping out
    shows the world from before the attach. The age counts from `done`, **not
    from `at`**: on a loaded machine a refresh itself takes 2 to 7 seconds
    (measured at load 30), and counting that made every refresh stale, so
    auto-stop never ran exactly when the machine was slow. Idleness is
    measured against `at`. Both are wall clock only (`Round(0)`): the
    monotonic clock stands still during a laptop sleep and would hide it.
  - *Attached* = a running attach process (`claude.AttachTargets`, one `pgrep`
    per refresh, only when the feature is on).
    `claude attach` takes a job id **or part of a session name**, so the scan
    returns targets, not job ids. An 8-hex id that follows `attach` on the same
    line counts from any binary, with any flags around it (the shell alias adds
    `--model …`). A name counts only when the command runs claude
    (`claudeArgs`: the program is known by its **base name**, `claude` or
    `cli.js` in a claude-code package, so a script that only lives under
    `~/.claude` is not claude. It stands before the `attach`/`agents` word,
    among the first few non-flag words; a later path replaces it only right
    after it, which is a program path with a space, so a path *argument*
    named `…/claude` does not): the text after `attach`,
    its first word, and every word when flags stand among them (`attach
    --model fable <name>`). The scan is `pgrep -fl -U <uid> -d <procSep>`:
    only this user's processes, split by a separator that cannot be in a
    command line, because an argument can hold a newline (cav's own attach
    wrapper is about 25 lines). Ids are read per line, names per process.
    `attachedJobs` maps targets to jobs (`targetsJob`: the
    start of the job or session id, or the daemon name contains the target).
    Every loose match errs toward "attached", which can only keep a session
    alive. If the scan fails the set is unknown (`nil`) and nothing is stopped.
  - *Native agents view*: `claude agents` opens sessions **inside its own
    process**, so no attach process shows which one is on screen. The same
    scan (pattern `" (attach |agents)"`) therefore looks for a claude whose
    subcommand is `agents` (only flags and their values before it) without
    `--json` (that form only prints the list, as cav's own poll does). While
    one runs, `AttachTargets` returns `ErrAgentsView`: nothing is stopped, the
    header says so, and closing the view starts every session's window again.
    A forgotten agents view keeps auto-stop paused: that is the price of not
    stopping a session someone is reading. Two more cases:
    - Stepping out of an attach with `←` turns the attach process into
      `claude agents` for a moment, until cav's watchdog ends it. So a **new**
      view pid counts only if it is still there on a second look
      `agentsViewSettle` (0.5s) later. A pid the last scan confirmed
      (`knownViews`) needs no second look, so an open view does not slow
      every refresh.
    - `←` in a **plain interactive claude** parks that conversation as a job
      and opens the view **inside the same process**: the command line shows
      nothing. Meanwhile the process keeps `parkedJobId` in its record
      `~/.claude/sessions/<pid>.json` (read in the CLI's code, 2.1.332; not
      yet confirmed live). `parkedView` treats such a record as an open view
      when the pid still is that process (`sameStart`: the record's
      `procStart` equals `TZ=UTC ps -o lstart`), so a record left by a crash
      does not pause auto-stop once the pid is gone or reused. The `ps` that
      tells is asked about cav too: when it gives no answer, `AttachTargets`
      returns an error and nothing is stopped.
  - *In flight* = `state.json`'s `inFlight.tasks` (background shells,
    subagents, monitors and scheduled wakeups, all verified). `inFlight.queued`
    is **not** counted: it rests above zero on sessions that do nothing. A
    record with no `inFlight.tasks`, or with one in a shape cav does not know
    (`InFlightKnown` false; 1 of 26 records here), says nothing about
    background work, so that session is never stopped. The field is parsed
    apart from the rest, so an odd shape costs only the count, not the record.
    The count can be **left over**: finished in-process teammates
    stay in it, and a record can keep a count from a process that is gone.
    cav cannot tell that from real work, so it never stops on a count above
    zero, and the row shows why (`autoStopHint`: `N tasks` or `1 task` after
    the age, only with auto-stop on). The name column gives up width for the hint
    (`hintWidth`), and a row too narrow for the whole hint leaves it out.
  While a round runs, the user cannot open its target from this cav
  (`m.auto.target`, see **Open / resume**), and `d` on it wins: `removeOne`
  notes it (`m.auto.removed`) and `autoStopDone` then takes the round's
  keep-here mark away again, however the round ended and whichever message
  came first, so the session ends in the stopped window as the user asked.
  A round is started once per job: `stopping` blocks a repeat for
  `autoStopRetry` (1 min). Right before the stop `autoStopCmd` checks the
  target again (`recheck`): the job record must be unchanged since the
  refresh (same `updatedAt`, nothing in flight), the worker's own process
  record must still say the same worker (`startedAt`, session id) is `idle`
  since the same moment (`listedIdle`, a file read: it starts no claude, so a
  slow machine cannot time it out), and a fresh process scan must show no
  attach. The worker's record is read again because the job record lags: a
  session was seen `busy` for ten minutes with an unchanged job record.
  Only when the check passes does `stopInPlace` save the
  `unparked` mark, through its own `unpark.Load()` store (the file lock makes
  that safe), and then stop the worker: so a target left running never gets a
  mark, and a mark that cannot be saved means no stop. The model picks the
  mark up by `Reload` (in `autoStopDone` and on every refresh, before
  `recompute`), so the session never flickers through the stopped window. Do
  not move the mark back before the check: taking it away again is where
  three review rounds found holes. It only runs while a cav is open.
  `d` on a session that was stopped in place and then resumed still finds its
  `unparked` mark. `removeOne` drops the mark and, unless that alone puts the
  session in the stopped window (`isStopped`), goes on as for any session: a
  live one is stopped, one that lost its worker is dismissed.
- **Fork** (`F`): forks the highlighted session into a new child background session
  that continues its conversation. Pressing `F` first opens the **required name
  step** (prefilled with the parent's name; enter on an empty name refuses, esc
  cancels with nothing created; the parent is snapshotted at keypress like
  `m.pending`). Confirming fires `claude --bg --resume <sid> --fork-session
  --name <typed>` in the parent's cwd, reusing its respawn flags (minus the
  parent's `--name`). The child to parent link is recorded cav-locally
  (`internal/forks`), so `recompute`/`applyForkTree` nests the child **directly
  under its parent**, indented with a `└─` tree branch (per-row `depth`);
  nested children ride with their parent and get no dir/status header of their
  own.
- **Clone** (`C`): same invocation and the same required name step as fork
  (prefilled **`copy-<original>`**), but **independent**: no fork link is
  recorded, so it appears top-level, not nested (`forkedMsg.record`
  distinguishes the two paths). The typed name is passed as `--name` on the
  `--bg` invocation (verified: `--name` takes effect alongside
  `--fork-session`), so it's the real daemon name in the job's respawnFlags,
  not a cav-local rename, and respawns keep it.
- Because forks and clones continue the parent's conversation via `--resume`,
  the child can momentarily surface under the **parent's** inherited name
  before the daemon settles on the typed one; cav **hides it until it appears
  under the typed name** (`pendingClone` jobId to wanted-name, checked by
  `hiddenPendingClone` in `recompute`, retired in the refresh handler once the
  name matches so a later `R`-rename can't re-hide it), then highlights it.
- **Prompts and the cursor.** The cursor is a row. A refresh that sorts the
  list again (a status change moves a session to another bucket) leaves the
  cursor on its row, so a list that is left alone never scrolls by itself.
  One exception: **the session the user opened last keeps the cursor**
  (`m.cameFrom`, a job id, set in `openCurrent`; `keepCursor` in
  `handleRefresh`). Stepping out of a session that then ends its turn and
  moves must not put a neighbor under the cursor: enter goes back into the
  same session. That holds wherever the session goes: to the stopped rows
  at the end when auto-stop stops it (the list then moves to it, which is
  the price), and under a new session id after a `/branch`. The keys
  (`afterKey`): a key that moves nothing (a second `←` after stepping out)
  changes nothing; esc and enter on an empty search prompt (they clear a
  filter or a search) and `o` (it sorts) change the list under the cursor,
  so they take the cursor along; any other key that
  leaves the cursor elsewhere ends the rule (`j`, tab, a letter typed in the
  filter), and so does the first key after cav itself moved the cursor off
  it (a highlight), unless the session is still to show (a resume). A key
  that opens a session sets the rule for that one. When the session leaves the view
  (`d`) the cursor stays on its row. Hiding a fork also keeps the cursor on
  its session. `R` and `L` act on the
  session they were started on (`m.editing`; the labels prompt names it),
  like `d` and `x` (`m.pending`) and `F` and `C` (`m.newParent`). The
  highlight of a new session (`highlightNew`) waits while any prompt is open
  and is given up after `timeouts.commandMs`: enter in the filter opens the
  row under the cursor, and a jump minutes later could land just before a
  `d`. The opens that cav starts by itself (`cav -n -a`, `cav -o`) wait while
  the user's keys go elsewhere (`busyElsewhere`: a prompt, or a session that
  is open from this cav, since inside tmux cav keeps running).
- **Labels** (`L`): free-form, space-separated tags per session, kept cav-locally
  (`internal/labels`, `~/.config/cav/labels.json`; empty input clears). They render
  at the end of the row as `#tag1 #tag2` (`labelSuffix`) and are part of the `/`
  filter haystack (`sessionMatches`: substring + subsequence), so sessions are
  findable by label.
- **Keys:** `↑/↓`/`jk` move · `g/G` top/bottom · `↵`/`→` open (resume from the
  stopped window) · `tab`/`shift+tab` select a directory in the pane (scopes
  the list; `␣` folds a tree node) · `W` create a git worktree · `X` delete the
  selected linked worktree · `n` new (highlights it) · `.` new session **in the directory
  selected in the pane** (on `all`: the launch directory) · `a` new session **in the
  highlighted session's directory** (skips the picker, straight to the name
  step) · `N` new project (new dir) · `R` rename ·
  `L` label (searchable `#tags`) · `F` fork (nests the child under the parent) ·
  `C` clone (independent copy, top-level) · `x` stop the highlighted session's
  process · `z`/`Z` stop idle/all session
  processes (power save; they stay in the main pane, `↵` respawns) ·
  `d` remove · `D` remove every session in the selected directory (to the
  stopped window, reversible) · `b` bring back (a
  stopped session to the main pane) · `l` logs ·
  `o` group (cycle dir→status / status→dir / recently-entered / alphabetical) ·
  `s` stopped-window toggle · `p` preview · `^u`/`^d` scroll preview ·
  `pgup`/`pgdn` first/last session · `^↑`/`^↓` jump 5 (macOS terminals own ⌘,
  so cmd+arrows can't reach a TUI; remap ⌘↑/⌘↓ to ESC[1;5A / ESC[1;5B in the
  terminal to use them) · `/` filter (metadata; **live** — type to narrow, by
  substring across name/labels/cwd/status, plus subsequence on name/labels/dir
  unless `list.fuzzyFilter` is off (`sessionMatches`); the dir/status grouping
  is kept), `↑/↓` (or `ctrl+j/k`)
  move the selection without leaving the prompt, `↵` opens the selected session
  directly while `tab` just confirms the filter and stays in the list (shift+enter
  isn't detectable in bubbletea v1), and it starts empty each time — or run
  `cav <term>` on the CLI to open with the filter already applied) · `f` search
  (transcript content) · `esc` clear · `r` refresh now (a full one, with
  `claude agents`) · `q` quit.
- **CLI:** `cav` (everything) · `cav <term>` (pre-filtered) · `cav -o <name>`
  (`--open`: resolve `<name>` against display names — renames included,
  case-insensitive; exact match, else unique prefix, else unique substring
  (`resolveByName`), and **open that session** on the first refresh
  (`openNamed`). The wait starts with that refresh and ends after
  `timeouts.commandMs` with a note: while a prompt or another session is
  open, or while no session is listed at all, the one-second tick tries
  again. A session the user opened by hand meanwhile is not opened a second
  time. When the session lives outside the directory cav starts in, the
  selection goes to `all` first. The open is exactly
  like pressing `↵` on it: respawn if stopped, watchdog, title, and stepping
  out lands back in cav with it highlighted. No or many matches → the list
  opens with the filter pre-set to `<name>` and a status note, with the
  matches on the screen (all directories when one lives outside the
  selected one, the stopped window when all of them are stopped, and the
  note counts the matches that are in the other window), so
  you're one keystroke from done. `-h`/`--help` prints usage; `-o` with no name exits 2.)
  · `cav -n <name> [-a]` (`--new`: create a session **in the current dir** at
  startup — Init fires `createCmd` alongside the first refresh; the session is
  highlighted once it registers, exactly like the TUI `n`. The name is
  **required** (`-n` without one exits 2, like every create path). With
  `-a`/`--attach` the session is highlighted when it is listed and opened
  once it is in the live set (`openNew`). A job is listed from its job record
  before its worker runs, and opening it then would take the respawn path on a
  worker that is starting. The flag travels with the create it belongs to
  (`createdMsg.attach`), so a failed create arms nothing and a later `n`
  never attaches. The wait ends after `timeouts.commandMs` with a footer
  note, and when the user opens the session by hand. The one-second tick
  runs while `-a` waits and ends the wait on time; a worker that shows later
  is not opened. The note gives the reason (`notOpenedNote`): the session
  did not show up, did not start, started too late, runs but is hidden by a
  filter or the directory selection, or a prompt or another session was open
  when the wait ended. It names the enter key only when the cursor is on the
  session, and tells when cav could not read the job id that `claude --bg`
  printed. While the user's keys go elsewhere (`busyElsewhere`) the open
  waits, so they cannot go to the new session.
  Stepping out
  lands back in cav with it highlighted. `-a` anywhere among the args; `-a`
  without `-n` exits 2. No initial-prompt flag — the session starts idle.)

## Config files

- `~/.config/cav/config.json` — **all of cav's tunables** (`internal/config`).
  Entirely optional and every key is optional: with no file, cav behaves exactly
  as it did when these were compile-time constants (a regression test asserts the
  rendered frame is byte-identical), so the file only needs the knobs you change.
  Values are validated and clamped; anything rejected keeps its default and is
  named in a footer warning — a malformed file never blocks startup, since a
  stray comma shouldn't lock you out of a TUI. Loaded once at startup.

  | key | default | what it does |
  |---|---|---|
  | `projectRoot` | `~/go/src/github.com/omeryahud` | where `N` creates projects — and the only place it may (`validProjectPath`). `~`/`$VAR` expanded; must be absolute |
  | `claudeBin` | `claude` | the claude executable (`$CLAUDE_BIN` still overrides it) |
  | `newSession.model` | `claude-fable-5-1` | `--model` passed on every cav-created session (`n`/`N`/`cav -n`); `""` = don't pass. The full model ID — the CLI rejects short `fable-5-1`-style aliases on this account |
  | `newSession.effort` | `max` | `--effort` likewise (low\|medium\|high\|xhigh\|max; `""` = don't pass) |
  | `preview.minWidth` | 100 | hide the preview pane below this terminal width |
  | `preview.widthPercent` | 50 | pane width as a % of the terminal (10–90) |
  | `preview.emuCols` / `emuRows` | 220 / 64 | emulated terminal size for a live session's screen (floors) |
  | `preview.maxLogBytes` | 262144 | cap on trailing `claude logs` output emulated |
  | `preview.refreshMs` | 2000 | throttle between background preview reloads while the user is active (away: `list.idleRefreshMs`) |
  | `preview.markdownStyle` | `dark` | glamour style for the non-live transcript view |
  | `preview.startOn` | `false` | show the preview pane on startup (`p` toggles it any time) |
  | `list.nameColMax` | 50 | name-column cap **when the preview is on** (off = fit the longest name) |
  | `list.nameColReserve` | 18 | columns kept for the status/age columns |
  | `list.statusTTLMs` | 6000 | how long a footer note lingers |
  | `list.minRefreshMs` | 250 | event mode: the wait after a file event before the refresh, so one write (several events) starts one refresh. Polling mode: the floor between polls |
  | `list.safetyPollMs` | 60000 | event mode: how often `claude agents` still runs as a cross-check, and the longest wait between refreshes (min 5000) |
  | `list.idleAfterMs` | 60000 | no keypress for this long means the user is away. Polling mode (no process records): the poll backs off. Both modes: the preview reloads every `list.idleRefreshMs`. `0` turns both off: with the preview open, `claude logs` then starts every `preview.refreshMs` for ever |
  | `list.idleRefreshMs` | 10000 | polling mode: poll interval while idle (`zzz` in the header). Event mode: the longest wait between refreshes while auto-stop is on. Both modes: how often the preview reloads while the user is away |
  | `list.grouping` | `status-dir` | startup grouping: `dir-status`\|`status-dir`\|`recent`\|`alphabetical` (`o` cycles from there) |
  | `list.fuzzyFilter` | `true` | `/` also matches by subsequence (fuzzy); `false` = substring only |
  | `picker.maxDepth` | 8 | how deep the dir-picker walk descends |
  | `timeouts.commandMs` | 25000 | one-shot claude invocations (create/fork/clone) |
  | `attach.tmuxScratch` | `true` | inside tmux, open sessions without suspending cav (instant ← return) |
  | `attach.tmuxStyle` | `popup` | scratch flavor: `popup` (floating over cav) \| `pane` (split in the same window) \| `switch` (separate session) |
  | `attach.popupWidth` / `popupHeight` | `100%` | popup size (tmux size specs) |
  | `attach.paneSize` | `75%` | the session pane's share of the window (`pane` style) |
  | `attach.paneZoom` | `false` | zoom the session pane on open (fullscreen; `prefix+z` reveals the split) |
  | `dirPane.widthPercent` | `25` | width of the directory pane on the left (10 to 50); `0` hides it |
  | `dirPane.startCollapsed` | `false` | fold every repo's children on startup (`space` expands) |
  | `autoStop.afterMs` | `0` | stop the process of a session idle this long (min 10000; `0` = off). See **Auto-stop** |
  | `colors.*` | see below | the palette, by role |

  **Colors** take an ANSI 256 index (`42`) or a hex string (`"#5fd700"`); text
  attributes (bold/italic/faint) stay in code. Roles: `running` `waiting`
  `error` `complete` `idle` `idleHeader` `dim` `help` `name` `accent`
  `dirHeader` `dirPath` `statusHeader` `titleFg` `titleBg` `selectionBg`
  `userLabel` `assistantLabel`, plus the **row background tints** `runningBg`
  `waitingBg` `completeBg` `errorBg` — subtle full-row hues behind the
  noteworthy status buckets (idle/stopped rows stay plain; the selection bar
  always wins). An explicit `""` turns an individual tint off. A role drives both a status dot and its bucket
  header, so the two can't drift apart (`applyPalette` in `view.go` rebuilds
  every style from it). Roles are independent even where defaults coincide
  (`idle`/`dim` are both 244), so retheming one never disturbs another.
- `~/.config/cav/names.json` — cav-local rename overrides (the `claude` CLI has
  no rename verb and the daemon name isn't writable, so renames are cav-only).
- `~/.config/cav/labels.json` — cav-local per-session labels (`L`; space-separated
  tags, shown as `#tag` on the row, matched by the `/` filter).
- `~/.config/cav/dismissed.json` — cav-local set of session IDs removed with `d`
  (those with no live worker). Non-destructive: they stay on disk and move to the
  **stopped window** (out of the main list) — still visible and resumable there;
  undo by editing this file.
- `~/.config/cav/forks.json` — cav-local fork tree (forked child's jobId → parent
  sessionId) so children nest under their parent in the list; undo by editing it.
- `~/.config/cav/unparked.json` — cav-local set of stopped session IDs brought back
  to the main pane with `b` (overrides the stopped-window classification). Also
  set by `x`/`z`/`Z` and auto-stop. Each refresh reloads it when its mtime
  changed (`Store.Reload`), and the file is watched, so a change by another
  cav starts a refresh: several open cavs agree at once on which stopped
  sessions stay in the main pane. `Add`/`Remove` take a lock every cav honors
  (`flock` on `unparked.json.lock`), read the file again, change it, and write
  through a temp file and a rename, so one cav does not drop another's marks
  and nobody reads a half-written file.
- `~/.config/cav/entered.json` — sessionId → when you last opened that session from
  cav (unix ms), stamped on open and loaded at startup; backs the `o`
  recently-entered order. Nothing on disk records this, so it's cav-only.
- `~/.config/cav/seen.json` — auto-populated cache of the last name seen per
  session (loaded on startup), so names don't blank to the short id on a transient
  daemon drop or a fresh launch. Distinct from names.json (user renames).
- `~/.config/cav/roots.txt` — optional roots for the new-session dir picker
  (one path per line, `#` comments, `~` expansion). If absent, common dev dirs
  are auto-detected (`~/go/src`, `~/src`, `~/dev`, `~/projects`, ...).

The dir picker uses a native Go walk (depth-capped, noise dirs pruned), no `fd`.
Beyond cav's own roots it also walks the **`cdf` roots** in `~/.config/cdfpaths.txt`
(or `$CDFPATHS_FILE`) — same one-path-per-line format — so the picker offers the
same directories as the `cdf` command, **except `$HOME` itself**: `cdf` walks home
lazily with `fd`, but cav's eager walk of all of `$HOME` is far too slow/large
(~120k dirs here).

Every create flow runs through a small wizard: **session name, then an initial
prompt**. The name is **required** on every path (`handleNewNameKey`: enter on
an empty name refuses with a footer hint, esc cancels the creation); the
prompt is optional (empty = idle). The session is then created and
**highlighted in the list** (cursor moves to it) rather than attached:
- `n` (new session): fuzzy-pick an existing directory, then name, then prompt.
- `a` (new session **here**): like `n` but the directory is the highlighted
  session's cwd, so the picker is skipped.
- `.` (new session in the **selected directory**): like `a` but the directory
  is the one selected in the pane; on `all` it is where cav itself was
  started (`Options.LaunchDir`). The name step's placeholder names the target.
- `N` (**new project**): type a name, cav makes `<projectRoot>/<name>`
  (`config.json`'s `projectRoot`, default `~/go/src/github.com/omeryahud`),
  then session name (prefilled with that dir's name), then prompt.
- `F`/`C` (fork/clone): name only, no prompt step; see their bullets above.

`claude.Create` parses the new job id out of `claude --bg`'s output
(`backgrounded · <id> …`); a new session registers with the daemon
asynchronously, so cav stashes that id (`selectJobID`) and moves the cursor to
the session once it is listed (`highlightNew`: at once when a refresh already
listed it before `claude --bg` returned, else at the refresh its files start).
(`--bg` ignores `--session-id`, so we can't choose the id ourselves.)
Every cav-created session is launched with an **explicit model/effort**
(`createArgs`: `--model claude-fable-5-1 --effort max` by default, `newSession.*` in
config.json; `""` omits the flag). Because they land in the job's respawnFlags,
respawns keep them and forks/clones (which reuse the parent's flags) inherit
them — cav never adds model/effort of its own on the fork/clone path.

claude refuses an untrusted workspace ("Workspace not trusted"), which a fresh
git worktree or repo is. Trust is recorded per directory in `~/.claude.json` at
`.projects[<dir>].hasTrustDialogAccepted`; there is no CLI to set it. So the
create paths (`Create`, `Fork`) **and the open path** (`openCurrent` before
attach/respawn) call `claude.EnsureTrustedWorkspace(cwd)` first
(`internal/claude/trust.go`). It trusts **two** directories, because the two
operations check trust at different places: `claude --bg` checks the cwd (the
worktree for a worktree session), while **waking/respawning** a background
session checks the repo's **main checkout** (`MainRoot(cwd)`; the wake error
names the repo root, not the worktree). `EnsureTrusted` writes the flag,
editing only the touched project entries in one write, and is a no-op for
already-trusted dirs or a missing/unparsable file. (The plain print/non-TTY
trust skip does not apply to `--bg`, and only git workspaces hit the gate.)

## Conventions

- Keep `go vet ./...` clean and the build green before claiming done.
- All `claude`-CLI and on-disk-state access goes through `internal/claude` — keep
  it there.
- `Date.now`-style nondeterminism is fine here (normal Go binary, not a sandbox).
- Override the claude binary for testing with `$CLAUDE_BIN` (it wins over
  `config.json`'s `claudeBin`, so a one-off override needs no file edit).
- Tests never touch real state: `TestMain` in `internal/ui` and
  `internal/claude` points `HOME` and `CLAUDE_BIN` at paths that do not
  exist and clears `XDG_CONFIG_HOME` (the ui one also hides the real tmux
  server). A test that needs a home or a claude makes its own.
- Tunables belong in `internal/config`, not as new constants — and their
  defaults must preserve current behavior, since a missing config.json is
  expected to render identically.
