package ui

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/omeryahud/cav/internal/claude"
	"github.com/omeryahud/cav/internal/config"
	"github.com/omeryahud/cav/internal/unpark"
)

func keys(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

// typeText puts text into the open prompt, as if typed.
func typeText(m *Model, text string) {
	m.input.SetValue(text)
}

// A refresh can move another session under the cursor while a prompt is
// open. The rename and the labels must go to the session the key was pressed on.
func TestRenameAndLabelActOnTheSessionTheyWereStartedOn(t *testing.T) {
	for key, read := range map[string]func(m *Model, sid string) string{
		"R": func(m *Model, sid string) string { return m.names.Get(sid) },
		"L": func(m *Model, sid string) string { return m.labels.Get(sid) },
	} {
		m, fresh, listing := attachModel(t)
		m.input = textinput.New()
		old := m.all[0].SessionID
		m.Update(listing(true))
		m.cursor = 0
		m.Update(keys(key))
		typeText(m, "mine")

		m.cursor = 1 // the list moved under the prompt
		if head := strings.Join(m.headerLines(), "\n"); key == "L" && !strings.Contains(head, "labels for aaa:") {
			t.Errorf("the labels prompt must name its session, not the row under the cursor:\n%s", head)
		}
		if err := m.names.Set(old, strings.Repeat("long", 20)); err != nil {
			t.Fatal(err)
		}
		if head := strings.Join(m.headerLines(), "\n"); key == "L" && strings.Contains(head, strings.Repeat("long", 8)) {
			t.Errorf("a long name must be cut in the labels prompt, or it pushes the input off the screen:\n%s", head)
		}
		if err := m.names.Set(old, ""); err != nil {
			t.Fatal(err)
		}
		m.Update(enterKey())
		if got, other := read(m, old), read(m, fresh); got != "mine" || other != "" {
			t.Errorf("%s: the session it was started on has %q, the one under the cursor %q; want only the first changed", key, got, other)
		}
	}
}

// The cursor must not jump under an open prompt: enter in the filter opens
// the row under it. The jump comes when the prompt is closed, or never.
func TestHighlightWaitsForThePromptAndGivesUpInTime(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(listing(true))
	m.cursor = 0
	m.mode = modeFilter
	m.Update(createdMsg{jobID: "job1", label: "fresh"})
	m.Update(listing(true))
	if m.cursor != 0 || m.selectJobID != "job1" {
		t.Fatalf("a prompt is open: cursor at %d, waiting for %q; want the highlight to wait", m.cursor, m.selectJobID)
	}
	m.status = ""
	if !m.needsTick() {
		t.Fatal("the tick must run while a highlight waits: it is what does it once the prompt is closed")
	}

	m.mode = modeList
	m.Update(tickMsg{})
	if cur := m.current(); cur == nil || cur.SessionID != fresh || m.selectJobID != "" {
		t.Errorf("the prompt is closed: cursor on %+v, want the new session", cur)
	}

	// A session that never shows in this view: no jump minutes later.
	m.Update(createdMsg{jobID: "job9", label: "lost"})
	m.cursor = 0
	m.selectBy = time.Now().Add(-time.Second)
	m.Update(tickMsg{})
	if m.selectJobID != "" {
		t.Errorf("after its time the highlight must be given up, still waiting for %q", m.selectJobID)
	}
}

// `cav -o name` opens its session at the first refresh. Keys typed into a
// prompt that is open by then must not go to the session.
func TestOpenByNameWaitsWhileAPromptIsOpen(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.autoOpen = "fresh"
	m.mode = modeFilter
	m.Update(listing(true))
	if opened(m, fresh) || m.autoOpen != "fresh" {
		t.Fatalf("a prompt is open: opened = %v, still to open %q; want the open to wait", opened(m, fresh), m.autoOpen)
	}
	// Enter in the filter opens the other session: -o must not open over it.
	m.cursor = 0
	m.Update(enterKey())
	if m.Update(listing(true)); m.openSessions != 1 || opened(m, fresh) {
		t.Fatalf("another session is open (%d): opened = %v; want the open to wait", m.openSessions, opened(m, fresh))
	}
	m.status = ""
	if m.Update(steppedOut("", "job0")); !m.needsTick() {
		t.Fatal("the tick must run while -o waits: it is what opens the session once nothing is in the way")
	}
	if m.Update(tickMsg{}); !opened(m, fresh) || m.autoOpen != "" {
		t.Error("nothing is in the way now: the next tick must open the session")
	}

	// The wait has an end: no open minutes later, under the user's hands.
	m, fresh, listing = attachModel(t)
	m.autoOpen = "fresh"
	m.mode = modeFilter
	m.Update(listing(true))
	m.autoOpenBy = time.Now().Add(-time.Second)
	if m.Update(tickMsg{}); m.autoOpen != "" || !strings.Contains(m.status, "fresh was not opened") {
		t.Errorf("after its time: still to open %q, note %q; want the open given up, with a note", m.autoOpen, m.status)
	}
	m.mode = modeList
	m.Update(listing(true))
	if m.Update(tickMsg{}); opened(m, fresh) {
		t.Error("the open was given up: it must not come later")
	}

	// Opened by hand while the name waited: not a second time.
	m, fresh, listing = attachModel(t)
	m.autoOpen = "fresh"
	m.mode = modeFilter
	m.Update(listing(true))
	m.cursor = 1
	if m.Update(enterKey()); !opened(m, fresh) || m.openSessions != 1 {
		t.Fatalf("setup: enter in the filter should open the named session, %d open", m.openSessions)
	}
	m.Update(steppedOut("", "job1"))
	if m.Update(tickMsg{}); m.openSessions != 0 || m.autoOpen != "" {
		t.Errorf("the user opened it by hand and left: %d sessions open, still to open %q; want no second open", m.openSessions, m.autoOpen)
	}
}

// `cav -o name` from another directory: the session is outside the directory
// cav starts with as its selection. It must open, with every directory shown.
func TestOpenByNameFindsASessionOutsideTheSelectedDirectory(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.all[0].CWD, m.all[1].CWD = "/work/a", "/work/b"
	m.launchDir, m.dirSel = "/elsewhere", "/elsewhere"
	m.autoOpen = "fresh"
	if err := m.entered.Mark(fresh); err != nil { // opened on an earlier day: that is no reason to skip it
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if m.Update(listing(true)); m.openSessions != 1 || m.dirSel != "" {
		t.Errorf("%d sessions open, selection %q; want the session opened and every directory shown", m.openSessions, m.dirSel)
	}

	// Several matches, all outside: the list to pick from must show them.
	m, _, listing = attachModel(t)
	m.all[0].Name, m.all[1].Name = "deploy-a", "deploy-b"
	m.all[0].CWD, m.all[1].CWD = "/work/a", "/work/b"
	m.launchDir, m.dirSel = "/elsewhere", "/elsewhere"
	m.autoOpen = "deploy"
	if m.Update(listing(true)); len(m.view) != 2 || m.filter != "deploy" || m.openSessions != 0 {
		t.Errorf("two matches: %d rows shown, filter %q, %d open; want both rows to pick from", len(m.view), m.filter, m.openSessions)
	}

	// A stopped session is found in the stopped window and resumed.
	m, fresh, listing = attachModel(t)
	stopped := listing(false)
	stopped.live = map[string]bool{}
	stopped.states = map[string]string{fresh: "stopped"}
	m.autoOpen = "fresh"
	if m.Update(stopped); m.openSessions != 1 || m.stoppedView {
		t.Errorf("a stopped session: %d open, in the stopped window = %v; want it resumed, back in the main window", m.openSessions, m.stoppedView)
	}

	// Before the first refresh nothing waits on the clock, whatever ticks.
	m = openModel(t)
	m.autoOpen = "fresh"
	if m.Update(tickMsg{}); m.needsTick() || m.autoOpen != "fresh" || m.filter != "" {
		t.Errorf("no refresh yet: tick wanted = %v, still to open %q, filter %q; want the name kept and nothing else", m.needsTick(), m.autoOpen, m.filter)
	}
	// With no session at all there is nothing to resolve: the name waits, and
	// the wait has an end. A session made much later is not hidden by a filter.
	empty := refreshResult{roster: claude.Roster{}, states: map[string]string{}, live: map[string]bool{}}
	if m.Update(empty); m.autoOpen != "fresh" || m.autoOpenBy.IsZero() || m.filter != "" || !m.needsTick() {
		t.Errorf("an empty list: still to open %q, clock started = %v, filter %q; want the name kept and its wait started", m.autoOpen, !m.autoOpenBy.IsZero(), m.filter)
	}
	started := m.autoOpenBy
	if m.Update(empty); !m.autoOpenBy.Equal(started) {
		t.Error("the wait starts with the first refresh, not again with every one: it would never end")
	}
	m.autoOpenBy = time.Now().Add(-time.Second)
	if m.Update(tickMsg{}); m.autoOpen != "" || m.filter != "" || !strings.Contains(m.status, "no session is listed") {
		t.Errorf("after its time: still to open %q, filter %q, note %q; want the open given up with a note, and no filter", m.autoOpen, m.filter, m.status)
	}
	if got := m.nameOf("abcdef12-3456"); got != "abcdef12" {
		t.Errorf("nameOf a session that is not listed = %q, want its short id", got)
	}
}

// git changes no file cav watches. A refresh that started before W or X does
// not know the change, and must not undo it on the screen.
func TestAWorktreeChangeOutlastsAStaleRefresh(t *testing.T) {
	const repo, feat = "/r/cav", "/r/cav/.claude/worktrees/feat"
	m := treeModel(t, repo, []claude.Worktree{{Path: repo, Branch: "master"}}, repo)
	m.act = newActivity()
	// Each refresh brings its own map, as the loop's results do.
	refresh := func(withFeat bool) refreshResult {
		wts := []claude.Worktree{{Path: repo, Branch: "master"}}
		if withFeat {
			wts = append(wts, claude.Worktree{Path: feat, Branch: "feat"})
		}
		return refreshResult{sessions: m.all, roster: m.roster, states: m.states, live: m.live, repoOf: m.repoOf,
			worktrees: map[string][]claude.Worktree{repo: wts}}
	}
	has := func() bool { return m.isWorktreePath(feat) }

	m.Update(worktreeAddedMsg{repo: repo, path: feat, branch: "feat"})
	select {
	case <-m.act.again:
	default:
		t.Error("W must ask for a refresh: no watched file shows a new worktree")
	}
	if !rescanWorktrees.Swap(false) {
		t.Error("W must ask the next refresh for a full worktree scan")
	}
	m.Update(refresh(false))
	stale := refresh(false)
	theirs := append(make([]claude.Worktree, 0, 4), stale.worktrees[repo]...) // the loop's list, with room to grow
	stale.worktrees[repo] = theirs
	m.Update(stale)
	if !has() || m.dirSel != feat {
		t.Fatalf("two refreshes from before W: worktree shown = %v, selection %q; want the new worktree kept and selected", has(), m.dirSel)
	}
	if theirs[:2][1] != (claude.Worktree{}) {
		t.Error("the model must change its own copy of a worktree list: the loop still uses this one")
	}
	m.Update(refresh(true))
	if m.wtChange.path != "" || len(m.worktrees[repo]) != 2 {
		t.Errorf("the refresh shows the worktree: change still kept = %q, %d worktrees; want it settled, listed once", m.wtChange.path, len(m.worktrees[repo]))
	}

	m.Update(worktreeRemovedMsg{repo: repo, path: feat})
	stale = refresh(true) // from before X
	theirs = stale.worktrees[repo]
	m.Update(stale)
	if has() {
		t.Error("a refresh from before X must not bring the removed worktree back")
	}
	if len(theirs) != 2 || theirs[1].Path != feat {
		t.Error("the model must change its own copy of a worktree list: the loop still uses this one")
	}
	m.Update(refresh(false)) // git agrees now
	m.Update(refresh(true))  // a worktree with that path made again outside cav
	if !has() {
		t.Error("once a refresh agreed with X, a later worktree at that path must show")
	}

	// A change that no refresh comes to show is given up: git is what counts.
	m.Update(worktreeRemovedMsg{repo: repo, path: feat})
	m.wtChange.until = time.Now().Add(-time.Second)
	m.Update(refresh(true))
	if !has() || m.wtChange.path != "" {
		t.Errorf("an old change: worktree shown = %v, change kept = %q; want what git lists", has(), m.wtChange.path)
	}
}

// A stop round is under way for a session: an attach now would be cut off
// under the user. Enter must wait for the round, then it opens the session.
func TestOpenWaitsForARunningStopRound(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX", "")
	now := time.Now()
	m := autoStopModel(t, now)
	m.live["a-sid"] = true
	m.recompute()
	m.auto.busy, m.auto.target = true, "bbbb0001"
	if cmd := m.openCurrent(); cmd == nil {
		t.Fatal("the round stops another session: this one must open")
	}
	m.Update(steppedOut("← back from a", "aaaa0001"))

	m.auto.target = "aaaa0001"
	if cmd := m.openCurrent(); cmd != nil || !strings.Contains(m.status, "auto-stop is stopping") || m.openSessions != 0 {
		t.Fatalf("a round runs: command = %v, note %q; want the open refused with a note", cmd != nil, m.status)
	}
	m.autoStopDone(autoStoppedMsg{target: stopTarget{sessionID: "a-sid", jobID: "aaaa0001"}, outcome: inUse}, now)
	if cmd := m.openCurrent(); cmd == nil {
		t.Error("the round is over: the session must open")
	}
}

// d on a session during its stop round: the round's keep-here mark must not
// hold it in the main pane, however the round ends and whatever comes first.
func TestRemoveDuringAStopRoundWins(t *testing.T) {
	now := time.Now()
	round := func(t *testing.T) (*Model, tea.Cmd) {
		m := autoStopModel(t, now)
		quietJob(t, m)
		m.refreshes = make(chan refreshResult)
		close(m.refreshes)
		cmd := m.autoStopIdle(now, now, now)
		if cmd == nil || m.auto.target != "aaaa0001" {
			t.Fatalf("setup: a round should start and name its target, got %q", m.auto.target)
		}
		if stop := m.removeOne(m.all[0]); stop == nil || !m.justStopped["a-sid"] || m.status != "stopping a…" {
			t.Fatalf("setup: d should stop the session, note %q", m.status)
		}
		return m, cmd
	}
	marked := func(m *Model) bool { m.unparked.Reload(); return m.unparked.Has("a-sid") }

	m, cmd := round(t)
	m.Update(cmd())
	if marked(m) {
		t.Error("the mark of the round must be taken away: the user moved the session to the stopped window")
	}
	if m.auto.busy || m.auto.target != "" || m.auto.removed || m.status != "stopping a…" {
		t.Errorf("after the round: busy = %v, target %q, removed = %v, note %q; want the round over and the note of d left alone",
			m.auto.busy, m.auto.target, m.auto.removed, m.status)
	}

	// The refresh that shows the stop is handled before the round's message.
	m, cmd = round(t)
	msg := cmd()
	shown := refreshOf(m)
	shown.states = map[string]string{"a-sid": "stopped"}
	m.Update(shown)
	if m.Update(msg); marked(m) || strings.Contains(m.status, "auto-stopped") {
		t.Errorf("the refresh came first: mark = %v, note %q; want no mark and no auto-stop note", marked(m), m.status)
	}
	if len(m.view) != 0 {
		t.Error("the mark is gone: the session must leave the main pane at once, not at the next refresh")
	}

	// The round's stop fails after its mark was saved.
	m, cmd = round(t)
	failed := cmd().(autoStoppedMsg)
	failed.err = errors.New("claude stop: signal: killed")
	if m.Update(failed); marked(m) {
		t.Error("the round's stop failed: its mark must still go, the user asked for the stopped window")
	}

	// Another cav stopped the session first and saved the mark: d still wins.
	m, _ = round(t)
	if err := unpark.Load().Add("a-sid"); err != nil {
		t.Fatal(err)
	}
	m.Update(autoStoppedMsg{target: stopTarget{sessionID: "a-sid", jobID: "aaaa0001"}, outcome: alreadyDown})
	if marked(m) {
		t.Error("the round found the session stopped: the mark must still go, the user asked for the stopped window")
	}

	// d with no round running notes nothing, also on a session with no job id.
	m = autoStopModel(t, now)
	m.roster = claude.Roster{}
	if m.removeOne(m.all[0]); m.auto.removed {
		t.Error("no round runs: d must not mark the next round's target as removed")
	}

	// d on another session leaves the round and its mark alone.
	m = autoStopModel(t, now, "a", "b")
	quietJob(t, m)
	cmd = m.autoStopIdle(now, now, now)
	m.removeOne(m.all[1])
	if m.Update(cmd()); !marked(m) || m.status != "auto-stopped a" {
		t.Errorf("d on another session: mark = %v, note %q; want the stopped session kept in the main pane", marked(m), m.status)
	}
}

// The session the user opened last keeps the cursor when the list is sorted
// again. Any other row stays a row: a list left alone must not scroll by itself.
func TestTheCursorStaysOnTheSessionTheUserCameFrom(t *testing.T) {
	m, fresh, listing := attachModel(t)
	old := m.all[0].SessionID
	m.groupMode = groupStatusDir
	m.Update(listing(true))
	works := func(row int) refreshResult { // that session works and moves to the top, the other is idle
		r := listing(true)
		r.sessions = slices.Clone(m.all)
		r.sessions[row].Status, r.sessions[1-row].Status = "busy", "idle"
		return r
	}
	on := func(row int, sid string) bool {
		cur := m.current()
		return m.cursor == row && cur != nil && cur.SessionID == sid
	}

	m.cursor = 0 // only moved to
	if m.Update(works(1)); !on(0, fresh) {
		t.Fatalf("the other session moved to the top: cursor in row %d, want it kept in row 0", m.cursor)
	}
	unknown := works(0) // the same for sessions cav knows no job of
	unknown.roster = claude.Roster{}
	m.Update(unknown)
	jobless := works(1)
	jobless.roster = claude.Roster{}
	if m.Update(jobless); !on(0, fresh) {
		t.Fatalf("no job ids, and the other session moved to the top: cursor in row %d, want it kept in row 0", m.cursor)
	}
	m.Update(works(1)) // the job ids are back

	m.cursor = 1
	if cmd := m.openCurrent(); cmd == nil || !on(1, old) {
		t.Fatalf("setup: the session in row 1 should open, cursor in row %d", m.cursor)
	}
	m.Update(steppedOut("← back from aaa", "job0"))
	if m.Update(works(0)); !on(0, old) {
		t.Fatalf("the session the user came from moved to the top: cursor in row %d, want it there too", m.cursor)
	}
	if m.Update(enterKey()); m.openSessions != 1 || opened(m, fresh) {
		t.Error("enter must go back into the session the user came from, not into the one that took its row")
	}

	// A key that does not move the cursor changes nothing: a second ← after
	// stepping out is common.
	m.Update(steppedOut("← back from aaa", "job0"))
	m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if m.Update(works(1)); !on(1, old) {
		t.Fatalf("after a key that moves nothing: cursor in row %d, want it with the session the user came from in row 1", m.cursor)
	}
	// Moving the cursor off it ends it: the user picks rows by hand now.
	if m.Update(keys("k")); m.cameFrom != "" {
		t.Errorf("the user moved the cursor off the session: came from %q, want the rule ended at once", m.cameFrom)
	}
	m.Update(keys("j"))
	if m.Update(works(0)); !on(1, fresh) {
		t.Errorf("after the cursor left it and came back: cursor in row %d, want it kept in row 1", m.cursor)
	}
}

// The session the user came out of keeps the cursor wherever it goes: to the
// stopped rows at the end when auto-stop stops it, and under a new session id
// after a /branch. Only when it leaves the list does the cursor stay on its row.
func TestTheSessionTheUserCameFromKeepsTheCursorWhenItIsStoppedOrBranched(t *testing.T) {
	m := openModel(t, "aaa", "bbb", "ccc")
	m.groupMode = groupStatusDir
	all := slices.Clone(m.all)
	a, b, c := all[0].SessionID, all[1].SessionID, all[2].SessionID
	refresh := func(stopped string, sessions ...claude.Session) refreshResult {
		rr := refreshResult{sessions: sessions, live: map[string]bool{}, states: map[string]string{},
			roster: claude.Roster{a: "ja", b: "jb", c: "jc", "b-branched": "jb"}}
		for _, s := range sessions {
			rr.live[s.SessionID], rr.states[s.SessionID] = true, "idle"
		}
		if stopped != "" {
			rr.states[stopped] = "stopped"
		}
		return rr
	}
	on := func(row int, sid string) bool {
		cur := m.current()
		return m.cursor == row && cur != nil && cur.SessionID == sid
	}
	for _, sid := range []string{a, b} { // stopped in place, as x, z and auto-stop do
		if err := m.unparked.Add(sid); err != nil {
			t.Fatal(err)
		}
	}
	m.Update(refresh("", all...))

	m.cursor = 0 // a row the user only moved to
	if m.Update(refresh(a, all...)); !on(0, b) {
		t.Fatalf("aaa was stopped under a cursor that only rested on it: cursor in row %d, want it kept in row 0", m.cursor)
	}
	m.Update(refresh("", all...))

	m.cursor, m.cameFrom = 1, "jb" // the user came out of bbb
	if m.Update(refresh(b, all...)); !on(2, b) {
		t.Fatalf("bbb was stopped after the user came out of it: cursor in row %d, want it with bbb at the end, so enter goes back into it", m.cursor)
	}
	branched := slices.Clone(all)
	branched[1].SessionID = "b-branched"
	if m.Update(refresh("", branched...)); !on(1, "b-branched") {
		t.Fatalf("bbb got a new session id and moved: cursor in row %d, want it with the same job in row 1", m.cursor)
	}
	if m.Update(refresh("", all[0], all[2])); !on(1, c) {
		t.Errorf("bbb left the list: cursor in row %d, want it kept in row 1", m.cursor)
	}
	// The cursor is on another session now: that one is a row like any other.
	if m.Update(refresh(a, all[0], all[2])); !on(1, a) {
		t.Errorf("aaa was stopped and went below ccc: cursor in row %d, want it kept in row 1", m.cursor)
	}
}

// Resuming from the stopped window shows the main window, where the session
// is not listed yet. The cursor goes to it when it shows, and stays with it.
func TestResumeFromTheStoppedWindowPutsTheCursorOnTheSession(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.groupMode = groupStatusDir
	stopped := listing(false)
	stopped.live = map[string]bool{m.all[0].SessionID: true}
	stopped.states = map[string]string{fresh: "stopped"}
	m.Update(stopped)
	m.stoppedView = true
	m.recompute()
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Fatalf("setup: the stopped window should show the stopped session, got %+v", cur)
	}
	if cmd := m.openCurrent(); cmd == nil || m.stoppedView {
		t.Fatal("setup: the resume should start and leave the stopped window")
	}
	resumed := listing(true)
	resumed.sessions = slices.Clone(m.all)
	resumed.sessions[0].Status, resumed.sessions[1].Status = "busy", "idle" // the other one sorts above it
	m.Update(resumed)
	if cur := m.current(); cur == nil || cur.SessionID != fresh || m.cameFrom != "job1" {
		t.Errorf("the resumed session shows in the main window: cursor on %+v, came from %q; want the cursor on it", cur, m.cameFrom)
	}
}

// A popup that cannot open is no open session: -a and -o must not wait for it.
func TestAPopupThatFailsToOpenIsNotAnOpenSession(t *testing.T) {
	m, _, listing := attachModel(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "tmux.log")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\necho no popup here >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	given := func() string { // what tmux was given since the last look
		b, _ := os.ReadFile(log)
		os.Remove(log)
		return string(b)
	}
	respawns := func() bool { return strings.Contains(given(), "respawn") }
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "/tmp/fake,1,0")
	m.cfg.Attach.TmuxScratch, m.cfg.Attach.TmuxStyle = true, "popup"
	orig := popupFailWindow
	popupFailWindow = time.Minute // a script can take long to start on a loaded machine
	t.Cleanup(func() { popupFailWindow = orig })
	m.Update(listing(true))
	m.cursor = 0
	if err := m.names.Set(m.all[0].SessionID, "a #(touch x) b"); err != nil { // the popup title is a tmux format
		t.Fatal(err)
	}

	cmd := m.openCurrent()
	if cmd == nil || m.openSessions != 1 {
		t.Fatalf("setup: the open should start, %d sessions open", m.openSessions)
	}
	msg, ok := cmd().(actionMsg)
	if !ok || msg.err == nil || msg.leftJob != "job0" {
		t.Fatalf("a popup that fails: message %+v; want an error that names the job", msg)
	}
	if m.Update(msg); m.openSessions != 0 || m.err == nil {
		t.Errorf("after the failure: %d sessions open, error %v; want none open and the error shown", m.openSessions, m.err)
	}
	args := given()
	if strings.Contains(args, "respawn") {
		t.Error("the daemon lists the session: the open must attach, with no respawn")
	}
	if !strings.Contains(args, "-e CAV_JOB=job0") || !strings.Contains(args, "-e CAV_TITLE=a #(touch x) b") {
		t.Errorf("the popup must get the env of the script (the job, and the title as it is):\n%.300s", args)
	}
	if !strings.Contains(args, "-T  a ##(touch x) b ") {
		t.Errorf("a # in a session name must reach tmux doubled, or tmux runs what follows it:\n%.200s", args)
	}

	// The open asks attachesBare. Not listed and no worker: this one respawns first.
	m.live = map[string]bool{}
	if m.Update(m.openCurrent()()); !respawns() {
		t.Error("the daemon does not list the session and no worker runs: the open must respawn it")
	}
	// Not listed yet, but its worker runs: a respawn would restart it.
	stubLiveRecords(t, []claude.Session{{JobID: "job0"}}, true)
	if m.Update(m.openCurrent()()); respawns() {
		t.Error("a worker runs: the open must attach, with no respawn")
	}
	// The listing failed: "not listed" is not known, so no respawn either.
	stubLiveRecords(t, nil, true)
	m.noListing = true
	if m.Update(m.openCurrent()()); respawns() {
		t.Error("cav does not know what the daemon lists: the open must attach, with no respawn")
	}
}

// A listing that fails is not an empty one. Until one works, cav does not
// know what the daemon lists, and must not take a session for "not listed".
func TestAFailedListingIsNotAnEmptyOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const at = `"updatedAt":"2026-01-01T12:00:00Z"`
	writeJobState(t, home, "aaaa0001", `{"sessionId":"aaaa0001-sid","name":"with-worker","state":"working",`+at+`}`)
	writeJobState(t, home, "bbbb0001", `{"sessionId":"bbbb0001-sid","name":"no-process","state":"blocked",`+at+`}`)
	stubLiveRecords(t, []claude.Session{worker("aaaa0001", "idle")}, true)
	stubLiveSessions(t, nil, errors.New("signal: killed"))
	emptyScanState(t)
	mainRootFn = func(string) string { return "" }
	origCavs := otherCavsFn
	otherCavsFn = func() (int, bool) { return 0, true }
	t.Cleanup(func() { otherCavsFn = origCavs })
	asleep := func(m *Model) *claude.Session {
		i := slices.IndexFunc(m.all, func(s claude.Session) bool { return s.SessionID == "bbbb0001-sid" })
		if i < 0 {
			t.Fatal("setup: the session with no process should be listed from its job record")
		}
		return &m.all[i]
	}

	src := &sessionSource{safetyPoll: time.Minute}
	m := openModel(t)
	m.Update(doRefresh(src, "", false))
	if !m.noListing || !m.attachesBare(asleep(m)) {
		t.Errorf("the listing failed: no listing = %v, bare attach = %v; want both, a respawn needs a listing that works", m.noListing, m.attachesBare(asleep(m)))
	}

	stubLiveSessions(t, nil, nil) // the daemon answers, and lists neither
	src.force = true
	m.Update(doRefresh(src, "", false))
	if m.noListing || m.attachesBare(asleep(m)) {
		t.Errorf("the listing works and does not hold the session: no listing = %v, bare attach = %v; want neither", m.noListing, m.attachesBare(asleep(m)))
	}

	// The records cannot be read and the listing fails: nothing is known, so
	// even a session with a live worker would look gone. No respawn then.
	stubLiveRecords(t, nil, false)
	stubLiveSessions(t, nil, errors.New("signal: killed"))
	m.Update(doRefresh(src, "", false))
	if !m.noListing || !m.attachesBare(asleep(m)) {
		t.Errorf("no records and no listing: no listing = %v, bare attach = %v; want both", m.noListing, m.attachesBare(asleep(m)))
	}
}

// emptyScanState gives a test the worktree scan with nothing known yet.
func emptyScanState(t *testing.T) {
	t.Helper()
	origMain, origWt, origBudget := mainRootFn, worktreesFn, gitBudget
	origCache, origWtCache, origAt := cwdRepoCache, wtCache, wtScanAt
	t.Cleanup(func() {
		mainRootFn, worktreesFn, gitBudget = origMain, origWt, origBudget
		cwdRepoCache, wtCache, wtScanAt = origCache, origWtCache, origAt
		rescanWorktrees.Store(false)
		wtScanShort = false
	})
	cwdRepoCache, wtCache, wtScanAt = map[string]string{}, map[string][]claude.Worktree{}, time.Time{}
}

// A known repo is asked again only by a full scan, a directory in no repo is
// never asked about, and the caller gets its own copy of the lists.
func TestScanWorktreesAsksGitOnlyWhenItMust(t *testing.T) {
	emptyScanState(t)
	roots := 0
	mainRootFn = func(cwd string) string { roots++; return strings.TrimSuffix(cwd, "/none") }
	var asked []string
	lists := map[string]int{"/repo": 2}
	worktreesFn = func(repo string) ([]claude.Worktree, bool) {
		asked = append(asked, repo)
		return make([]claude.Worktree, lists[repo]), true
	}
	scan := func() map[string][]claude.Worktree {
		_, wt := scanWorktrees([]string{"/repo", "/none", "/none", "/none"}) // three sessions share a directory
		return wt
	}

	first := scan()
	if _, listed := first[""]; listed || len(asked) != 1 || asked[0] != "/repo" {
		t.Fatalf("git was asked about %q, lists = %v; want only the repo: a directory in no repo has no worktrees", asked, first)
	}
	if roots != 2 {
		t.Errorf("git was asked for %d repo roots, want 2: once per directory, not once per session", roots)
	}
	first["/repo"] = nil // the model changes its copy on W and X
	lists["/repo"] = 3   // a worktree made outside cav
	if wt := scan(); len(wt["/repo"]) != 2 || len(asked) != 1 {
		t.Errorf("a quick scan: %d worktrees, git asked %d times; want the 2 cav knew and no new question", len(wt["/repo"]), len(asked))
	}
	rescanWorktrees.Store(true)
	if wt := scan(); len(wt["/repo"]) != 3 {
		t.Errorf("a full scan: %d worktrees, want the 3 git lists now", len(wt["/repo"]))
	}
	if roots != 3 {
		t.Errorf("after a full scan git was asked for %d repo roots, want 3: the directory in no repo once more", roots)
	}
}

// git that gives no answer is not "no worktrees", and a refresh must not wait
// for it once per directory.
func TestScanWorktreesKeepsWhatItKnowsWhenGitGivesNoAnswer(t *testing.T) {
	emptyScanState(t)
	mainRootFn = func(string) string { return "/repo" }
	answers := true
	worktreesFn = func(repo string) ([]claude.Worktree, bool) {
		if !answers {
			return nil, false
		}
		return []claude.Worktree{{Path: repo, Branch: "main"}, {Path: repo + "/wt", Branch: "feat"}}, true
	}
	if _, wt := scanWorktrees([]string{"/repo"}); len(wt["/repo"]) != 2 {
		t.Fatalf("setup: worktrees = %v", wt)
	}

	answers = false
	rescanWorktrees.Store(true) // a full scan, and git is cut off
	if _, wt := scanWorktrees([]string{"/repo"}); len(wt["/repo"]) != 2 {
		t.Errorf("git gave no answer: worktrees = %v, want the two cav knew", wt["/repo"])
	}

	asked := 0
	gitBudget = 500 * time.Millisecond
	hangs := func() { asked++; time.Sleep(gitBudget + 100*time.Millisecond) }
	mainRootFn = func(string) string { hangs(); return "" }
	scanWorktrees([]string{"/a", "/b", "/c", "/d"})
	if asked != 1 || !wtScanShort {
		t.Errorf("a git that hangs was asked %d times in one refresh, short = %v; want once, and the scan known as short", asked, wtScanShort)
	}

	asked = 0
	cwdRepoCache = map[string]string{}
	mainRootFn = func(cwd string) string { return cwd } // four repos, none known yet
	worktreesFn = func(string) ([]claude.Worktree, bool) { hangs(); return nil, false }
	scanWorktrees([]string{"/a", "/b", "/c", "/d"})
	if asked != 1 || !wtScanShort {
		t.Errorf("a git that hangs was asked for %d worktree lists in one refresh, short = %v; want one, and the scan known as short", asked, wtScanShort)
	}

	// What cav asked about before is no gap in the tree when it is left out:
	// directories with an empty answer, and repos whose list cav knows.
	asked = 0
	cwdRepoCache = map[string]string{"/a": "", "/b": "", "/c": ""}
	mainRootFn = func(string) string { hangs(); return "" }
	rescanWorktrees.Store(true)
	scanWorktrees([]string{"/a", "/b", "/c"})
	if asked != 1 || wtScanShort {
		t.Errorf("three directories asked again, git hangs: asked %d times, short = %v; want once, and no short scan", asked, wtScanShort)
	}
	asked = 0
	cwdRepoCache = map[string]string{"/a": "/a", "/b": "/b"}
	wtCache = map[string][]claude.Worktree{"/a": {{Path: "/a"}}, "/b": {{Path: "/b"}}}
	rescanWorktrees.Store(true)
	_, wt := scanWorktrees([]string{"/a", "/b"})
	if asked != 1 || wtScanShort || len(wt["/a"]) != 1 || len(wt["/b"]) != 1 {
		t.Errorf("two known repos, git hangs: asked %d times, short = %v, lists %v; want once, no short scan, and the lists cav knew", asked, wtScanShort, wt)
	}
}

// A new repo whose worktree list never comes must not be asked at every
// refresh: it would keep later repos out, and the loop would never rest.
func TestARepoWhoseListNeverComesIsAskedOnlyByAFullScan(t *testing.T) {
	emptyScanState(t)
	gitBudget = 500 * time.Millisecond
	mainRootFn = func(cwd string) string { return cwd }
	asked := map[string]int{}
	worktreesFn = func(repo string) ([]claude.Worktree, bool) {
		if asked[repo]++; repo == "/a-dead" {
			time.Sleep(gitBudget + 100*time.Millisecond)
			return nil, false
		}
		return make([]claude.Worktree, 1), true
	}
	scan := func() int {
		_, wt := scanWorktrees([]string{"/a-dead", "/b-new"})
		return len(wt["/b-new"])
	}
	if got := scan(); got != 0 || !wtScanShort {
		t.Fatalf("setup: the dead repo is asked first: %d worktrees of the other, short = %v; want a short scan", got, wtScanShort)
	}
	if got := scan(); got != 1 || wtScanShort || asked["/a-dead"] != 1 {
		t.Errorf("the next scan: %d worktrees of the new repo, short = %v, the dead repo asked %d times; want 1, a whole scan, and no second question",
			got, wtScanShort, asked["/a-dead"])
	}
	rescanWorktrees.Store(true)
	if scan(); asked["/a-dead"] != 2 {
		t.Errorf("a full scan must ask the dead repo again, asked %d times", asked["/a-dead"])
	}
}

// One directory where git hangs must not keep cav from reading the worktree
// lists of the repos: each half of the scan has its own budget.
func TestADirectoryWhereGitHangsDoesNotStarveTheWorktreeLists(t *testing.T) {
	emptyScanState(t)
	gitBudget = 500 * time.Millisecond
	mainRootFn = func(cwd string) string {
		if cwd == "/dead" {
			time.Sleep(gitBudget + 100*time.Millisecond)
			return ""
		}
		return cwd
	}
	lists := 1
	worktreesFn = func(string) ([]claude.Worktree, bool) { return make([]claude.Worktree, lists), true }
	scan := func() int {
		rescanWorktrees.Store(true)
		_, wt := scanWorktrees([]string{"/dead", "/repo"})
		return len(wt["/repo"])
	}
	if got := scan(); got != 0 || !wtScanShort {
		t.Fatalf("setup: the dead directory is new and asked first: %d worktrees, short = %v; want a short scan", got, wtScanShort)
	}
	if got := scan(); got != 1 || wtScanShort {
		t.Errorf("the dead directory is known now and asked last: %d worktrees, short = %v; want the repo and its worktree", got, wtScanShort)
	}
	lists = 2 // a worktree made outside cav
	if got := scan(); got != 2 || wtScanShort {
		t.Errorf("a full scan with one dead directory: %d worktrees, short = %v; want the 2 git lists, and nothing left out", got, wtScanShort)
	}
}

// After a scan that ran out of budget the tree can lack rows. The loop must
// come back soon, not at the next event.
func TestAShortScanBringsTheNextRefreshSoon(t *testing.T) {
	emptyScanState(t)
	orig := scanRetry
	scanRetry = 50 * time.Millisecond
	t.Cleanup(func() { scanRetry = orig })
	l := config.Defaults().List
	l.SafetyPoll = time.Hour
	stop := make(chan struct{})
	r := &refresher{l: l, act: newActivity(), src: &sessionSource{}, stop: stop}
	wait := func() <-chan bool {
		ended := make(chan bool, 1)
		go func() { ended <- r.wait(true) }()
		return ended
	}

	first := wait()
	select {
	case <-first:
		t.Fatal("the last scan was whole: the wait must go on until an event")
	case <-time.After(4 * scanRetry):
	}
	r.act.refreshAgain()
	<-first

	wtScanShort = true
	select {
	case again := <-wait():
		if !again {
			t.Error("the wait must end with a refresh")
		}
	case <-time.After(5 * time.Second):
		t.Error("the last scan was short: the next refresh must come after scanRetry")
	}
	close(stop)
}

// pgrep that gives no answer is not "no other cav".
func TestOtherCavsKeepsTheLastCount(t *testing.T) {
	orig, origN := otherCavsFn, otherCavs
	t.Cleanup(func() { otherCavsFn, otherCavs = orig, origN })
	otherCavsFn = func() (int, bool) { return 3, true }
	if got := countOtherCavs(); got != 3 {
		t.Fatalf("count = %d, want 3", got)
	}
	otherCavsFn = func() (int, bool) { return 0, false }
	if got := countOtherCavs(); got != 3 {
		t.Errorf("pgrep gave no answer: count = %d, want the last one, 3", got)
	}
	otherCavsFn = func() (int, bool) { return 0, true }
	if got := countOtherCavs(); got != 0 {
		t.Errorf("pgrep says none: count = %d, want 0", got)
	}
}

// W on a repo whose default branch git could not tell must not guess one.
func TestWRefusesWhenGitGivesNoAnswer(t *testing.T) {
	orig := defaultBranchFn
	t.Cleanup(func() { defaultBranchFn = orig })
	defaultBranchFn = func(string) (string, bool) { return "", false }
	const repo = "/r/cav"
	m := treeModel(t, repo, []claude.Worktree{{Path: repo, Branch: "master"}}, repo)
	m.dirSel = repo

	m.Update(keys("W"))
	if m.mode != modeList || !strings.Contains(m.status, "git did not answer") {
		t.Errorf("mode = %d, note %q; want no name prompt and a note", m.mode, m.status)
	}
	defaultBranchFn = func(string) (string, bool) { return "master", true }
	if m.Update(keys("W")); m.mode != modeNewName || m.wtBase != "master" {
		t.Errorf("git answers: mode = %d, base %q; want the name prompt, off master", m.mode, m.wtBase)
	}
}
