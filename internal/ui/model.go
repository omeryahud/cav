// Package ui implements the cav bubbletea terminal interface.
package ui

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/omeryahud/cav/internal/claude"
	"github.com/omeryahud/cav/internal/config"
	"github.com/omeryahud/cav/internal/dirs"
	"github.com/omeryahud/cav/internal/dismiss"
	"github.com/omeryahud/cav/internal/entered"
	"github.com/omeryahud/cav/internal/forks"
	"github.com/omeryahud/cav/internal/labels"
	"github.com/omeryahud/cav/internal/names"
	"github.com/omeryahud/cav/internal/preview"
	"github.com/omeryahud/cav/internal/search"
	"github.com/omeryahud/cav/internal/seen"
	"github.com/omeryahud/cav/internal/termview"
	"github.com/omeryahud/cav/internal/unpark"
)

// Every knob these once hard-coded now lives in config (~/.config/cav/config.json);
// the defaults there are exactly the values that used to sit here.

// grouping is how the session list is organized; the o key cycles through these
// in order.
type grouping int

const (
	groupNone      grouping = iota // ungrouped: a flat alphabetical list
	groupDirStatus                 // by cwd, then status (the default)
	groupStatusDir                 // by status, then cwd
	groupRecent                    // ungrouped: a flat list, most recently entered first
)

// grouped reports whether the mode draws dir/status headers; the flat modes
// (alphabetical, recently-entered) render as a plain list.
func (g grouping) grouped() bool { return g == groupDirStatus || g == groupStatusDir }

// groupingFromConfig maps config.json's list.grouping value onto a mode.
// Config validation guarantees one of these strings; default to status-dir.
func groupingFromConfig(v string) grouping {
	switch v {
	case "dir-status":
		return groupDirStatus
	case "recent":
		return groupRecent
	case "alphabetical":
		return groupNone
	default:
		return groupStatusDir
	}
}

// createKind is which creation flow the name wizard belongs to. Every flow
// requires a name before anything is created.
type createKind int

const (
	kindDir      createKind = iota // n or a: session in an existing directory
	kindProject                    // N: session in a new directory under projectRoot
	kindFork                       // F: child session nested under the parent
	kindClone                      // C: independent copy of the parent
	kindWorktree                   // W: create a git worktree (no session)
)

type mode int

const (
	modeList mode = iota
	modeFilter
	modeSearch
	modeNew
	modeConfirm
	modeRename
	modeLabel
	modePickDir
	modeNewProject
	modeNewName
)

// messages
type (
	refreshResult struct {
		sessions    []claude.Session
		roster      claude.Roster
		states      map[string]string
		live        map[string]bool // sessionIds with a live daemon worker (vs on-disk only)
		otherCavs   int             // other running cav processes (forgotten instances burn polls)
		repoOf      map[string]string
		worktrees   map[string][]claude.Worktree
		workers     map[string]workerActivity // sessionId -> its live worker's activity
		attached    map[string]bool           // job ids with a terminal attached; nil = unknown
		watchErr    error                     // why auto-stop cannot trust this refresh (set only when it asked)
		at          time.Time                 // when the session statuses were read
		done        time.Time                 // when the refresh finished
		fromRecords bool                      // the live sessions came from claude's process records, with no CLI call
		noListing   bool                      // the last `claude agents` failed: cav does not know what the daemon lists
		events      bool                      // file events drive the refreshes (no polling)
	}
	errMsg    struct{ err error }
	actionMsg struct {
		note    string
		err     error
		leftJob string // job id the user just stepped out of (starts its auto-stop window again)
	}
	searchDoneMsg struct {
		q   string
		ids map[string]bool
	}
	dirsMsg    []string
	previewMsg struct {
		id   string
		text string // markdown rendered to ANSI at load time
	}
	// createdMsg follows a session create: the UI highlights the new session
	// once it is listed, found by its job id.
	createdMsg struct {
		jobID  string
		label  string
		attach bool      // `cav -n -a`: open it once its worker runs
		at     time.Time // when claude returned: the message can wait behind an attach outside tmux
	}
	// forkedMsg follows F (fork) or C (clone) — both spawn a new bg session
	// continuing parentSID's conversation. record distinguishes them: a fork
	// records childJobID -> parentSID in the fork store (nests under the parent);
	// a clone records nothing, so the new session stays top-level. Either way the
	// new session is highlighted once it appears.
	forkedMsg struct {
		childJobID string
		parentSID  string
		label      string
		cloneName  string    // clone only: the intended "copy-…" name ("" for a fork)
		record     bool      // true = fork (nest); false = clone (independent)
		at         time.Time // when claude returned, as in createdMsg
	}
	// worktreeAddedMsg follows W: a git worktree was created at path.
	worktreeAddedMsg struct {
		path   string
		repo   string
		branch string
	}
	// worktreeRemovedMsg follows X: the git worktree at path was removed.
	worktreeRemovedMsg struct {
		path string
		repo string
	}
)

// worktreeChange is a worktree that W made or X removed. A refresh that
// started before the change does not know of it yet.
type worktreeChange struct {
	repo, path, branch string
	added              bool
	until              time.Time
}

// Model is the cav application state.
type Model struct {
	all            []claude.Session          // full list in display order
	view           []claude.Session          // filtered/searched subset shown
	roster         claude.Roster             // sessionId -> job id (attachable iff present)
	states         map[string]string         // sessionId -> job lifecycle state (working/done/blocked)
	live           map[string]bool           // sessionId -> the daemon lists it, with a process or not (see attachesBare)
	names          *names.Store              // cav-local display-name overrides
	labels         *labels.Store             // cav-local searchable labels (L), shown as #tag on the row
	dismissed      *dismiss.Store            // cav-local set of sessions hidden with d (survives restart)
	forks          *forks.Store              // cav-local child-jobId -> parent-sessionId (fork tree)
	unparked       *unpark.Store             // cav-local session IDs brought back to the main pane (b)
	entered        *entered.Store            // cav-local sessionId -> last time it was opened (backs the recently-entered sort)
	depth          map[string]int            // sessionId -> fork-tree depth (0 = top-level), set by recompute
	ghostParent    map[string]claude.Session // (stopped view) first child of a ghost group -> its active parent, shown as a faint context row
	groupMode      grouping                  // none (alphabetical) | dir→status | status→dir | recent (o cycles)
	groupDefault   grouping                  // configured startup mode; the header flags any other mode
	stoppedView    bool                      // true: showing the stopped-sessions window (s toggles)
	justStopped    map[string]bool           // just stopped from the main window; kept in the stopped window until reconciled
	auto           autoStopState             // what auto-stop keeps between refreshes
	eventMode      bool                      // file events drive the refreshes: there is no poll to nap
	ticking        bool                      // the one-second tick is running (see Update)
	cfg            config.Config             // settings from ~/.config/cav/config.json (defaults when absent)
	seen           *seen.Store               // persisted cache: sessionId -> last name seen (survives restart + transient drops)
	cursor         int
	mode           mode
	input          textinput.Model
	filter         string                       // active metadata filter
	matchIDs       map[string]bool              // active deep-search result set (nil = inactive)
	newCWD         string                       // cwd for a pending new session
	newName        string                       // session name entered in the create wizard
	newKind        createKind                   // which create flow the wizard is running (n/a, N, F, C)
	newParent      *claude.Session              // fork/clone source, snapshotted at keypress like m.pending
	wtRepo, wtBase string                       // W: repo root and base branch for the pending worktree
	launchDir      string                       // directory cav was started from (. creates here)
	dirSel         string                       // cwd selected in the directory pane; "" = all
	dirIdx         int                          // remembered visible-row of the selection (survives a node briefly dropping out)
	dirCollapsed   map[string]bool              // tree nodes folded closed in the directory pane
	repoOf         map[string]string            // session cwd -> its git repo root ("" = not a repo)
	worktrees      map[string][]claude.Worktree // repo root -> its git worktrees
	startupLayout  bool                         // one-shot on the first refresh: fold the tree if configured, then reveal the launch directory
	selectJobID    string                       // job id of a just-created session to highlight once it appears
	selectBy       time.Time                    // when cav stops waiting to highlight it: a late jump would surprise
	editing        string                       // session id that R or L was started on: the prompt acts on it, not on the cursor row
	openSessions   int                          // sessions open from this cav now (inside tmux cav keeps running)
	cameFrom       string                       // job the user opened last: it keeps the cursor until the user moves off it
	openJobs       map[string]int               // job id -> how often it is open from this cav now
	noListing      bool                         // the last listing failed: what the daemon lists is not known
	wtChange       worktreeChange               // what W or X just did, kept until a refresh shows the same
	pendingClone   map[string]string            // jobId -> intended "copy-…" name; the clone stays hidden until it appears under it
	pending        *claude.Session              // session awaiting delete confirmation
	pendingKill    string                       // bulk power-save awaiting confirmation: "idle" (z) or "all" (Z)
	pendingDir     string                       // cwd whose whole directory is awaiting bulk-remove confirmation (D)
	pendingWT      dirNode                      // linked worktree awaiting delete confirmation (X); path "" = none
	autoOpen       string                       // session name from `cav -o`; opened once the list has sessions and nothing is in the way
	autoOpenBy     time.Time                    // when cav stops waiting to open it
	initNewDir     string                       // `cav -n`: create a session here at startup ("" = off)
	initNewName    string                       // optional name for the -n session
	attachNew      bool                         // `-a`: the -n create carries it to its createdMsg
	attachJob      string                       // `-a`: the new job, opened once its worker runs
	attachBy       time.Time                    // when cav stops waiting for that worker

	// new-session directory picker
	pickAll []string
	pickHit []string
	pickCur int

	// preview pane
	previewOn     bool
	prevCache     map[string]string // sessionId -> markdown-rendered recent conversation
	prevReq       map[string]bool   // sessionId -> preview load requested
	previewScroll int               // preview lines scrolled up from the bottom (0 = latest)
	scrollFor     string            // sessionId previewScroll applies to (reset when selection changes)
	prevAt        time.Time         // last preview (re)load time, to throttle background reloads

	refreshes chan refreshResult // continuous background refresh results (see refreshLoop)
	quit      chan struct{}      // closed to end the refresh loop (tests; cav itself just exits)
	loopDone  chan struct{}      // closed when the refresh loop has ended
	act       *activity          // last-keypress tracker driving the idle poll backoff

	otherCavs  int // other cav processes seen by the last refresh (header warning)
	status     string
	statusPrev string    // last status seen by the refresh loop (expiry tracking)
	statusSeen time.Time // when statusPrev was first seen (expires after statusTTL)
	err        error
	width      int
	height     int
}

// Options is what the cav CLI asks of the session (all fields optional).
type Options struct {
	Filter    string // `cav <term>`: pre-apply the / metadata filter
	Open      string // `cav -o <name>`: open that session on the first refresh
	NewInDir  string // `cav -n`: create a session in this directory at startup
	NewName   string // optional name for the -n session
	AttachNew bool   // `-a`: open the -n session once its worker runs
	LaunchDir string // where cav was started: focused in the dir pane, target of the . key
}

// New constructs the initial model from the CLI options.
func New(opts Options) (*Model, error) {
	ti := textinput.New()
	ti.Prompt = ""
	ti.CharLimit = 512
	ti.Width = 60
	// A bad config never blocks startup: Load always returns a usable Config, and
	// the problem is surfaced in the footer instead (see cfgErr below).
	cfg, cfgErr := config.Load()
	claude.SetBin(cfg.ClaudeBin)
	applyPalette(cfg.Colors)
	return &Model{
		cfg:           cfg,
		err:           cfgErr,
		filter:        opts.Filter,
		autoOpen:      opts.Open,
		initNewDir:    opts.NewInDir,
		initNewName:   opts.NewName,
		attachNew:     opts.AttachNew,
		launchDir:     opts.LaunchDir,
		dirSel:        opts.LaunchDir,
		startupLayout: true,
		names:         names.Load(),
		labels:        labels.Load(),
		dismissed:     dismiss.Load(),
		forks:         forks.Load(),
		unparked:      unpark.Load(),
		entered:       entered.Load(),
		input:         ti,
		mode:          modeList,
		groupMode:     groupingFromConfig(cfg.List.Grouping),
		groupDefault:  groupingFromConfig(cfg.List.Grouping),
		previewOn:     cfg.Preview.StartOn,
		prevCache:     map[string]string{},
		prevReq:       map[string]bool{},
		states:        map[string]string{},
		justStopped:   map[string]bool{},
		auto:          newAutoStopState(),
		pendingClone:  map[string]string{},
		seen:          seen.Load(),
	}, nil
}

// Init starts the background refresh loop and the wait for its results, and
// for `cav -n` the session create.
func (m *Model) Init() tea.Cmd {
	m.refreshes = make(chan refreshResult)
	m.act = newActivity()
	m.quit, m.loopDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(m.loopDone)
		refreshLoop(m.quit, m.refreshes, m.cfg.List, m.act, m.launchDir, m.cfg.AutoStop.After > 0)
	}()
	return tea.Batch(waitRefresh(m.refreshes), m.startupCreate())
}

// startupCreate is the create of `cav -n`, nil without it. `-a` goes with it.
func (m *Model) startupCreate() tea.Cmd {
	if m.initNewDir == "" {
		return nil
	}
	return createCmd(m.initNewDir, m.initNewName, "", m.cfg.NewSession, m.cfg.Timeouts.Command, m.attachNew)
}

// ---- commands ----

// doRefresh merges the session sources. launchDir is resolved to its repo along
// with the session cwds so the pane can show it even when it has no sessions.
func doRefresh(src *sessionSource, launchDir string, watchAttached bool) refreshResult {
	live, fromRecords, listErr := src.list() // on an error, still show the durable on-disk jobs
	// Wall clock only: the monotonic clock stands still while the laptop sleeps,
	// which would hide a sleep from the age and gap checks in keepWatch.
	at := time.Now().Round(0)
	daemon := claude.LoadRoster()
	jobRecs := claude.ScanJobs()
	// sessionId -> jobId from on-disk job dirs. The daemon roster is authoritative
	// (it has the CURRENT id after a /branch) but is often incomplete — it lists
	// only some live workers — so this fills the gaps, keeping every session with a
	// job dir attachable instead of "not registered with the daemon".
	jobByS := map[string]string{}
	wtByS := map[string]string{} // sessionId -> worktree path (where a worktree session really runs)
	for _, j := range jobRecs {
		if _, ok := jobByS[j.SessionID]; !ok {
			jobByS[j.SessionID] = j.JobID
		}
		if j.WorktreePath != "" {
			if _, ok := wtByS[j.SessionID]; !ok {
				wtByS[j.SessionID] = j.WorktreePath
			}
		}
	}

	roster := claude.Roster{}
	states := map[string]string{}
	seen := map[string]bool{}
	liveJobs := map[string]bool{}
	liveSet := map[string]bool{} // sessionIds the daemon lists, with a process or not
	var sessions []claude.Session

	// 1) Live sessions: the job id comes from the listing when claude gives it,
	//    else from the daemon roster (current even after a /branch; state.json can lag).
	for _, s := range live {
		if s.Kind == "interactive" {
			// cav manages background sessions. Interactive workers (a `!` bash
			// command, an agent-mode/stream-json child, or a plain `claude` REPL)
			// aren't nameable, statusable, or attachable here — they're noise.
			continue
		}
		sessions = append(sessions, s)
		seen[s.SessionID] = true
		liveSet[s.SessionID] = true
		jid := s.JobID
		if jid == "" {
			jid = daemon[s.SessionID]
		}
		if jid == "" {
			jid = jobByS[s.SessionID] // roster gap → fall back to the on-disk job dir
		}
		if jid != "" {
			roster[s.SessionID] = jid
			states[s.SessionID] = claude.JobState(jid)
			liveJobs[jid] = true
		}
	}

	// 2) On-disk jobs the daemon isn't currently serving (stopped, or dropped
	//    after a laptop sleep). Dedup by sessionId and by job id — a branched
	//    session shares its job with a live one, so skip that stale record.
	//    No age window: every session stays visible until the user hides it with
	//    d (which moves it to the stopped window), so nothing silently disappears.
	for _, j := range jobRecs {
		if seen[j.SessionID] || liveJobs[j.JobID] {
			continue
		}
		sessions = append(sessions, claude.Session{
			SessionID: j.SessionID,
			CWD:       j.CWD,
			Name:      j.Name,
			Kind:      "background",
			StartedAt: j.UpdatedAt.UnixMilli(),
		})
		roster[j.SessionID] = j.JobID
		states[j.SessionID] = j.State
		seen[j.SessionID] = true
	}

	// A worktree session's real directory is its worktreePath. The live daemon
	// reports it while the session runs but falls back to the repo base once the
	// session is done, so use the on-disk worktreePath for both live and on-disk
	// sessions, or a done worktree session would jump to the repo root.
	applyWorktreePaths(sessions, wtByS)

	cwds := make([]string, 0, len(sessions)+1)
	for _, s := range sessions {
		if s.CWD != "" { // git would resolve "" to cav's own directory
			cwds = append(cwds, s.CWD)
		}
	}
	if launchDir != "" {
		cwds = append(cwds, launchDir)
	}
	repoOf, worktrees := scanWorktrees(cwds)
	rr := refreshResult{sessions: sessions, roster: roster, states: states, live: liveSet,
		otherCavs: countOtherCavs(), repoOf: repoOf, worktrees: worktrees,
		workers: workerActivities(sessions, roster, jobRecs), at: at, fromRecords: fromRecords, noListing: src.failed}
	if watchAttached {
		rr.attached, rr.watchErr = watchedJobs(listErr, sessions, roster)
	}
	rr.done = time.Now().Round(0)
	return rr
}

// Worktree discovery is cached and throttled: a resolved cwd's repo root never
// changes, and `git worktree list` per repo is heavier, so it reruns at most
// every 15s (repos new since the last scan are filled in immediately, and cwds
// that came back empty are retried on the next full scan). The refresh loop is
// single-goroutine, so these package vars need no lock. mainRootFn/worktreesFn
// are indirections the tests replace.
var (
	cwdRepoCache = map[string]string{}
	wtCache      = map[string][]claude.Worktree{}
	wtScanAt     time.Time

	mainRootFn      = claude.MainRoot
	worktreesFn     = claude.Worktrees
	otherCavsFn     = claude.OtherCavs
	defaultBranchFn = claude.DefaultBranch
)

// gitBudget is how long each half of the git scan of one refresh may take.
// Tests shorten it.
var gitBudget = 5 * time.Second

// wtScanShort: the last scan ran out of budget and the tree can lack rows, so
// the next refresh comes after scanRetry, which is before the next full scan.
var (
	wtScanShort bool
	scanRetry   = 2 * time.Second
)

// rescanWorktrees asks the next refresh for a full worktree scan: W or X
// changed the worktrees.
var rescanWorktrees atomic.Bool

// applyWorktreePaths rewrites each session's CWD to its worktree path when one
// is known, so a worktree session nests under its worktree no matter whether
// its cwd came from the live daemon or the on-disk record.
func applyWorktreePaths(sessions []claude.Session, wtByS map[string]string) {
	for i := range sessions {
		if wp := wtByS[sessions[i].SessionID]; wp != "" {
			sessions[i].CWD = wp
		}
	}
}

func scanWorktrees(cwds []string) (map[string]string, map[string][]claude.Worktree) {
	full := rescanWorktrees.Swap(false) || time.Since(wtScanAt) > 15*time.Second
	if full {
		wtScanAt = time.Now()
	}
	repoOf, short := reposOf(cwds, full, gitTimer())
	wts, alsoShort := worktreesOf(repoOf, full, gitTimer())
	wtCache, wtScanShort = wts, short || alsoShort
	return repoOf, maps.Clone(wtCache) // the model changes its copy on W and X
}

// gitTimer tells when one half of the git scan has used its budget: past it
// that half asks no more. Each half has its own, so neither starves the other.
func gitTimer() (late func() bool) {
	start := time.Now()
	return func() bool { return time.Since(start) > gitBudget }
}

// reposOf maps each cwd to its repo's main checkout, so all worktrees of a
// repo group together. It is "" for a cwd that is in no repo. short tells
// that the budget ended before every new cwd was asked about.
func reposOf(cwds []string, full bool, late func() bool) (repoOf map[string]string, short bool) {
	var again []string
	seen := map[string]bool{} // several sessions share a cwd: git is asked once for it
	for _, cwd := range cwds {
		if seen[cwd] {
			continue
		}
		seen[cwd] = true
		switch r, known := cwdRepoCache[cwd]; {
		case !known && late():
			short = true
		case !known:
			cwdRepoCache[cwd] = mainRootFn(cwd)
		case r == "" && full:
			// An empty answer can be a git that failed for a moment (right
			// after a laptop restart), so a full scan asks again.
			again = append(again, cwd)
		}
	}
	// Asked last: one of these can be a directory where git hangs for good.
	for _, cwd := range again {
		if !late() {
			cwdRepoCache[cwd] = mainRootFn(cwd)
		}
	}
	repoOf = make(map[string]string, len(cwds))
	for _, cwd := range cwds {
		repoOf[cwd] = cwdRepoCache[cwd]
	}
	return repoOf, short
}

// worktreesOf lists the worktrees of each repo. No answer from git is not "no
// worktrees": the ones cav knows are kept. short tells that the budget ended
// before every new repo was asked about.
func worktreesOf(repoOf map[string]string, full bool, late func() bool) (out map[string][]claude.Worktree, short bool) {
	out = map[string][]claude.Worktree{}
	for _, r := range slices.Compact(slices.Sorted(maps.Values(repoOf))) {
		cached, known := wtCache[r]
		ask := r != "" && (full || !known)
		if ask && late() {
			ask, short = false, short || !known
		}
		if ask {
			if wts, ok := worktreesFn(r); ok {
				out[r] = wts
				continue
			}
		}
		// A new repo that gave no answer is known from now on, with no
		// worktrees: asked again at every refresh it could keep the others out.
		if known || ask {
			out[r] = cached
		}
	}
	return out, short
}

// activity tracks the last user input, shared between the update loop (which
// stamps it on every keypress) and refreshLoop (which reads it to decide
// whether to back off). wake interrupts an in-progress idle sleep so the first
// key after a nap gets a refresh immediately, not up to idleRefresh later.
type activity struct {
	last    atomic.Int64 // unix ms of the last user keypress
	wake    chan struct{}
	refresh chan struct{} // the user asked for a refresh (r)
	again   chan struct{} // cav changed something no watched file shows (a worktree)
}

func newActivity() *activity {
	a := &activity{wake: make(chan struct{}, 1), refresh: make(chan struct{}, 1), again: make(chan struct{}, 1)}
	a.touch()
	return a
}

// refreshNow asks the refresh loop for a full refresh right away.
func (a *activity) refreshNow() {
	select {
	case a.refresh <- struct{}{}:
	default:
	}
}

// refreshAgain asks for a refresh with no full listing.
func (a *activity) refreshAgain() {
	select {
	case a.again <- struct{}{}:
	default:
	}
}

func (a *activity) touch() {
	a.last.Store(time.Now().UnixMilli())
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *activity) sinceInput() time.Duration {
	return time.Since(time.UnixMilli(a.last.Load()))
}

// idleDelay returns how long the refresh loop should sleep between polls given
// how long the user has been inactive: 0 while active (poll continuously), the
// configured idle interval once inactive. IdleAfter 0 disables the backoff.
func idleDelay(l config.List, sinceInput time.Duration) time.Duration {
	if l.IdleAfter <= 0 || sinceInput < l.IdleAfter {
		return 0
	}
	return l.IdleRefresh
}

// refresher runs the background refreshes: on file events when claude keeps
// process records, else by polling the CLI.
type refresher struct {
	stop          <-chan struct{}
	l             config.List
	act           *activity
	src           *sessionSource
	watch         *claude.Watcher // nil while there is nothing to watch
	changed       <-chan struct{} // the watcher's tokens; nil, so never ready, without one
	watchAttached bool
}

// refreshLoop refreshes when claude's files change (or on r, or eventInterval).
// Without the process records it polls: back to back, napping once the user idles.
func refreshLoop(stop <-chan struct{}, ch chan<- refreshResult, l config.List, act *activity, launchDir string, watchAttached bool) {
	r := &refresher{stop: stop, l: l, act: act, src: &sessionSource{safetyPoll: l.SafetyPoll}, watchAttached: watchAttached}
	defer r.closeWatch()
	for {
		r.ensureWatch()
		start := time.Now()
		rr := doRefresh(r.src, launchDir, watchAttached)
		rr.events = r.watch != nil && rr.fromRecords
		if d := time.Since(start); !rr.events && d < l.MinRefresh {
			time.Sleep(l.MinRefresh - d) // a CLI that fails at once must not spin the loop
		}
		select {
		case ch <- rr:
		case <-stop:
			return
		}
		if !r.wait(rr.events) {
			return
		}
	}
}

// ensureWatch starts the watcher, again on every refresh until it works, and
// repairs it before the files are read. With no watcher the source polls.
func (r *refresher) ensureWatch() {
	if r.watch == nil {
		if w, err := claude.NewWatcher(unpark.Path()); err == nil {
			r.watch, r.changed, r.src.track = w, w.Changed(), w.TrackJobs
		}
	} else {
		r.watch.Repair()
	}
	r.src.polling = r.watch == nil
}

func (r *refresher) closeWatch() {
	if r.watch != nil {
		r.watch.Close()
	}
}

// wait blocks until the next refresh is due. It reports false when the loop
// must end. events tells that the last refresh needed no CLI call.
func (r *refresher) wait(events bool) bool {
	var key <-chan struct{} // stays nil, so never ready, in event mode
	every := eventInterval(r.l, r.watchAttached)
	if wtScanShort {
		every = min(every, scanRetry)
	}
	if r.src.failed {
		every = min(every, listRetry)
	}
	if !events {
		if every = r.pollDelay(); every == 0 {
			return true
		}
		key = r.act.wake
	}
	select {
	case <-r.changed:
		return r.settle()
	case <-r.act.refresh:
		r.src.force = true
	case <-r.act.again:
	case <-key:
	case <-time.After(every):
	case <-r.stop:
		return false
	}
	return true
}

// pollDelay is how long a poll waits for the next one: 0 while the user is
// active, the idle interval after that.
func (r *refresher) pollDelay() time.Duration {
	if idleDelay(r.l, r.act.sinceInput()) == 0 {
		return 0
	}
	select {
	case <-r.act.wake: // drain a token left over from the active period
	default:
	}
	// Checked again after the drain: a keypress racing it left the very token
	// we just took, but it also stamped the time.
	return idleDelay(r.l, r.act.sinceInput())
}

// settle lets the other events of one write arrive, so that one write starts
// one refresh, and the refresh reads the finished file.
func (r *refresher) settle() bool {
	select {
	case <-time.After(r.l.MinRefresh):
	case <-r.stop:
		return false
	}
	select {
	case <-r.changed:
	default:
	}
	return true
}

// otherCavs is the last count of the other cav processes. The header warns
// about them: each open cav costs work.
var otherCavs int

// countOtherCavs counts them again. When pgrep gives no answer the last count stands.
func countOtherCavs() int {
	if n, ok := otherCavsFn(); ok {
		otherCavs = n
	}
	return otherCavs
}

// waitRefresh delivers the next background refresh result to the update loop.
func waitRefresh(ch <-chan refreshResult) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

func searchCmd(q string) tea.Cmd {
	return func() tea.Msg {
		ids, err := search.Match(q)
		if err != nil {
			return errMsg{err}
		}
		return searchDoneMsg{q: q, ids: ids}
	}
}

func createCmd(cwd, name, prompt string, ns config.NewSession, timeout time.Duration, attach bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		jobID, err := claude.Create(ctx, cwd, name, prompt, ns.Model, ns.Effort)
		if err != nil {
			return actionMsg{err: err}
		}
		label := name
		if label == "" {
			label = filepath.Base(cwd)
		}
		return createdMsg{jobID: jobID, label: label, attach: attach, at: time.Now()}
	}
}

// forkCmd forks (record=true) or clones (record=false) parentSID — either way a
// new bg session continuing its conversation (see claude.Fork) — and reports the
// child's job id so the UI can highlight it, plus (fork only) record the nest
// link. name is the clone's intended --name ("copy-…"); "" for a fork.
func forkCmd(parentSID, parentJobID, cwd, label, name string, record bool, timeout time.Duration) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		childJob, err := claude.Fork(ctx, parentSID, parentJobID, cwd, name)
		if err != nil {
			return actionMsg{err: err}
		}
		return forkedMsg{childJobID: childJob, parentSID: parentSID, label: label, cloneName: name, record: record, at: time.Now()}
	}
}

// newProjectCmd creates the directory cwd (which must be under projectRoot),
// starts a background session in it named name (falling back to the dir's base
// name) with an optional prompt, and asks the UI to open that session.
// validProjectPath keeps N confined to the configured project root: cwd must be
// the root itself or sit beneath it, so a crafted name can't escape via "..".
func validProjectPath(cwd, root string) error {
	root = filepath.Clean(root)
	cwd = filepath.Clean(cwd)
	if cwd != root && !strings.HasPrefix(cwd, root+string(os.PathSeparator)) {
		return fmt.Errorf("invalid project path %q (outside %s)", cwd, root)
	}
	return nil
}

func newProjectCmd(cwd, name, prompt, root string, ns config.NewSession, timeout time.Duration) tea.Cmd {
	return func() tea.Msg {
		if err := validProjectPath(cwd, root); err != nil {
			return actionMsg{err: err}
		}
		cwd = filepath.Clean(cwd)
		if err := os.MkdirAll(cwd, 0o755); err != nil {
			return actionMsg{err: err}
		}
		if name == "" {
			name = filepath.Base(cwd)
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		jobID, err := claude.Create(ctx, cwd, name, prompt, ns.Model, ns.Effort)
		if err != nil {
			return actionMsg{err: err}
		}
		return createdMsg{jobID: jobID, label: name, at: time.Now()}
	}
}

func dirsCmd(maxDepth int) tea.Cmd {
	return func() tea.Msg { return dirsMsg(dirs.Candidates(maxDepth)) }
}

// previewCmd loads the preview for a session. For a session with a live worker
// it shows the actual terminal screen (claude logs → emulated at width×height);
// otherwise (and on any logs failure) it falls back to the transcript text.
func previewCmd(id, jobID string, live bool, width, height int, cfg config.Preview) tea.Cmd {
	return func() tea.Msg {
		if live && jobID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			if raw, err := claude.Logs(ctx, jobID); err == nil && len(raw) > 0 {
				emuCols, emuRows := max(width, cfg.EmuCols), max(height, cfg.EmuRows)
				return previewMsg{id: id, text: termview.Render(raw, emuCols, emuRows, width, cfg.MaxLogBytes)}
			}
		}
		return previewMsg{id: id, text: renderSnippets(preview.Recent(id, 14), width, cfg.MarkdownStyle)}
	}
}

// killTargets returns the sessions the power-save keys would stop: every one
// with a live daemon worker, minus the busy ones when mode is "idle" (z).
// "waiting" (blocked on input) counts as idle — it isn't executing. Computed
// fresh at render/confirm time, so the count in the prompt can't go stale.
func (m *Model) killTargets(mode string) []claude.Session {
	var out []claude.Session
	for _, s := range m.all {
		// agents --json also lists sessions that have no process, so the live
		// set is not enough: only a session with a worker can be stopped.
		if !hasLiveWorker(s) || (mode == "idle" && s.Status == "busy") {
			continue
		}
		out = append(out, s)
	}
	return out
}

func stopCmd(id string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := claude.Stop(ctx, id); err != nil {
			return actionMsg{err: err}
		}
		return actionMsg{note: "stopped " + short(id)}
	}
}

// ---- helpers ----

func short(id string) string {
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func lastIndex(n int) int {
	if n <= 0 {
		return 0
	}
	return n - 1
}

func (m *Model) current() *claude.Session {
	if m.cursor < 0 || m.cursor >= len(m.view) {
		return nil
	}
	return &m.view[m.cursor]
}

// viewIndexByJobID returns the index in the visible view of the session with the
// given job id, or -1 if it isn't currently shown.
func (m *Model) viewIndexByJobID(jobID string) int {
	for i := range m.view {
		if m.roster[m.view[i].SessionID] == jobID {
			return i
		}
	}
	return -1
}

func (m *Model) jobID(s *claude.Session) string {
	if s == nil {
		return ""
	}
	return m.roster[s.SessionID]
}

func (m *Model) canAttach(s *claude.Session) bool {
	return m.jobID(s) != ""
}

func notAttachableReason(s claude.Session) string {
	if s.Kind == "interactive" {
		return "interactive session (open it in its own terminal)"
	}
	return "not registered with the daemon"
}

// displayName returns the best name for the session: a cav-local rename override,
// else the current daemon/on-disk name, else the last name cav saw for it (so a
// transient drop from `agents --json` / state.json, or a fresh startup, doesn't
// blank it to the short id — see the persisted seen cache), else the short id.
func (m *Model) displayName(s claude.Session) string {
	if n := m.names.Get(s.SessionID); n != "" {
		return n
	}
	if s.Name != "" {
		return s.Name
	}
	if n := m.seen.Get(s.SessionID); n != "" {
		return n
	}
	return s.Short()
}

// dirBase is the leaf directory name of a cwd (".../agent-sandbox" →
// "agent-sandbox"), or "" if there isn't a meaningful one.
// removeWorktreeCmd removes a git worktree (keeping its branch). git refuses a
// dirty worktree, so uncommitted work is protected; the error surfaces.
func removeWorktreeCmd(repo, path string) tea.Cmd {
	return func() tea.Msg {
		if err := claude.RemoveWorktree(repo, path); err != nil {
			return actionMsg{err: err}
		}
		return worktreeRemovedMsg{path: path, repo: repo}
	}
}

// addWorktreeCmd creates a git worktree at <repo>/.claude/worktrees/<name> on
// a new branch <name> based on base, and selects it in the tree once it appears.
func addWorktreeCmd(repo, name, base string) tea.Cmd {
	return func() tea.Msg {
		path := filepath.Join(repo, ".claude", "worktrees", name)
		if err := claude.AddWorktree(repo, path, name, base); err != nil {
			return actionMsg{err: err}
		}
		return worktreeAddedMsg{path: path, repo: repo, branch: name}
	}
}

func dirBase(cwd string) string {
	switch b := filepath.Base(strings.TrimRight(cwd, "/")); b {
	case "", ".", "/":
		return ""
	default:
		return b
	}
}

// rowName is the label shown for a session in the list: its display name prefixed
// with the cwd's leaf dir ("dirname/name"), so the directory is visible inline on
// every row. The prefix is a display decoration computed from the cwd — not stored
// and not part of the editable (rename) name — so it applies uniformly to every
// session (new and existing) with no double-prefixing.
func (m *Model) rowName(s claude.Session) string {
	if m.dirSel != "" {
		return m.displayName(s) // the pane already names the directory
	}
	if d := dirBase(s.CWD); d != "" {
		return d + "/" + m.displayName(s)
	}
	return m.displayName(s)
}

// resolveByName resolves a `cav -o <name>` target against display names
// (renames included), case-insensitively. Tiers, most to least specific:
// exact match, then unique prefix, then unique substring — the first non-empty
// tier wins, so "api" opens the session named exactly "api" even when
// "api-fix" also exists. Returns every candidate in the winning tier; the
// caller opens on exactly one and falls back to a filter otherwise.
func (m *Model) resolveByName(name string) []claude.Session {
	q := strings.ToLower(strings.TrimSpace(name))
	var exact, prefix, sub []claude.Session
	for _, s := range m.all {
		n := strings.ToLower(m.displayName(s))
		switch {
		case n == q:
			exact = append(exact, s)
		case strings.HasPrefix(n, q):
			prefix = append(prefix, s)
		case strings.Contains(n, q):
			sub = append(sub, s)
		}
	}
	switch {
	case len(exact) > 0:
		return exact
	case len(prefix) > 0:
		return prefix
	default:
		return sub
	}
}

// labelSuffix renders a session's labels for its row — " #tag1 #tag2" — or ""
// if it has none. Labels are cav-local (L to edit) and matched by the / filter.
func (m *Model) labelSuffix(sid string) string {
	l := m.labels.Get(sid)
	if l == "" {
		return ""
	}
	return " #" + strings.Join(strings.Fields(l), " #")
}

func (m *Model) showPreview() bool { return m.previewOn && m.width >= m.cfg.Preview.MinWidth }

// previewWidth is the column width used for the preview pane (and the wrap
// width markdown is rendered at) — half the screen.
func (m *Model) previewWidth() int {
	return m.previewWidthFor(m.width)
}

// previewWidthFor is the preview pane width inside a region of the given width
// (the session area shrinks when the directory pane is on).
func (m *Model) previewWidthFor(width int) int {
	return width * m.cfg.Preview.WidthPercent / 100
}

// midHeight is the height of the middle list/preview region (everything between
// the 2-line header and the footer), mirroring the layout math in View.
func (m *Model) midHeight() int {
	h := m.height - 2 - len(strings.Split(m.footerBlock(), "\n"))
	if h < 1 {
		h = 1
	}
	return h
}

// previewBodyHeight is the row count available to preview content, below the
// pane's "─ preview ─" header. Used to size the emulated terminal screen.
func (m *Model) previewBodyHeight() int {
	if h := m.midHeight() - 1; h > 0 {
		return h
	}
	return 1
}

// previewCmdFor builds the preview load command for s, supplying the job id and
// live-worker flag so previewCmd can choose the live-terminal or text path.
func (m *Model) previewCmdFor(s *claude.Session) tea.Cmd {
	return previewCmd(s.SessionID, m.jobID(s), hasLiveWorker(*s), m.previewWidth(), m.previewBodyHeight(), m.cfg.Preview)
}

// ensurePreview lazily loads the selected session's transcript preview.
func (m *Model) ensurePreview() tea.Cmd {
	if !m.showPreview() {
		return nil
	}
	s := m.current()
	if s == nil {
		return nil
	}
	if s.SessionID != m.scrollFor { // moved to a different session → show its latest
		m.previewScroll = 0
		m.scrollFor = s.SessionID
	}
	if _, ok := m.prevCache[s.SessionID]; ok {
		return nil // already loaded
	}
	if m.prevReq[s.SessionID] {
		return nil // load already in flight
	}
	m.prevReq[s.SessionID] = true
	m.prevAt = time.Now()
	return m.previewCmdFor(s)
}

// previewBodyLines is the number of lines in the current preview's cached text
// (the scrollable body below the header).
func (m *Model) previewBodyLines() int {
	s := m.current()
	if s == nil {
		return 0
	}
	if txt, ok := m.prevCache[s.SessionID]; ok && txt != "" {
		return strings.Count(txt, "\n") + 1
	}
	return 0
}

// scrollPreview scrolls the preview by delta lines (positive = toward older
// content), clamped so it can't move past the top or the latest content.
func (m *Model) scrollPreview(delta int) {
	if !m.showPreview() {
		return
	}
	maxOff := m.previewBodyLines() - m.previewBodyHeight()
	if maxOff < 0 {
		maxOff = 0
	}
	m.previewScroll = clamp(m.previewScroll+delta, 0, maxOff)
}

// recomputePick filters + ranks the directory candidates by the input value.
// Ranking: substring in the basename beats substring anywhere, which beats a
// fuzzy subsequence match; ties break toward shorter paths.
func (m *Model) recomputePick() {
	q := strings.ToLower(strings.TrimSpace(m.input.Value()))
	if q == "" {
		m.pickHit = m.pickAll
		m.pickCur = clamp(m.pickCur, 0, lastIndex(len(m.pickHit)))
		return
	}
	type scored struct {
		d string
		s int
	}
	hits := make([]scored, 0, len(m.pickAll))
	for _, d := range m.pickAll {
		if s := pickScore(d, q); s >= 0 {
			hits = append(hits, scored{d, s})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].s != hits[j].s {
			return hits[i].s > hits[j].s
		}
		return len(hits[i].d) < len(hits[j].d)
	})
	m.pickHit = make([]string, len(hits))
	for i, h := range hits {
		m.pickHit[i] = h.d
	}
	m.pickCur = clamp(m.pickCur, 0, lastIndex(len(m.pickHit)))
}

func pickScore(path, q string) int {
	p := strings.ToLower(path)
	base := strings.TrimRight(p, "/")
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	penalty := len(path) / 20
	switch {
	case strings.Contains(base, q):
		return 100 - penalty
	case strings.Contains(p, q):
		return 50 - penalty
	case subseq(p, q):
		return 10 - penalty
	default:
		return -1
	}
}

// subseq reports whether q is a (fuzzy) subsequence of s.
func subseq(s, q string) bool {
	i := 0
	for j := 0; i < len(q) && j < len(s); j++ {
		if q[i] == s[j] {
			i++
		}
	}
	return i == len(q)
}

// recompute rebuilds the visible view from the full list + active filters.
func (m *Model) recompute() {
	if m.dirSel != "" && !m.hasSessionIn(m.dirSel) && !m.isWorktreePath(m.dirSel) && m.dirSel != m.launchDir {
		m.dirSel = "" // nothing left under the selection, and it is neither a worktree nor the launch dir: back to all
	}
	v := make([]claude.Session, 0, len(m.all))
	for _, s := range m.all {
		if !m.passesFilter(s) {
			continue
		}
		if m.dirSel != "" && !under(s.CWD, m.dirSel) {
			continue // outside the subtree selected in the pane
		}
		v = append(v, s)
	}
	// The fuzzy filter only narrows the set; the active sort below still orders it
	// (grouped matches stay in their groups; ungrouped stays alphabetical), so a
	// search keeps its structure instead of collapsing into one list.
	switch m.groupMode {
	case groupDirStatus:
		sort.SliceStable(v, func(i, j int) bool {
			a, b := v[i], v[j]
			if a.CWD != b.CWD {
				return a.CWD < b.CWD
			}
			if ra, rb := statusRank(m.statusOf(a)), statusRank(m.statusOf(b)); ra != rb {
				return ra < rb
			}
			return a.StartedAt > b.StartedAt
		})
	case groupStatusDir:
		sort.SliceStable(v, func(i, j int) bool {
			a, b := v[i], v[j]
			if ra, rb := statusRank(m.statusOf(a)), statusRank(m.statusOf(b)); ra != rb {
				return ra < rb
			}
			if a.CWD != b.CWD {
				return a.CWD < b.CWD
			}
			return a.StartedAt > b.StartedAt
		})
	case groupNone:
		// Ungrouped: a flat, case-insensitive alphabetical list by the displayed
		// label (dirname/name).
		sort.SliceStable(v, func(i, j int) bool {
			ni, nj := strings.ToLower(m.rowName(v[i])), strings.ToLower(m.rowName(v[j]))
			if ni != nj {
				return ni < nj
			}
			return v[i].SessionID < v[j].SessionID
		})
	case groupRecent:
		// Ungrouped: most recently entered (opened from cav) first. Sessions never
		// entered have no timestamp, so they sort after every entered one, among
		// themselves alphabetically — the same order groupNone would give them.
		sort.SliceStable(v, func(i, j int) bool {
			ai, aj := m.entered.At(v[i].SessionID), m.entered.At(v[j].SessionID)
			if ai != aj {
				return ai > aj
			}
			ni, nj := strings.ToLower(m.rowName(v[i])), strings.ToLower(m.rowName(v[j]))
			if ni != nj {
				return ni < nj
			}
			return v[i].SessionID < v[j].SessionID
		})
	}
	// Nest forked children directly under their parent (a tree), overriding the
	// flat sort for the children; top-level sessions keep their sorted order.
	v, m.depth, m.ghostParent = m.applyForkTree(v)
	m.view = v
	m.cursor = clamp(m.cursor, 0, lastIndex(len(v)))
	// Keep the remembered directory row in sync with the selected path, so tab
	// continues from the right place across refreshes.
	if m.cfg.DirPane.WidthPercent > 0 {
		m.dirIdx = m.selectedNodeIndex(m.visibleNodes())
	}
}

// applyForkTree reorders v so each forked child follows its parent, recording a
// depth per session (0 = top-level, 1 = child, …) for indented rendering.
// Children ride with their parent regardless of the sort. A child whose parent
// is in v nests directly under it. In the stopped window, a child whose parent
// is NOT in v but still exists (it's active, in the main window) becomes a
// "ghost child": it keeps its indent (depth ≥ 1) and the returned ghost map
// points its first sibling at the parent session, so the view can draw that
// parent as a faint, non-selectable context row above the branch. A child whose
// parent exists nowhere stays top-level.
func (m *Model) applyForkTree(v []claude.Session) ([]claude.Session, map[string]int, map[string]claude.Session) {
	if m.forks == nil || len(v) == 0 {
		return v, nil, nil
	}
	inView := make(map[string]bool, len(v))
	bySID := make(map[string]claude.Session, len(v))
	for _, s := range v {
		inView[s.SessionID] = true
		bySID[s.SessionID] = s
	}
	// Ghost parents (active sessions backing a stopped child) are resolved against
	// the full session set; only the stopped window pulls them in for context.
	var allBy map[string]claude.Session
	if m.stoppedView {
		allBy = make(map[string]claude.Session, len(m.all))
		for _, s := range m.all {
			allBy[s.SessionID] = s
		}
	}
	parentOf := make(map[string]string, len(v)) // in-view parent (real nest)
	childrenOf := map[string][]string{}         // in-view parent -> children
	ghostOf := make(map[string]string, len(v))  // child -> ghost parent sid (parent not in v)
	ghostKids := map[string][]string{}          // ghost parent sid -> children, in v order
	for _, s := range v {
		p := m.forks.Parent(m.roster[s.SessionID])
		if p == "" || p == s.SessionID {
			continue
		}
		switch {
		case inView[p]:
			parentOf[s.SessionID] = p
			childrenOf[p] = append(childrenOf[p], s.SessionID)
		case allBy != nil:
			if _, ok := allBy[p]; ok {
				ghostOf[s.SessionID] = p
				ghostKids[p] = append(ghostKids[p], s.SessionID)
			}
		}
	}
	if len(parentOf) == 0 && len(ghostOf) == 0 {
		return v, nil, nil // no fork relationships visible — leave the sort as-is
	}
	depth := make(map[string]int, len(v))
	ghost := map[string]claude.Session{}
	ordered := make([]claude.Session, 0, len(v))
	seen := make(map[string]bool, len(v))
	var emit func(sid string, d int)
	emit = func(sid string, d int) {
		if seen[sid] {
			return // guard against a cycle
		}
		seen[sid] = true
		depth[sid] = d
		ordered = append(ordered, bySID[sid])
		for _, c := range childrenOf[sid] {
			emit(c, d+1)
		}
	}
	for _, s := range v {
		sid := s.SessionID
		if seen[sid] {
			continue
		}
		if gp, isGhost := ghostOf[sid]; isGhost {
			// Emit the whole ghost sibling-group together; tag the first emitted
			// child with the parent session so the view draws one context row.
			marked := false
			for _, c := range ghostKids[gp] {
				if seen[c] {
					continue
				}
				if !marked {
					ghost[c] = allBy[gp]
					marked = true
				}
				emit(c, 1)
			}
			continue
		}
		if parentOf[sid] == "" {
			emit(sid, 0)
		}
	}
	for _, s := range v { // any leftover (e.g. cyclic chain) → top-level
		if !seen[s.SessionID] {
			depth[s.SessionID] = 0
			ordered = append(ordered, s)
			seen[s.SessionID] = true
		}
	}
	return ordered, depth, ghost
}

// statusOf computes a normalized session status by combining the live
// agents --json status (busy/idle) with the job lifecycle state. Crucially,
// state "working" only means the session is alive — NOT that it is executing;
// only agents-status "busy" (or an in-flight task) means actually running. So
// an idle session reads "idle", not "running".
func (m *Model) statusOf(s claude.Session) string {
	if s.Status == "busy" {
		return "running"
	}
	switch m.states[s.SessionID] {
	case "blocked", "waiting", "needs_input", "needs input", "paused":
		return "waiting"
	case "error", "failed":
		return "error"
	case "done", "complete", "completed":
		return "complete"
	case "stopped":
		return "stopped"
	case "working", "running", "active", "ready", "idle":
		return "idle"
	}
	if s.Status == "idle" {
		return "idle"
	}
	return "" // interactive / unknown
}

// isStopped reports whether s belongs in the stopped-sessions window: its job
// state is "stopped", it was just stopped from the main window and is awaiting
// reconciliation (state.json hasn't caught up), or it was removed with d (a
// cav-local dismiss) while having no live worker. So d-removed sessions move to
// the stopped window instead of vanishing — visible and resumable there — and a
// resumed one (live again) leaves it for the main window.
func (m *Model) isStopped(s claude.Session) bool {
	if m.unparked.Has(s.SessionID) {
		return false // brought back to the main pane with b (overrides stopped/dismissed)
	}
	return m.statusOf(s) == "stopped" || m.justStopped[s.SessionID] ||
		(m.dismissed.Has(s.SessionID) && !hasLiveWorker(s))
}

// hiddenPendingClone reports whether s is a just-cloned session that hasn't yet
// appeared under its intended "copy-…" name. A clone continues the parent's
// conversation via --resume and so can momentarily surface with the parent's
// name before the daemon settles on the --name we passed; hiding it until the
// name matches keeps that flash out of the list. The pending entry is cleared
// (in the refresh handler) once it does match, so a later user rename can't
// re-trigger the hide.
func (m *Model) hiddenPendingClone(s claude.Session) bool {
	want, ok := m.pendingClone[m.roster[s.SessionID]]
	return ok && m.displayName(s) != want
}

// countStopped returns how many sessions currently live in the stopped window.
func (m *Model) countStopped() int {
	n := 0
	for _, s := range m.all {
		if m.isStopped(s) {
			n++
		}
	}
	return n
}

// hasLiveWorker reports whether s is a running daemon worker that `claude stop`
// can actually act on. `agents --json` reports a status for live background
// workers; on-disk-only records (finished, stopped, or sleep-dropped) carry no
// status, so d hides them cav-locally instead of issuing a no-op stop.
func hasLiveWorker(s claude.Session) bool { return s.Status != "" }

// statusRank orders the status buckets. Input is a normalized status from statusOf.
func statusRank(status string) int {
	switch status {
	case "running":
		return 0
	case "waiting":
		return 1
	case "error":
		return 2
	case "idle":
		return 3
	case "complete":
		return 4
	case "stopped":
		return 5
	default:
		return 6
	}
}

func bucketLabel(rank int) string {
	switch rank {
	case 0:
		return "running"
	case 1:
		return "waiting for input"
	case 2:
		return "error"
	case 3:
		return "idle"
	case 4:
		return "complete"
	case 5:
		return "stopped"
	default:
		return "other"
	}
}

// sessionMatches reports whether the session fuzzy-matches the filter query q
// (q already lower-cased, trimmed, and non-empty). It matches as a contiguous
// substring of the name, cwd, or status/kind/id, or as a scattered subsequence
// of the name or the cwd's leaf dir. Subsequence matching is deliberately
// limited to the name and leaf dir — subsequence-matching the full cwd path
// would match almost any short query (a long path contains nearly any few
// letters in order); status/kind/id match only as a substring (no hex-id noise).
func (m *Model) sessionMatches(s claude.Session, q string) bool {
	name := strings.ToLower(m.displayName(s))
	label := strings.ToLower(m.labels.Get(s.SessionID))
	cwd := strings.ToLower(s.CWD)
	base := cwd
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	meta := strings.ToLower(s.Status + " " + s.Kind + " " + s.SessionID)
	if strings.Contains(name, q) || strings.Contains(label, q) ||
		strings.Contains(base, q) || strings.Contains(cwd, q) || strings.Contains(meta, q) {
		return true
	}
	// Subsequence (fuzzy) matching is opt-out via list.fuzzyFilter.
	return m.cfg.List.FuzzyFilter && (subseq(name, q) || subseq(label, q) || subseq(base, q))
}
