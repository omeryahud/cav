package ui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/omeryahud/cav/internal/claude"
)

// tickMsg drives what must happen on time, not on a refresh: a footer note
// expires, the preview reloads, an age counts, a highlight or an open that waits.
type tickMsg struct{}

// Update is the bubbletea message handler. It keeps a one-second tick running
// while something needs it (needsTick): refreshes come only when files change.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	if !m.ticking && m.needsTick() {
		m.ticking = true
		tick := tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
		cmd = tea.Batch(cmd, tick)
	}
	return model, cmd
}

func (m *Model) needsTick() bool {
	return m.status != "" || m.showPreview() || m.showsSeconds() ||
		m.attachJob != "" || m.selectJobID != "" || (m.autoOpen != "" && !m.autoOpenBy.IsZero())
}

// showsSeconds reports whether a listed age still counts in seconds.
func (m *Model) showsSeconds() bool {
	for i := range m.view {
		if time.Since(m.view[i].Started()) < time.Minute {
			return true
		}
	}
	return false
}

func (m *Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tickMsg:
		m.ticking = false
		m.expireStatus()
		m.highlightNew(time.Now())
		return m, tea.Batch(m.reloadPreview(), m.openNew(time.Now()), m.openNamed(time.Now()))

	case tea.WindowSizeMsg:
		if msg.Width != m.width || msg.Height != m.height { // re-render previews for the new size (live terminal view depends on both)
			m.prevCache = map[string]string{}
			m.prevReq = map[string]bool{}
		}
		m.width, m.height = msg.Width, msg.Height
		return m, m.ensurePreview()

	case refreshResult:
		return m, m.handleRefresh(msg)

	case autoStoppedMsg:
		m.autoStopDone(msg, time.Now())
		return m, nil

	case dirsMsg:
		m.pickAll = []string(msg)
		m.recomputePick()
		if m.status == "loading directories…" {
			m.status = ""
		}
		return m, nil

	case previewMsg:
		m.prevCache[msg.id] = sanitizePreview(msg.text)
		delete(m.prevReq, msg.id)
		return m, nil

	case errMsg:
		m.err = msg.err
		return m, nil

	case actionMsg:
		if msg.err != nil {
			m.err = msg.err
		} else if msg.note != "" {
			m.status, m.err = msg.note, nil
		}
		if msg.leftJob != "" {
			m.markInUse(msg.leftJob, time.Now())
			m.openSessions = max(m.openSessions-1, 0)
			if n := m.openJobs[msg.leftJob]; n > 1 {
				m.openJobs[msg.leftJob] = n - 1
			} else {
				delete(m.openJobs, msg.leftJob)
			}
		}
		if msg.leftJob != "" && msg.leftJob == m.selectJobID {
			// Its highlight still waits (a resume): outside tmux cav stood
			// still for the whole attach, so the wait starts again.
			m.selectBy = time.Now().Add(m.cfg.Timeouts.Command)
		}
		return m, nil // what the action changed on disk starts the next refresh

	case searchDoneMsg:
		m.matchIDs = msg.ids
		m.status = fmt.Sprintf("%d live session(s) mention %q  (esc clears)", countLive(m.all, msg.ids), msg.q)
		m.recompute()
		return m, nil

	case worktreeRemovedMsg:
		m.changeWorktree(worktreeChange{repo: msg.repo, path: msg.path})
		if m.dirSel == msg.path {
			m.dirSel = ""
		}
		m.status = "removed worktree " + dirBase(msg.path)
		m.recompute()
		return m, nil

	case worktreeAddedMsg:
		// Show the new worktree at once and select it, so `.` starts a session there.
		m.changeWorktree(worktreeChange{repo: msg.repo, path: msg.path, branch: msg.branch, added: true})
		m.dirSel = msg.path
		m.status = "created worktree " + dirBase(msg.path) + " (press . to start a session)"
		m.recompute()
		return m, nil

	case createdMsg:
		return m, m.handleCreated(msg)

	case forkedMsg:
		// Fork (F) or clone (C) created a new session continuing parentSID's
		// conversation. A fork records the child to parent link so it nests; a
		// clone stays top-level. Both carry a user-typed name and stay hidden
		// until they appear under it (no flash of the parent's inherited name),
		// then get highlighted.
		if msg.record {
			if err := m.forks.Set(msg.childJobID, msg.parentSID); err != nil {
				m.err = err
			}
			m.status = "forked " + msg.cloneName
		} else {
			m.status = "cloned " + msg.cloneName
		}
		m.pendingClone[msg.childJobID] = msg.cloneName
		m.selectNew(msg.childJobID, msg.at)
		m.retireClones()
		m.keepCursor(m.recompute) // hides a fork that is listed under its parent's name already
		m.highlightNew(time.Now())
		return m, nil

	case tea.KeyMsg:
		onIt := m.cameFrom != "" && m.jobID(m.current()) == m.cameFrom
		open, waited := m.openSessions, m.selectJobID
		model, cmd := m.handleKey(msg)
		// A key that opened a session set cameFrom itself, and a key that
		// landed the highlight of that session (s) put the cursor on it.
		landed := waited != "" && waited == m.cameFrom && m.selectJobID == "" && m.jobID(m.current()) == m.cameFrom
		if m.openSessions == open && !landed && m.afterKey(onIt, msg.String()) {
			cmd = tea.Batch(cmd, m.ensurePreview()) // the cursor went along: the preview too
		}
		return model, cmd
	}

	// Non-key messages while typing (e.g. cursor blink) go to the input.
	if m.mode == modeFilter || m.mode == modeSearch || m.mode == modeNew || m.mode == modeNewProject || m.mode == modeNewName {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
	return m, nil
}

// expireStatus clears a footer note that has sat unchanged for statusTTL: a
// note is feedback for a moment, not state. Errors stay.
func (m *Model) expireStatus() {
	switch {
	case m.status == "":
		m.statusSeen = time.Time{}
	case m.status != m.statusPrev:
		m.statusPrev, m.statusSeen = m.status, time.Now()
	case time.Since(m.statusSeen) > m.cfg.List.StatusTTL:
		m.status, m.statusPrev = "", ""
	}
}

// retireClones forgets the clones that now carry their typed name, so a later
// rename by the user cannot hide one again.
func (m *Model) retireClones() {
	for i := range m.all {
		jid := m.roster[m.all[i].SessionID]
		if want, ok := m.pendingClone[jid]; ok && m.displayName(m.all[i]) == want {
			delete(m.pendingClone, jid)
		}
	}
}

// handleRefresh takes a refresh result into the model and starts what follows
// from it: the next refresh, and an open, a preview load or an auto-stop round.
func (m *Model) handleRefresh(msg refreshResult) tea.Cmd {
	take := func() {
		m.adopt(msg)
		m.retireClones()
		m.recompute()
	}
	// The session the user opened last keeps the cursor when the list is
	// sorted again: enter must go back into it. Any other row stays a row.
	if m.cameFrom != "" && m.jobID(m.current()) == m.cameFrom {
		m.keepCursor(take)
	} else {
		take()
	}
	m.highlightNew(time.Now())
	next := waitRefresh(m.refreshes)
	if cmd := m.openNew(time.Now()); cmd != nil {
		return tea.Batch(next, cmd)
	}
	if m.autoOpen != "" && m.autoOpenBy.IsZero() {
		m.autoOpenBy = time.Now().Add(m.cfg.Timeouts.Command) // the wait for `cav -o` starts with the first refresh
	}
	if cmd := m.openNamed(time.Now()); cmd != nil {
		return tea.Batch(next, cmd)
	}
	cmds := []tea.Cmd{next}
	if cmd := m.reloadPreview(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.autoStopIdle(msg.at, msg.done, time.Now()); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

// afterKey looks after the session the user came out of once a key was
// handled. esc and enter on an empty search (a filter or a search cleared)
// and o (a sort) change the list under the cursor, so they take the cursor
// along: moved tells that. Any other key that leaves the cursor elsewhere
// ends the rule: the user picks rows by hand.
func (m *Model) afterKey(wasOnIt bool, key string) (moved bool) {
	i := slices.IndexFunc(m.view, func(s claude.Session) bool { return m.roster[s.SessionID] == m.cameFrom })
	switch {
	case m.cameFrom == "" || m.selectJobID == m.cameFrom: // none, or it is still to show (a resume)
	case !wasOnIt:
		m.cameFrom = "" // cav had moved the cursor off it (a highlight)
	case m.jobID(m.current()) == m.cameFrom:
	case (key == "esc" || key == "o" || key == "enter") && m.mode == modeList && i >= 0:
		m.cursor = i
		return true
	default:
		m.cameFrom = ""
	}
	return false
}

// keepCursor runs a change that can move rows, and puts the cursor back on
// the session it was on.
func (m *Model) keepCursor(change func()) {
	cur := m.current()
	if cur == nil {
		change()
		return
	}
	sid, job := cur.SessionID, m.jobID(cur)
	change()
	// The job too: a /branch inside the session gives it a new session id.
	same := func(s claude.Session) bool { return s.SessionID == sid || (job != "" && m.roster[s.SessionID] == job) }
	if i := slices.IndexFunc(m.view, same); i >= 0 {
		m.cursor = i
	}
}

// adopt takes what a refresh found into the model: the sessions and their
// state, and what follows from them alone (the first layout, names, hides).
func (m *Model) adopt(msg refreshResult) {
	m.all = msg.sessions
	m.roster = msg.roster
	m.otherCavs = msg.otherCavs
	m.repoOf = msg.repoOf
	m.worktrees = msg.worktrees
	m.keepWorktreeChange()
	m.states = msg.states
	m.live, m.noListing = msg.live, msg.noListing
	m.auto.workers, m.auto.attached, m.auto.watchErr = msg.workers, msg.attached, msg.watchErr
	m.eventMode = msg.events
	m.unparked.Reload() // another cav may have stopped sessions and marked them to stay here
	// First refresh: fold the tree if configured, then make sure the launch
	// directory (selected since startup) is not hidden inside a folded repo.
	if m.startupLayout {
		m.startupLayout = false
		if m.cfg.DirPane.StartCollapsed {
			m.collapseTree()
		}
		m.revealPath(m.launchDir)
	}
	m.expireStatus()
	m.rememberNames()
	m.dropConfirmedStops()
}

// rememberNames keeps each session's name, so a refresh or a start that lacks
// it does not blank the row to the short id. Save writes only on a change.
func (m *Model) rememberNames() {
	for i := range m.all {
		if n := m.all[i].Name; n != "" && n != m.all[i].Short() {
			m.seen.Set(m.all[i].SessionID, n)
		}
	}
	if err := m.seen.Save(); err != nil {
		m.err = err
	}
}

// dropConfirmedStops forgets the sessions hidden right after `d` once their
// state says stopped, or once they are gone.
func (m *Model) dropConfirmedStops() {
	if len(m.justStopped) == 0 {
		return
	}
	present := make(map[string]bool, len(m.all))
	for _, s := range m.all {
		present[s.SessionID] = true
	}
	for sid := range m.justStopped {
		if !present[sid] || m.states[sid] == "stopped" {
			delete(m.justStopped, sid)
		}
	}
}

// handleCreated highlights a new session, and with `cav -n -a` also opens it.
// It can be listed already: the refresh its files started may have come first.
func (m *Model) handleCreated(msg createdMsg) tea.Cmd {
	now := time.Now()
	m.status = "created " + msg.label
	m.selectNew(msg.jobID, msg.at)
	switch {
	case msg.attach && msg.jobID == "":
		m.status += ", but cav could not read its job id: not opened"
	case msg.attach:
		m.attachJob, m.attachBy = msg.jobID, m.waitFrom(msg.at)
	}
	m.highlightNew(now)
	return m.openNew(now)
}

// selectNew asks for the highlight of a new session. One whose wait is over
// already (its message waited behind an attach) leaves a waiting highlight alone.
func (m *Model) selectNew(jobID string, at time.Time) {
	if by := m.waitFrom(at); !time.Now().After(by) {
		m.selectJobID, m.selectBy = jobID, by // "" when the id could not be read: nothing to select
	}
}

// waitFrom is when the wait for a new session ends. It counts from when
// claude returned: outside tmux the message can reach cav long after.
func (m *Model) waitFrom(at time.Time) time.Time {
	if at.IsZero() {
		at = time.Now()
	}
	return at.Add(m.cfg.Timeouts.Command)
}

// highlightNew moves the cursor to the new session once the main window lists
// it. It waits while a prompt is open, and gives up after a while: a late jump
// would surprise. A job that is open from this cav (a resume) has no limit
// until it runs: a respawn can take long, and outside tmux cav stands still.
func (m *Model) highlightNew(now time.Time) {
	if m.selectJobID == "" {
		return
	}
	i := m.viewIndexByJobID(m.selectJobID)
	_, runs := m.sessionOfJob(m.selectJobID)
	late, open := now.After(m.selectBy), m.openJobs[m.selectJobID] > 0
	switch {
	case i >= 0 && m.mode == modeList && !m.stoppedView && (!late || open):
		m.cursor, m.previewScroll, m.selectJobID = i, 0, ""
		m.prevAt = time.Time{} // load the preview of the newly selected session now
	case late && (!open || runs):
		m.selectJobID = "" // also for an open one that runs: only a filter or a directory hides it
	}
}

// changeWorktree shows what W or X did at once, and asks for a refresh: git
// changes none of the files cav watches.
func (m *Model) changeWorktree(c worktreeChange) {
	c.until = time.Now().Add(m.cfg.Timeouts.Command)
	m.wtChange = c
	if m.worktrees == nil {
		m.worktrees = map[string][]claude.Worktree{}
	}
	m.keepWorktreeChange()
	rescanWorktrees.Store(true)
	if m.act != nil {
		m.act.refreshAgain()
	}
}

// keepWorktreeChange applies what W or X did to the worktrees of a refresh
// that does not show it: that refresh started before the change.
func (m *Model) keepWorktreeChange() {
	c := m.wtChange
	if c.path == "" {
		return
	}
	is := func(wt claude.Worktree) bool { return wt.Path == c.path }
	wts := m.worktrees[c.repo]
	switch {
	case slices.ContainsFunc(wts, is) == c.added || time.Now().After(c.until):
		m.wtChange = worktreeChange{} // the refresh shows it, or the change is old
	case c.added:
		m.worktrees[c.repo] = append(slices.Clone(wts), claude.Worktree{Path: c.path, Branch: c.branch})
	default:
		m.worktrees[c.repo] = slices.DeleteFunc(slices.Clone(wts), is)
	}
}

// openNamed opens the session `cav -o` named, as if enter was pressed on it.
// It waits while the user's keys go elsewhere, and the wait has an end.
func (m *Model) openNamed(now time.Time) tea.Cmd {
	name := m.autoOpen
	if name == "" || m.autoOpenBy.IsZero() {
		return nil // no name, or no refresh yet
	}
	switch {
	case now.After(m.autoOpenBy) && len(m.all) == 0:
		m.autoOpen = ""
		m.status = name + " was not opened: no session is listed"
		return nil
	case now.After(m.autoOpenBy):
		m.autoOpen = ""
		m.status = name + " was not opened: a prompt or another session was in the way"
		return nil
	case len(m.all) == 0 || m.busyElsewhere():
		return nil
	}
	m.autoOpen = ""
	// Opened by hand while the name waited: not a second time.
	waitedSince := m.autoOpenBy.Add(-m.cfg.Timeouts.Command).UnixMilli()
	if hits := m.resolveByName(name); len(hits) == 1 && m.entered.At(hits[0].SessionID) >= waitedSince {
		return nil
	}
	return m.openByName(name)
}

// openNew opens the session `cav -n -a` made once its worker runs: before
// that, opening it would respawn a worker that is starting. The wait has an end.
func (m *Model) openNew(now time.Time) tea.Cmd {
	job := m.attachJob
	if job == "" {
		return nil
	}
	if now.After(m.attachBy) {
		m.attachJob = ""
		if note := m.notOpenedNote(job); note != "" {
			m.status = note
		}
		return nil
	}
	i := m.viewIndexByJobID(job)
	if i < 0 || !m.live[m.view[i].SessionID] || m.busyElsewhere() {
		return nil
	}
	m.attachJob = ""
	if m.entered.At(m.view[i].SessionID) != 0 {
		return nil // the user opened it by hand meanwhile
	}
	m.cursor = i
	return m.openCurrent()
}

// busyElsewhere reports whether the user's keys go somewhere else now: to a
// prompt, or to a session that is open from this cav (inside tmux cav keeps running).
func (m *Model) busyElsewhere() bool {
	return m.mode != modeList || m.openSessions > 0
}

// notOpenedNote says why the `-a` wait ended with the session not opened. It
// is empty when the user opened the session by hand.
func (m *Model) notOpenedNote(jobID string) string {
	sid, live := m.sessionOfJob(jobID)
	hint := ""
	if cur := m.current(); cur != nil && cur.SessionID == sid {
		hint = " (↵ opens it)"
	}
	switch {
	case sid == "":
		return "the new session did not show up in time: not opened"
	case m.entered.At(sid) != 0:
		return ""
	case !live:
		return "the new session did not start in time: not opened" + hint
	case m.viewIndexByJobID(jobID) < 0:
		return "the new session runs, but it is not in this view: not opened"
	case m.busyElsewhere():
		return "the new session runs, but a prompt or another session was open: not opened" + hint
	default:
		return "the new session started too late: not opened" + hint
	}
}

// nameOf is the display name of a session by its id, in this view or not.
func (m *Model) nameOf(sessionID string) string {
	for i := range m.all {
		if m.all[i].SessionID == sessionID {
			return m.displayName(m.all[i])
		}
	}
	return claude.Session{SessionID: sessionID}.Short()
}

// sessionOfJob finds the job among all sessions, in this view or not.
func (m *Model) sessionOfJob(jobID string) (sessionID string, live bool) {
	for i := range m.all {
		if sid := m.all[i].SessionID; m.roster[sid] == jobID {
			return sid, m.live[sid]
		}
	}
	return "", false
}

// reloadPreview reloads the shown preview once its interval has passed, and
// never while a load of it runs: for a live session a load starts `claude logs`.
func (m *Model) reloadPreview() tea.Cmd {
	s := m.current()
	if !m.showPreview() || s == nil || m.prevReq[s.SessionID] || time.Since(m.prevAt) < m.previewInterval() {
		return nil
	}
	m.prevAt = time.Now()
	m.prevReq[s.SessionID] = true
	return m.previewCmdFor(s)
}

// previewInterval is preview.refreshMs while the user is active, and the idle
// interval once they are away.
func (m *Model) previewInterval() time.Duration {
	every := m.cfg.Preview.Refresh
	if m.act != nil {
		every = max(every, idleDelay(m.cfg.List, m.act.sinceInput()))
	}
	return every
}

func (m *Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Any keypress marks the user active: stamps the idle-backoff clock and
	// wakes the refresh loop if it was napping.
	if m.act != nil {
		m.act.touch()
	}
	switch m.mode {
	case modeFilter:
		return m.handleFilterKey(msg)
	case modeSearch:
		return m.handleSearchKey(msg)
	case modeNew:
		return m.handleNewKey(msg)
	case modeConfirm:
		return m.handleConfirmKey(msg)
	case modeRename:
		return m.handleRenameKey(msg)
	case modeLabel:
		return m.handleLabelKey(msg)
	case modePickDir:
		return m.handlePickKey(msg)
	case modeNewProject:
		return m.handleNewProjectKey(msg)
	case modeNewName:
		return m.handleNewNameKey(msg)
	}
	return m.handleListKey(msg)
}

func (m *Model) handleListKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "tab":
		m.cycleDir(1)
	case "shift+tab":
		m.cycleDir(-1)
	case " ":
		m.toggleFold()
	case "W":
		// Create a git worktree from the selected node's repo. The name step
		// (required) names both the worktree directory and its new branch.
		n := m.selectedNode()
		repo, base, why := m.worktreeBase(n)
		if why != "" {
			m.status = "W: " + why
			break
		}
		m.newKind = kindWorktree
		m.wtRepo, m.wtBase = repo, base
		m.mode = modeNewName
		m.input.SetValue("")
		m.input.Placeholder = "worktree name (required) · off " + base + "…"
		return m, m.input.Focus()
	case "X":
		// Delete the selected linked worktree (never the main checkout, and only
		// when nothing depends on its directory).
		n := m.selectedNode()
		if n.kind != nodeWorktree || !n.linked {
			m.status = "X: select a linked worktree to delete"
			break
		}
		if active, _ := m.sessionsUnderByState(n.path); active > 0 {
			m.status = "X: " + n.label + " still has active sessions — remove them first (D)"
			break
		}
		m.pendingWT = n
		m.mode = modeConfirm
	case ".":
		// New session in the directory selected in the pane; on "all", in the
		// directory cav was started from.
		dir := m.dirSel
		if dir == "" {
			dir = m.launchDir
		}
		if dir != "" {
			m.newCWD = dir
			m.newKind = kindDir
			m.mode = modeNewName
			m.input.SetValue("")
			m.input.Placeholder = nameStepPlaceholder(dir)
			return m, m.input.Focus()
		}
	case "j", "down":
		m.cursor = clamp(m.cursor+1, 0, lastIndex(len(m.view)))
	case "k", "up":
		m.cursor = clamp(m.cursor-1, 0, lastIndex(len(m.view)))
	case "g", "home", "pgup":
		m.cursor = 0
	case "G", "end", "pgdown":
		m.cursor = lastIndex(len(m.view))
	case "ctrl+down":
		// ±5 jump. Bound to ctrl (macOS terminals own the ⌘ key, so cmd+arrows
		// never reach a TUI — remap them to ESC[1;5B / ESC[1;5A if ⌘ is wanted).
		m.cursor = clamp(m.cursor+5, 0, lastIndex(len(m.view)))
	case "ctrl+up":
		m.cursor = clamp(m.cursor-5, 0, lastIndex(len(m.view)))
	case "p":
		m.previewOn = !m.previewOn
	case "ctrl+u":
		m.scrollPreview(max(1, m.previewBodyHeight()/2)) // half page toward older
	case "ctrl+d":
		m.scrollPreview(-max(1, m.previewBodyHeight()/2)) // half page toward latest
	case "o":
		m.groupMode = (m.groupMode + 1) % 4 // cycle: none → dir→status → status→dir → recent
		m.recompute()
	case "s":
		m.stoppedView = !m.stoppedView
		m.cursor = 0
		m.recompute()
		m.highlightNew(time.Now()) // one that waited for the main window lands now, not a tick later
	case "x":
		// Single-session power save: stop the highlighted session's process (the
		// z/Z semantics, one target). It stays in the main pane; ↵ respawns it.
		if m.stoppedView {
			break
		}
		if s := m.current(); s != nil {
			if !hasLiveWorker(*s) {
				m.status = m.displayName(*s) + " has no process to stop"
				break
			}
			cp := *s
			m.pending = &cp
			m.pendingKill = "one"
			m.mode = modeConfirm
		}
	case "z", "Z":
		// Power save: stop session processes to spare the battery — z the idle
		// ones, Z all of them (busy included). Conversations are kept; ↵ on a
		// stopped session respawns it in place.
		if m.stoppedView {
			break
		}
		mode := "idle"
		if msg.String() == "Z" {
			mode = "all"
		}
		if len(m.killTargets(mode)) == 0 {
			m.status = "no " + map[string]string{"idle": "idle", "all": "running"}[mode] + " session processes"
			break
		}
		m.pendingKill = mode
		m.mode = modeConfirm
	case "r":
		// r clears any stale status/error, reloads the preview, and asks the
		// refresh loop for a full refresh now.
		m.status, m.err, m.prevAt = "", nil, time.Time{}
		if m.act != nil {
			m.act.refreshNow()
		}
	case "/":
		m.mode = modeFilter
		m.filter = "" // start a fresh filter — don't carry the previous query
		m.input.SetValue("")
		m.input.Placeholder = "filter name / cwd / status…"
		m.recompute()
		return m, tea.Batch(m.input.Focus(), m.ensurePreview())
	case "f":
		m.mode = modeSearch
		m.input.SetValue("")
		m.input.Placeholder = "search conversation text…"
		return m, m.input.Focus()
	case "R":
		if s := m.current(); s != nil {
			m.mode, m.editing = modeRename, s.SessionID
			m.input.SetValue(m.displayName(*s))
			m.input.Placeholder = "new name (empty clears override)…"
			m.input.CursorEnd()
			return m, m.input.Focus()
		}
	case "a":
		// New session in the highlighted session's directory: skip the picker
		// and go straight to the (required) name step.
		if s := m.current(); s != nil {
			m.newCWD = s.CWD
			m.newKind = kindDir
			m.mode = modeNewName
			m.input.SetValue("")
			m.input.Placeholder = nameStepPlaceholder(s.CWD)
			return m, m.input.Focus()
		}
	case "F":
		// Fork the highlighted session. Nothing is created until the (required)
		// name step is confirmed; the input starts as the parent's name.
		if s := m.current(); s != nil {
			cp := *s
			m.newParent = &cp
			m.newKind = kindFork
			m.mode = modeNewName
			m.input.SetValue(m.displayName(cp))
			m.input.Placeholder = "fork name (required)…"
			m.input.CursorEnd()
			return m, m.input.Focus()
		}
	case "C":
		// Clone the highlighted session (independent, top-level). Same required
		// name step as fork; the input starts as "copy-<original>".
		if s := m.current(); s != nil {
			cp := *s
			m.newParent = &cp
			m.newKind = kindClone
			m.mode = modeNewName
			m.input.SetValue("copy-" + m.displayName(cp))
			m.input.Placeholder = "clone name (required)…"
			m.input.CursorEnd()
			return m, m.input.Focus()
		}
	case "L":
		// Edit the highlighted session's labels (space-separated tags; empty clears).
		if s := m.current(); s != nil {
			m.mode, m.editing = modeLabel, s.SessionID
			m.input.SetValue(m.labels.Get(s.SessionID))
			m.input.Placeholder = "labels (space-separated; empty clears)…"
			m.input.CursorEnd()
			return m, m.input.Focus()
		}
	case "b":
		// Bring a stopped session back to the main pane (relocated as-is, keeping
		// its status); it nests into the fork tree there. d returns it — inverse of d.
		s := m.current()
		if s == nil {
			break
		}
		if !m.isStopped(*s) {
			m.status = m.displayName(*s) + " is already in the main list"
			break
		}
		sid, name := s.SessionID, m.displayName(*s)
		if err := m.unparked.Add(sid); err != nil {
			m.err = err
			break
		}
		m.stoppedView = false
		m.status = "brought " + name + " back to the main list"
		m.recompute()
		for i := range m.view {
			if m.view[i].SessionID == sid {
				m.cursor = i
				break
			}
		}
	case "n":
		m.mode = modePickDir
		m.pickAll, m.pickHit, m.pickCur = nil, nil, 0
		m.input.SetValue("")
		m.input.Placeholder = "fuzzy-find a directory…"
		m.status = "loading directories…"
		return m, tea.Batch(m.input.Focus(), dirsCmd(m.cfg.Picker.MaxDepth))
	case "N":
		m.mode = modeNewProject
		m.input.SetValue("")
		m.input.Placeholder = "new project name (creates " + homeShorten(m.cfg.ProjectRoot) + "/<name>)…"
		return m, m.input.Focus()
	case "d":
		s := m.current()
		if s == nil {
			break
		}
		// d removes a session via the confirm prompt: one with a live worker is
		// stopped (→ stopped window); any other (finished, or a non-attachable
		// interactive session) is hidden cav-locally. Dismissing needs only the
		// session id, so — unlike open/logs — this works without a job id.
		cp := *s
		m.pending = &cp
		m.mode = modeConfirm
	case "D":
		// Remove every session in a directory to the stopped window (bulk d):
		// the directory selected in the pane, or the highlighted session's when
		// on "all". Non-destructive, exactly like d per session.
		if m.stoppedView {
			break
		}
		dir := m.dirSel
		if dir == "" {
			if s := m.current(); s != nil {
				dir = s.CWD
			}
		}
		if dir == "" || !m.hasSessionIn(dir) {
			break
		}
		m.pendingDir = dir
		m.mode = modeConfirm
	case "l":
		s := m.current()
		if s == nil {
			break
		}
		if !m.canAttach(s) {
			m.status = "no logs for " + m.displayName(*s) + " — " + notAttachableReason(*s)
			break
		}
		return m, tea.ExecProcess(claude.LogsShellCmd(m.jobID(s)), func(error) tea.Msg {
			return actionMsg{} // less exit status is not meaningful here
		})
	case "enter", "right":
		if cmd := m.openCurrent(); cmd != nil {
			return m, cmd
		}
		// Nothing to open (empty list, or not attachable — openCurrent set the
		// status); fall through to refresh the preview.
	case "esc":
		m.filter, m.matchIDs, m.status = "", nil, ""
		m.recompute()
	}
	return m, m.ensurePreview()
}

// openByName opens the session `cav -o <name>` resolves to, as enter would.
// Without one match it sets the filter to the name and says so.
func (m *Model) openByName(name string) tea.Cmd {
	matches := m.resolveByName(name)
	if len(matches) == 1 {
		target := matches[0]
		m.stoppedView = m.isStopped(target)
		row := func() int {
			m.recompute()
			return slices.IndexFunc(m.view, func(s claude.Session) bool { return s.SessionID == target.SessionID })
		}
		i := row()
		if i < 0 && m.dirSel != "" {
			m.dirSel = "" // it lives outside the selected directory (the one cav started in)
			i = row()
		}
		if i >= 0 {
			m.cursor = i
			return m.openCurrent()
		}
	}
	m.filter = name
	active := func(s claude.Session) bool { return !m.isStopped(s) }
	m.stoppedView = len(matches) > 0 && !slices.ContainsFunc(matches, active) // all of them are in the stopped window
	m.recompute()
	hidden := func(s claude.Session) bool {
		return m.isStopped(s) == m.stoppedView && !slices.ContainsFunc(m.view, func(v claude.Session) bool { return v.SessionID == s.SessionID })
	}
	if m.dirSel != "" && slices.ContainsFunc(matches, hidden) {
		m.dirSel = "" // a match lives outside the selected directory
		m.recompute()
	}
	inOtherWindow := func(s claude.Session) bool { return m.isStopped(s) != m.stoppedView }
	if len(matches) == 0 {
		m.status = fmt.Sprintf("no session named %q", name)
	} else if n := len(matches) - len(slices.DeleteFunc(slices.Clone(matches), inOtherWindow)); n > 0 {
		m.status = fmt.Sprintf("%d sessions match %q: pick one (%d of them in the other window, s)", len(matches), name, n)
	} else {
		m.status = fmt.Sprintf("%d sessions match %q: pick one", len(matches), name)
	}
	return nil
}

// openCurrent opens the session under the cursor: the enter action of the
// list and the filter. It returns nil, with a note, when it cannot be opened.
func (m *Model) openCurrent() tea.Cmd {
	s := m.current()
	if s == nil {
		return nil
	}
	if why := m.whyNotOpen(s); why != "" {
		m.status = why
		return nil
	}
	claude.EnsureTrustedWorkspace(s.CWD)       // waking a session in an untrusted worktree/repo is refused
	id, label := m.jobID(s), m.displayName(*s) // attach by job id, not session id
	note := "← back from " + label
	// Stamp the entry time (cav-local) so the recently-entered sort can order by it.
	if err := m.entered.Mark(s.SessionID); err != nil {
		m.err = err
	}
	m.markInUse(id, time.Now()) // auto-stop: opening counts, even if no refresh sees the attach
	m.openSessions++
	if m.openJobs == nil {
		m.openJobs = map[string]int{}
	}
	m.openJobs[id]++
	m.cameFrom = id
	if m.selectJobID == id {
		m.selectJobID = "" // opened by hand: its highlight has nothing left to do
	}
	// A session the daemon does not list (stopped, done, dropped) is respawned
	// first. All others attach as they are. Every way to open runs this script.
	script, env := claude.OpenShell(id, label, !m.attachesBare(s))
	if m.stoppedView {
		// Resuming leaves the stopped window. The session shows in the main one
		// once it runs, and the cursor goes to it then.
		m.stoppedView = false
		m.cursor = 0
		m.recompute()
		m.selectJobID, m.selectBy = id, time.Now().Add(m.cfg.Timeouts.Command)
		note = "↩ resumed " + label
	}
	// Inside tmux the session opens beside or over cav (a popup, a pane or a
	// scratch session), and cav keeps running: stepping out is instant.
	if m.cfg.Attach.TmuxScratch && os.Getenv("TMUX") != "" {
		switch m.cfg.Attach.TmuxStyle {
		case "popup":
			// Floating popup over cav (the scratch-pad pattern): display-popup -E
			// blocks until the attach ends and closing it IS the return — cav was
			// rendering beneath the whole time. No watcher needed.
			return m.popupAttachCmd(id, label, note, script, env)
		case "pane":
			// Split pane in the same window: cav stays alongside at reduced
			// width; the session pane closes on exit and cav re-expands.
			if watch := m.paneAttachCmd(id, note, script, env); watch != nil {
				return watch
			}
		default:
			if watch := m.openInTmuxScratch(id, note, script, env); watch != nil {
				return watch
			}
		}
		// Scratch setup failed (error already surfaced) — fall through to the
		// classic handoff so the session still opens.
	}
	// Stepping out never moves the cursor: the exit callback carries only the
	// back-note.
	return tea.ExecProcess(claude.ShellCmd(script, env), func(error) tea.Msg {
		return steppedOut(note, id)
	})
}

// attachesBare reports whether s is opened with no respawn: the daemon lists
// it, a worker of it runs by now, or cav does not know what the daemon lists.
// A respawn restarts a worker that runs, so it is only for what is known gone.
func (m *Model) attachesBare(s *claude.Session) bool {
	if m.noListing || m.live[s.SessionID] {
		return true
	}
	runs, known := workerRuns(m.jobID(s))
	// Records that are there but cannot tell now: its worker may run.
	return runs || (!known && recordsKept())
}

// whyNotOpen says why s cannot be opened now, "" when it can.
func (m *Model) whyNotOpen(s *claude.Session) string {
	switch name := m.displayName(*s); {
	case !m.canAttach(s):
		return "can't open " + name + ": " + notAttachableReason(*s)
	case m.auto.busy && m.jobID(s) == m.auto.target:
		// The stop is on its way: an attach now would be cut off under the user.
		return "auto-stop is stopping " + name + " right now: press ↵ again in a moment"
	}
	return ""
}

// popupFailWindow tells a popup that could not open from an attach that ran
// and ended: tmux fails at once in the first case. Tests widen it.
var popupFailWindow = 2 * time.Second

// popupAttachCmd runs the watchdog attach inside a floating tmux popup over
// cav (tmux display-popup -E): keys go to the popup, cav keeps rendering
// beneath, and when the attach ends (← kills the relaunched view, ctrl+z, or
// a normal exit) the popup closes — the return is instant because nothing was
// suspended. The command blocks in a goroutine until then, so its return IS
// the exit callback. A popup that fails to open (e.g. cav itself is inside a
// popup — tmux won't nest them) surfaces the error with a hint.
func (m *Model) popupAttachCmd(jobID, title, note, script string, env []string) tea.Cmd {
	args := []string{"display-popup", "-E",
		"-w", m.cfg.Attach.PopupWidth, "-h", m.cfg.Attach.PopupHeight,
		"-T", " " + strings.ReplaceAll(title, "#", "##") + " "} // -T is a tmux format: a # in a name must stay text
	// The popup inherits the tmux *server's* environment, which can differ from
	// cav's; pass through what the wrapper and claude need (see openInTmuxScratch).
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "CLAUDE_BIN", "PATH"} {
		if v, ok := os.LookupEnv(k); ok {
			args = append(args, "-e", k+"="+v)
		}
	}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	args = append(args, "sh", "-c", script)
	start := time.Now()
	return func() tea.Msg {
		if out, err := exec.Command("tmux", args...).CombinedOutput(); err != nil && time.Since(start) < popupFailWindow {
			// Failed to open at all (vs. the attach running and ending) — report,
			// with the likeliest cause called out.
			return actionMsg{leftJob: jobID, err: fmt.Errorf("the popup closed at once: %v %s (the attach failed, or cav runs inside a popup: they can't nest, set attach.tmuxStyle to \"switch\")",
				err, strings.TrimSpace(string(out)))}
		}
		return steppedOut(note, jobID)
	}
}

// paneAttachCmd runs the open script in a new pane beside cav (attach.paneSize
// wide). cav keeps running. It returns nil, with the error set, when the split failed.
func (m *Model) paneAttachCmd(jobID, note, script string, env []string) tea.Cmd {
	args := []string{"split-window", "-h", "-l", m.cfg.Attach.PaneSize, "-P", "-F", "#{pane_id}"}
	if p := os.Getenv("TMUX_PANE"); p != "" {
		args = append(args, "-t", p) // split cav's own pane, wherever focus is
	}
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "CLAUDE_BIN", "PATH"} {
		if v, ok := os.LookupEnv(k); ok {
			args = append(args, "-e", k+"="+v)
		}
	}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	args = append(args, "sh", "-c", script)
	out, err := exec.Command("tmux", args...).CombinedOutput()
	if err != nil {
		m.err = fmt.Errorf("tmux pane: %v: %s", err, strings.TrimSpace(string(out)))
		return nil
	}
	paneID := strings.TrimSpace(string(out))
	armFastClose(paneID)
	if m.cfg.Attach.PaneZoom {
		// Fullscreen the session (tmux zoom): cav hides beneath instead of
		// squeezing beside; prefix+z toggles the split back, and the window
		// unzooms on its own when the pane closes.
		_ = exec.Command("tmux", "resize-pane", "-Z", "-t", paneID).Run()
	}
	return watchPaneCmd(paneID, jobID, note)
}

// armFastClose makes ← close an attach pane instantly. Detaching makes
// `claude attach` run multi-second cleanup flushes before it exits, so waiting
// for the process leaves the pane hanging dead for seconds. The moment the
// detach starts, though, the client leaves the alternate screen — so a
// pipe-pane trigger on ESC[?1049l kills the pane right there. Hard-killing
// the client is safe (the session's worker is daemon-side, same guarantee the
// ←-watchdog relies on), and its stray terminal replies die with the pane's
// tty, nowhere near cav's. remain-on-exit is forced off so a dead pane can't
// linger and wedge the watcher under configs that keep panes around.
func armFastClose(paneID string) {
	_ = exec.Command("tmux", "set-option", "-p", "-t", paneID, "remain-on-exit", "off").Run()
	// Byte-oriented matcher, not grep: the escape sequence arrives with no
	// trailing newline, and a line-based reader would sit on the partial line
	// until EOF — exactly the wait this exists to remove. sysread returns on
	// whatever bytes are available; the 7-byte tail survives chunk boundaries.
	// Two embedding traps: the pipe command string is format-expanded by tmux,
	// which eats a single "%" (escape the pane id as "%%N"), and the pipe job
	// runs without $TMUX, so a bare `tmux` would talk to the default server —
	// address ours explicitly via the socket path from cav's own $TMUX.
	esc := func(s string) string { return strings.ReplaceAll(s, "%", "%%") }
	sock := strings.SplitN(os.Getenv("TMUX"), ",", 2)[0]
	trigger := `perl -e 'while (sysread(STDIN, my $b, 1024)) { $t .= $b; ` +
		`if (index($t, "\x1b[?1049l") >= 0) { system("tmux", "-S", "` + esc(sock) + `", "kill-pane", "-t", "` + esc(paneID) + `"); exit 0 } ` +
		`$t = substr($t, -7); }'`
	_ = exec.Command("tmux", "pipe-pane", "-t", paneID, trigger).Run()
}

// watchPaneCmd resolves once the session pane is gone, with the back-note and
// the job the user stepped out of. The cursor stays wherever the user has it.
func watchPaneCmd(paneID, jobID, note string) tea.Cmd {
	return func() tea.Msg {
		for {
			out, err := exec.Command("tmux", "display", "-p", "-t", paneID, "#{pane_id}").Output()
			if err != nil || strings.TrimSpace(string(out)) != paneID {
				return steppedOut(note, jobID)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
}

// openInTmuxScratch runs the watchdog attach inside a throwaway tmux session
// (cav-scratch-<job>) and switches this client to it. detach-on-destroy off on
// the scratch means tmux switches the client straight back here when the attach
// ends — cav never suspended. Returns the watcher command that fires the
// back-note once the scratch is gone, or nil if setup failed.
func (m *Model) openInTmuxScratch(jobID, note, script string, env []string) tea.Cmd {
	name := "cav-scratch-" + jobID
	_ = exec.Command("tmux", "kill-session", "-t", name).Run() // stale leftover from a crash
	args := []string{"new-session", "-d", "-s", name, "-P", "-F", "#{pane_id}"}
	// The scratch inherits the tmux *server's* environment, which can differ
	// from cav's (e.g. under a test harness). Pass through the vars that shape
	// what the wrapper and claude see, alongside the CAV_* script vars.
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "CLAUDE_BIN", "PATH"} {
		if v, ok := os.LookupEnv(k); ok {
			args = append(args, "-e", k+"="+v)
		}
	}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	args = append(args, "sh", "-c", script)
	out, err := exec.Command("tmux", args...).CombinedOutput()
	if err != nil {
		m.err = fmt.Errorf("tmux scratch: %v: %s", err, out)
		return nil
	}
	armFastClose(strings.TrimSpace(string(out))) // ← closes the scratch instantly too
	// Without this, a session dying under an attached client would detach the
	// client entirely instead of returning it to cav.
	_ = exec.Command("tmux", "set-option", "-t", name, "detach-on-destroy", "off").Run()
	if out, err := exec.Command("tmux", "switch-client", "-t", name).CombinedOutput(); err != nil {
		// The scratch is running but this client couldn't switch (rare). Leave a
		// pointer instead of failing the open.
		m.status = "attached in tmux session " + name + " (switch failed: " + strings.TrimSpace(string(out)) + ")"
	}
	return watchScratchCmd(name, jobID, note)
}

// watchScratchCmd resolves once the scratch session ends, with the back-note:
// the tmux analogue of the ExecProcess exit callback.
func watchScratchCmd(name, jobID, note string) tea.Cmd {
	return func() tea.Msg {
		for {
			if err := exec.Command("tmux", "has-session", "-t", name).Run(); err != nil {
				return steppedOut(note, jobID)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
}

func (m *Model) handleFilterKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.filter = ""
		m.input.Blur()
		m.recompute()
		return m, nil
	case "enter":
		// Open the selected session directly — a single enter from the filter,
		// rather than confirming the filter and pressing enter again in the list.
		cmd := m.openCurrent()
		m.mode = modeList
		m.input.Blur()
		return m, cmd
	case "tab":
		// Confirm the filter and drop to the list WITHOUT opening anything; the
		// filter stays applied. (shift+enter can't be detected by bubbletea v1, so
		// tab is the "confirm but don't open" key — enter opens, tab doesn't.)
		m.mode = modeList
		m.input.Blur()
		return m, nil
	// Navigate the live-filtered list without leaving the prompt (fuzzy-finder
	// style), so the user needn't press enter just to move the selection.
	case "up", "ctrl+k", "ctrl+p":
		m.cursor = clamp(m.cursor-1, 0, lastIndex(len(m.view)))
		return m, m.ensurePreview()
	case "down", "ctrl+j", "ctrl+n":
		m.cursor = clamp(m.cursor+1, 0, lastIndex(len(m.view)))
		return m, m.ensurePreview()
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.filter = m.input.Value()
	m.recompute()
	return m, tea.Batch(cmd, m.ensurePreview())
}

func (m *Model) handleSearchKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.input.Blur()
		return m, nil
	case "enter":
		q := m.input.Value()
		m.mode = modeList
		m.input.Blur()
		if q == "" {
			m.matchIDs = nil
			m.recompute()
			return m, nil
		}
		m.status = "searching transcripts…"
		return m, searchCmd(q)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *Model) handleNewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.input.Blur()
		return m, nil
	case "enter":
		prompt := m.input.Value()
		m.mode = modeList
		m.input.Blur()
		if m.newKind == kindProject {
			m.status = "creating project…"
			return m, newProjectCmd(m.newCWD, m.newName, prompt, m.cfg.ProjectRoot, m.cfg.NewSession, m.cfg.Timeouts.Command)
		}
		m.status = "creating session…"
		return m, createCmd(m.newCWD, m.newName, prompt, m.cfg.NewSession, m.cfg.Timeouts.Command, false)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// handleNewNameKey is the name step every create flow passes through. The name
// is required: an empty enter refuses, esc cancels the creation entirely (for
// fork/clone nothing has been created yet). With a name, fork/clone fire
// immediately; the dir/project flows advance to the prompt step (modeNew).
func (m *Model) handleNewNameKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.newParent = nil
		m.input.Blur()
		return m, nil
	case "enter":
		name := strings.TrimSpace(m.input.Value())
		if name == "" {
			m.status = "a name is required (esc cancels)"
			return m, nil
		}
		if m.newKind == kindFork || m.newKind == kindClone {
			p := m.newParent
			m.newParent = nil
			m.mode = modeList
			m.input.Blur()
			if p == nil {
				return m, nil
			}
			verb := "cloning "
			if m.newKind == kindFork {
				verb = "forking "
			}
			m.status = verb + m.displayName(*p) + " → " + name + "…"
			return m, forkCmd(p.SessionID, m.jobID(p), p.CWD, m.displayName(*p), name,
				m.newKind == kindFork, m.cfg.Timeouts.Command)
		}
		if m.newKind == kindWorktree {
			repo, base := m.wtRepo, m.wtBase
			m.mode = modeList
			m.input.Blur()
			m.status = "creating worktree " + name + " off " + base + "…"
			return m, addWorktreeCmd(repo, name, base)
		}
		m.newName = name
		m.mode = modeNew
		m.input.SetValue("")
		m.input.Placeholder = "initial prompt (optional)…"
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// handleNewProjectKey handles the N flow: type a name → make the directory under
// projectRoot, start a session there, and open it.
func (m *Model) handleNewProjectKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.input.Blur()
		return m, nil
	case "enter":
		project := strings.TrimSpace(m.input.Value())
		if project == "" {
			m.mode = modeList
			m.input.Blur()
			return m, nil
		}
		m.newCWD = filepath.Join(m.cfg.ProjectRoot, project)
		m.newKind = kindProject
		m.mode = modeNewName
		m.input.SetValue(filepath.Base(m.newCWD)) // default session name = the new dir's name
		m.input.Placeholder = "session name (required)…"
		m.input.CursorEnd()
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// removeOne moves one session to the stopped window, exactly as the d confirm
// does: a brought-back (unparked) session returns there, a live one is stopped,
// any other is marked dismissed. It sets the footer status and returns the stop
// command when one is needed. Shared by the single d and the bulk D confirms.
func (m *Model) removeOne(s claude.Session) tea.Cmd {
	if m.auto.busy && m.jobID(&s) == m.auto.target {
		m.auto.removed = true // the round must not keep it in the main pane
	}
	if m.unparked.Has(s.SessionID) {
		if err := m.unparked.Remove(s.SessionID); err != nil {
			m.err = err
			return nil
		}
		// A session resumed after a stop in place still had the mark but is
		// not stopped: it goes on to be stopped or dismissed like any other.
		if m.isStopped(s) {
			m.status = "moved " + m.displayName(s) + " back to the stopped window (s)"
			return nil
		}
	}
	// Persist the display name cav-locally so the stopped-window entry doesn't
	// revert to the short id (a live session's daemon name often isn't in
	// state.json). Only when there's no override yet and the name is real.
	if m.names.Get(s.SessionID) == "" {
		if n := m.displayName(s); n != s.Short() {
			_ = m.names.Set(s.SessionID, n)
		}
	}
	if hasLiveWorker(s) {
		m.justStopped[s.SessionID] = true // hide now; refresh reconciles once state.json updates
		m.status = "stopping " + m.displayName(s) + "…"
		return stopCmd(m.jobID(&s))
	}
	if err := m.dismissed.Add(s.SessionID); err != nil {
		m.err = err
		return nil
	}
	m.status = "moved " + m.displayName(s) + " to the stopped window (press s)"
	return nil
}

func (m *Model) handleConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Delete worktree (X): git worktree remove the selected linked worktree.
	if m.pendingWT.path != "" {
		wt := m.pendingWT
		m.mode, m.pendingWT = modeList, dirNode{}
		switch msg.String() {
		case "y", "Y", "enter":
		default:
			return m, nil
		}
		m.status = "removing worktree " + wt.label + "…"
		return m, removeWorktreeCmd(wt.repo, wt.path)
	}
	// Bulk directory remove (D): move every session in the directory to the
	// stopped window, each via removeOne.
	if m.pendingDir != "" {
		dir := m.pendingDir
		m.mode, m.pendingDir = modeList, ""
		switch msg.String() {
		case "y", "Y", "enter":
		default:
			return m, nil
		}
		var cmds []tea.Cmd
		n := 0
		for _, s := range m.sessionsUnder(dir) {
			if c := m.removeOne(s); c != nil {
				cmds = append(cmds, c)
			}
			n++
		}
		if m.dirSel == dir {
			m.dirSel = "" // the selected directory is now empty: back to all
		}
		m.status = fmt.Sprintf("moved %d session(s) in %s to the stopped window (press s)", n, homeShorten(dir))
		m.recompute()
		return m, tea.Batch(cmds...)
	}
	// Power-save confirms (x/z/Z) — distinct from the single-session d confirm.
	if m.pendingKill != "" {
		mode := m.pendingKill
		target := m.pending
		m.mode, m.pendingKill, m.pending = modeList, "", nil
		switch msg.String() {
		case "y", "Y", "enter":
		default:
			return m, nil
		}
		// "one" (x): just the snapshotted session — same stay-in-main semantics.
		if mode == "one" {
			if target == nil {
				return m, nil
			}
			jid := m.roster[target.SessionID]
			if jid == "" {
				m.status = "can't stop " + m.displayName(*target) + " — no job id"
				return m, nil
			}
			if err := m.unparked.Add(target.SessionID); err != nil {
				m.err = err
				return m, nil
			}
			m.status = "stopping " + m.displayName(*target) + "…"
			m.recompute()
			return m, stopCmd(jid)
		}
		targets := m.killTargets(mode)
		var cmds []tea.Cmd
		stopped := 0
		for _, s := range targets {
			jid := m.roster[s.SessionID]
			if jid == "" {
				continue // no job id — nothing claude stop could act on
			}
			// Keep it in the main pane: state.json will flip to "stopped", and the
			// unpark mark overrides the stopped-window classification. ↵ respawns.
			if err := m.unparked.Add(s.SessionID); err != nil {
				m.err = err
				return m, nil
			}
			cmds = append(cmds, stopCmd(jid))
			stopped++
		}
		label := "idle "
		if mode == "all" {
			label = ""
		}
		m.status = fmt.Sprintf("stopping %d %ssession process(es)…", stopped, label)
		m.recompute()
		return m, tea.Batch(cmds...)
	}
	switch msg.String() {
	case "y", "Y", "enter":
		s := m.pending
		m.mode = modeList
		m.pending = nil
		if s == nil {
			return m, nil
		}
		cmd := m.removeOne(*s)
		m.recompute()
		return m, cmd
	default:
		m.mode = modeList
		m.pending = nil
		return m, nil
	}
}

func (m *Model) handleRenameKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.input.Blur()
		return m, nil
	case "enter":
		// The session R was pressed on: the cursor row can be another one by now.
		if m.editing != "" {
			if err := m.names.Set(m.editing, strings.TrimSpace(m.input.Value())); err != nil {
				m.err = err
			} else {
				m.status = "renamed"
			}
		}
		m.mode = modeList
		m.input.Blur()
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *Model) handleLabelKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.input.Blur()
		return m, nil
	case "enter":
		if m.editing != "" {
			if err := m.labels.Set(m.editing, strings.Join(strings.Fields(m.input.Value()), " ")); err != nil {
				m.err = err
			} else {
				m.status = "labeled"
			}
			m.recompute() // an active / filter may match differently now
		}
		m.mode = modeList
		m.input.Blur()
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *Model) handlePickKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeList
		m.input.Blur()
		m.status = ""
		return m, nil
	case "up", "ctrl+k", "ctrl+p":
		m.pickCur = clamp(m.pickCur-1, 0, lastIndex(len(m.pickHit)))
		return m, nil
	case "down", "ctrl+j", "ctrl+n":
		m.pickCur = clamp(m.pickCur+1, 0, lastIndex(len(m.pickHit)))
		return m, nil
	case "enter":
		if m.pickCur < 0 || m.pickCur >= len(m.pickHit) {
			return m, nil
		}
		m.newCWD = m.pickHit[m.pickCur]
		m.newKind = kindDir
		m.mode = modeNewName
		m.input.SetValue("")
		m.input.Placeholder = "session name (required)…"
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.recomputePick()
	return m, cmd
}

func countLive(all []claude.Session, ids map[string]bool) int {
	n := 0
	for _, s := range all {
		if ids[s.SessionID] {
			n++
		}
	}
	return n
}
