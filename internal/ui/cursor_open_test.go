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
)

// stoppedModel has one live session (aaa) and one stopped one (fresh), and
// shows the stopped window with the cursor on the stopped session.
func stoppedModel(t *testing.T) (m *Model, old, fresh string, listing func(live bool) refreshResult) {
	t.Helper()
	m, fresh, listing = attachModel(t)
	old = m.all[0].SessionID
	m.groupMode = groupStatusDir
	stopped := listing(false)
	stopped.live = map[string]bool{old: true}
	stopped.states = map[string]string{fresh: "stopped"}
	m.Update(stopped)
	m.Update(keys("s"))
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Fatalf("setup: the stopped window should show the stopped session, got %+v", cur)
	}
	return m, old, fresh, listing
}

// worksAbove is a refresh in which the session of that id works, and so sorts
// above the other one.
func worksAbove(m *Model, listing func(bool) refreshResult, sid string) refreshResult {
	r := listing(true)
	r.sessions = slices.Clone(m.all)
	for i := range r.sessions {
		r.sessions[i].Status = "idle"
		if r.sessions[i].SessionID == sid {
			r.sessions[i].Status = "busy"
		}
	}
	return r
}

// Outside tmux cav stands still while a session is open. A resume that lasts
// longer than the wait for its highlight must still end with the cursor on it.
func TestResumeWithThePlainHandoffPutsTheCursorOnTheSession(t *testing.T) {
	for _, order := range []string{"the step-out first", "the refresh first"} {
		m, old, fresh, listing := stoppedModel(t)
		if _, cmd := m.Update(enterKey()); cmd == nil || m.stoppedView || m.cursor != 0 || m.openJobs["job1"] != 1 {
			t.Fatalf("setup: the resume should start and show the main window from the top, cursor in row %d", m.cursor)
		}
		m.selectBy = time.Now().Add(-time.Second) // the user was inside the session for longer than the wait
		if order == "the step-out first" {
			m.Update(steppedOut("↩ resumed fresh", "job1"))
			m.Update(tea.KeyMsg{Type: tea.KeyLeft}) // a second ←, before the session shows
			m.Update(worksAbove(m, listing, old))
		} else {
			m.Update(worksAbove(m, listing, old))
			m.Update(steppedOut("↩ resumed fresh", "job1"))
		}
		if cur := m.current(); cur == nil || cur.SessionID != fresh || len(m.openJobs) != 0 {
			t.Errorf("%s: cursor in row %d, want it on the resumed session", order, m.cursor)
		}
		m.Update(worksAbove(m, listing, fresh)) // it works and sorts to the top
		if cur := m.current(); cur == nil || cur.SessionID != fresh {
			t.Errorf("%s: the list was sorted again: cursor in row %d, want it with the resumed session", order, m.cursor)
		}
		if m.Update(enterKey()); opened(m, old) {
			t.Errorf("%s: enter after stepping out opened the neighbor", order)
		}
	}
}

// threeModel has the sessions aaa, bbb and new (job0, job1, job2). listed(n)
// is a refresh that lists the first n of them.
func threeModel(t *testing.T) (m *Model, listed func(n int) refreshResult) {
	t.Helper()
	m = openModel(t, "aaa", "bbb", "new")
	m.input = textinput.New()
	m.refreshes = make(chan refreshResult)
	close(m.refreshes)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX", "")
	all := slices.Clone(m.all)
	listed = func(n int) refreshResult {
		r := refreshResult{sessions: slices.Clone(all[:n]), roster: claude.Roster{}, states: map[string]string{}, live: map[string]bool{}}
		for i, s := range all {
			r.roster[s.SessionID] = "job" + string(rune('0'+i))
			r.live[s.SessionID] = i < n
		}
		return r
	}
	return m, listed
}

func rowOf(m *Model, name string) int {
	return slices.IndexFunc(m.view, func(s claude.Session) bool { return s.Name == name })
}

func curName(m *Model) string {
	if cur := m.current(); cur != nil {
		return cur.Name
	}
	return "(none)"
}

// Outside tmux the message of a create that returned during an attach waits
// behind it. Its wait counts from when claude returned, so a session made an
// hour ago does not take the cursor off the session the user came out of.
func TestACreateThatReturnedDuringAHandoffDoesNotJumpLate(t *testing.T) {
	m, listed := threeModel(t)
	m.Update(listed(2))
	m.cursor = rowOf(m, "bbb")
	if _, cmd := m.Update(enterKey()); cmd == nil || m.openJobs["job1"] != 1 {
		t.Fatalf("setup: bbb should open with the plain handoff, open jobs %v", m.openJobs)
	}
	m.Update(steppedOut("← back from bbb", "job1"))
	m.Update(createdMsg{jobID: "job2", label: "new", at: time.Now().Add(-time.Hour)})
	m.Update(listed(3))
	if got := curName(m); got != "bbb" || m.selectJobID != "" {
		t.Errorf("after stepping out of bbb the cursor is on %q; a session made an hour ago must not take it", got)
	}

	// The same for a fork and for `cav -n -a`, here of a session not listed yet.
	m.Update(forkedMsg{childJobID: "job9", cloneName: "later", at: time.Now().Add(-time.Hour)})
	if m.Update(tickMsg{}); m.selectJobID != "" {
		t.Error("a fork that returned an hour ago must not wait for a highlight")
	}
	m.Update(createdMsg{jobID: "job9", label: "later", attach: true, at: time.Now().Add(-time.Hour)})
	if m.attachJob != "" {
		t.Errorf("a create with -a that returned an hour ago must not wait to open, still waiting for %q", m.attachJob)
	}
}

// enter on a session sets the rule for it, and the next enter on another one
// sets it for that one: the key that opens is never taken for a move off it.
func TestEnterOnASessionSetsTheRuleForIt(t *testing.T) {
	m, listed := threeModel(t)
	m.Update(listed(3))
	m.cursor = rowOf(m, "bbb")
	if m.Update(enterKey()); m.cameFrom != "job1" {
		t.Errorf("enter on bbb: came from %q, want job1", m.cameFrom)
	}
	m.Update(steppedOut("← back from bbb", "job1"))
	m.cursor = rowOf(m, "aaa")
	if m.Update(enterKey()); m.cameFrom != "job0" {
		t.Errorf("enter on aaa after bbb: came from %q, want job0", m.cameFrom)
	}
}

// o sorts the list under the cursor: the cursor goes along with the session
// the user came out of, and the preview is asked for that session.
func TestTheSortKeyTakesTheCursorAndThePreviewAlong(t *testing.T) {
	m, listed := threeModel(t)
	m.groupMode = groupStatusDir
	m.previewOn, m.width, m.height = true, 240, 40
	m.Update(listed(3))
	m.cursor = rowOf(m, "bbb")
	m.Update(enterKey())
	m.Update(steppedOut("← back from bbb", "job1"))
	bbb := m.current().SessionID
	delete(m.prevCache, bbb)
	delete(m.prevReq, bbb)
	if m.Update(keys("o")); curName(m) != "bbb" || m.cameFrom != "job1" {
		t.Fatalf("o: cursor on %q, came from %q; want it with bbb", curName(m), m.cameFrom)
	}
	if !m.prevReq[bbb] {
		t.Error("the cursor went along with bbb, but its preview was not asked for")
	}
}

// A resume inside tmux (cav keeps running) that takes longer than the wait to
// show keeps its highlight for as long as the session is open from this cav.
func TestAResumeThatShowsLateKeepsItsHighlightWhileItIsOpen(t *testing.T) {
	m, old, fresh, listing := stoppedModel(t)
	t.Setenv("TMUX", "/tmp/fake,1,0")
	m.cfg.Attach.TmuxScratch, m.cfg.Attach.TmuxStyle = true, "popup"
	if _, cmd := m.Update(enterKey()); cmd == nil || m.selectJobID != "job1" || m.openJobs["job1"] != 1 {
		t.Fatalf("setup: a popup resume should wait for job1, waits for %q", m.selectJobID)
	}
	m.selectBy = time.Now().Add(-time.Second) // the respawn took longer than the wait
	if m.Update(tickMsg{}); m.selectJobID != "job1" {
		t.Fatal("the session is open from this cav: its highlight must wait for it")
	}
	m.Update(worksAbove(m, listing, old)) // now it shows, below the other one
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Errorf("the resumed session shows: cursor in row %d, want it on that session", m.cursor)
	}
	m.Update(steppedOut("↩ resumed fresh", "job1"))
	if m.Update(enterKey()); opened(m, old) {
		t.Error("enter after stepping out of the resumed session opened the neighbor")
	}
}

// A resume, then s to the stopped window before the session shows, then s
// back once it runs: the key lands the highlight, and the cursor rule for the
// resumed session must hold after it.
func TestTheWindowKeyThatLandsTheHighlightKeepsTheRule(t *testing.T) {
	m, old, fresh, listing := stoppedModel(t)
	t.Setenv("TMUX", t.TempDir()+",1,0") // inside tmux: cav keeps running (the command is never run here)
	m.cfg.Attach.TmuxScratch, m.cfg.Attach.TmuxStyle = true, "popup"
	if _, cmd := m.Update(enterKey()); cmd == nil || m.selectJobID != "job1" {
		t.Fatalf("setup: the resume should wait for job1, waits for %q", m.selectJobID)
	}
	m.Update(keys("s"))                   // back to the stopped window, before the session shows
	m.Update(worksAbove(m, listing, old)) // the resumed one runs now: it is in the main window
	if m.Update(keys("s")); m.cameFrom != "job1" {
		t.Fatalf("s landed the highlight of the resumed session: came from %q, want the rule kept", m.cameFrom)
	}
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Fatalf("back in the main window the cursor is in row %d, want it on the resumed session", m.cursor)
	}
	m.Update(steppedOut("↩ resumed fresh", "job1"))
	m.Update(worksAbove(m, listing, fresh)) // it works and sorts to the top
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Errorf("the list was sorted again: cursor in row %d, want it with the resumed session", m.cursor)
	}
}

// A resumed session that runs, and that only a filter hides, gives its
// highlight up on time: an hour later, with its pane still open, clearing the
// filter must not move the cursor.
func TestAResumedSessionThatAFilterHidesGivesItsHighlightUp(t *testing.T) {
	m, old, _, listing := stoppedModel(t)
	t.Setenv("TMUX", t.TempDir()+",1,0")
	m.cfg.Attach.TmuxScratch, m.cfg.Attach.TmuxStyle = true, "popup"
	if _, cmd := m.Update(enterKey()); cmd == nil || m.selectJobID != "job1" {
		t.Fatalf("setup: the resume should wait for job1, waits for %q", m.selectJobID)
	}
	m.filter = "aaa" // typed before the session shows: it hides the resumed one
	m.recompute()
	m.Update(worksAbove(m, listing, old))
	m.selectBy = time.Now().Add(-time.Hour) // the pane stays open for an hour
	if m.Update(tickMsg{}); m.selectJobID != "" {
		t.Fatalf("the session runs and only a filter hides it: its highlight must give up on time, still waits for %q", m.selectJobID)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc}) // the filter is cleared
	row := m.cursor
	if m.Update(tickMsg{}); m.cursor != row {
		t.Errorf("a tick an hour after the resume moved the cursor from row %d to row %d", row, m.cursor)
	}
}

// A new session that shows only after its wait is over does not get the
// cursor, and a key pressed while its highlight waits is a key like any other.
func TestAHighlightThatIsLateDoesNotLand(t *testing.T) {
	m, listed := threeModel(t)
	m.Update(listed(2))
	m.cursor = rowOf(m, "bbb")
	m.Update(enterKey())
	m.Update(steppedOut("← back from bbb", "job1"))
	m.Update(createdMsg{jobID: "job2", label: "new"})
	if m.Update(keys("k")); m.cameFrom != "" {
		t.Errorf("the user moved off bbb while a highlight waits for another session: came from %q, want the rule ended", m.cameFrom)
	}
	row := m.cursor
	m.selectBy = time.Now().Add(-time.Second)
	if m.Update(listed(3)); m.cursor != row || curName(m) == "new" || m.selectJobID != "" {
		t.Errorf("the new session shows after its time: cursor on %q, still waiting for %q; want the cursor left alone", curName(m), m.selectJobID)
	}
}

// The message of a create that returned long ago (it waited behind an attach)
// must not take the place of a highlight that still waits for a resumed session.
func TestAnOldCreateLeavesAWaitingHighlightAlone(t *testing.T) {
	m, _, fresh, _ := stoppedModel(t)
	if _, cmd := m.Update(enterKey()); cmd == nil || m.selectJobID != "job1" {
		t.Fatalf("setup: the resume should wait for job1, waits for %q", m.selectJobID)
	}
	m.Update(createdMsg{jobID: "job9", label: "old", at: time.Now().Add(-time.Hour)})
	if m.selectJobID != "job1" {
		t.Errorf("a create that returned an hour ago replaced the highlight of %s: now waiting for %q", fresh, m.selectJobID)
	}
	m.Update(createdMsg{jobID: "job9", label: "new", at: time.Now()})
	if m.selectJobID != "job9" {
		t.Errorf("a create that returned just now takes the highlight, still waiting for %q", m.selectJobID)
	}
}

// A session the user opens by hand needs no highlight any more: one that
// still waited for it must not pull the cursor back later.
func TestOpeningASessionByHandEndsItsHighlight(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.input = textinput.New()
	m.Update(listing(true))
	m.Update(keys("/")) // a prompt is open: the highlight waits
	m.Update(createdMsg{jobID: "job1", label: "fresh"})
	if m.selectJobID != "job1" {
		t.Fatalf("setup: the highlight should wait while the prompt is open, waits for %q", m.selectJobID)
	}
	m.cursor = 1
	if m.Update(enterKey()); !opened(m, fresh) || m.selectJobID != "" {
		t.Fatalf("enter in the filter opens the new session: opened = %v, highlight still waits for %q", opened(m, fresh), m.selectJobID)
	}
	m.Update(steppedOut("← back", "job1"))
	m.Update(keys("k")) // the user moves to the other session
	row := m.cursor
	if m.Update(tickMsg{}); m.cursor != row {
		t.Errorf("the user moved to row %d after stepping out; a tick pulled the cursor to row %d", row, m.cursor)
	}
}

// esc, and enter on an empty search prompt, clear a content search: the list
// grows under the cursor, and the cursor stays with the session.
func TestClearingASearchKeepsTheCursorOnTheSessionTheUserCameFrom(t *testing.T) {
	for _, how := range []string{"esc", "f and an empty enter"} {
		m, fresh, listing := attachModel(t)
		m.input = textinput.New()
		m.groupMode = groupStatusDir
		m.Update(worksAbove(m, listing, m.all[0].SessionID)) // aaa sorts above fresh
		m.matchIDs = map[string]bool{fresh: true}            // a content search that only fresh passes
		m.recompute()
		if cur := m.current(); cur == nil || cur.SessionID != fresh || len(m.view) != 1 {
			t.Fatalf("setup: the search should leave only fresh, got %+v", cur)
		}
		if cmd := m.openCurrent(); cmd == nil {
			t.Fatal("setup: the open should start")
		}
		m.Update(steppedOut("← back from fresh", "job1"))
		if how == "esc" {
			m.Update(tea.KeyMsg{Type: tea.KeyEsc})
		} else {
			m.Update(keys("f"))
			m.Update(enterKey())
		}
		if cur := m.current(); len(m.view) != 2 || cur == nil || cur.SessionID != fresh {
			t.Errorf("%s: %d rows, cursor in row %d; want both rows, and the cursor on the session the user came out of", how, len(m.view), m.cursor)
		}
	}
}

// The sort key typed into the filter is a letter of the filter. It must not
// pull the cursor to the session the user came out of.
func TestTheSortKeyTypedInTheFilterIsALetter(t *testing.T) {
	m := openModel(t, "alpha", "zoo-1", "zoo-2")
	m.input = textinput.New()
	m.refreshes = make(chan refreshResult)
	close(m.refreshes)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX", "")
	rr := refreshResult{sessions: m.all, roster: claude.Roster{}, states: map[string]string{}, live: map[string]bool{}}
	for i := range m.all {
		m.all[i].Kind = "" // "background" has an o in it, and the filter reads the kind too
		rr.roster[m.all[i].SessionID], rr.live[m.all[i].SessionID] = "job"+string(rune('0'+i)), true
		rr.states[m.all[i].SessionID] = "idle"
	}
	m.Update(rr)
	m.cursor = 1
	if cmd := m.openCurrent(); cmd == nil || m.cameFrom != "job1" {
		t.Fatalf("setup: zoo-1 should open, came from %q", m.cameFrom)
	}
	m.Update(steppedOut("← back from zoo-1", "job1"))
	m.Update(keys("/"))
	m.Update(keys("o")) // alpha goes: zoo-1 is in row 0 now, zoo-2 in row 1
	if cur := m.current(); len(m.view) != 2 || m.cursor != 1 || cur == nil || cur.Name != "zoo-2" {
		t.Errorf("o typed in the filter: %d rows, cursor in row %d; want the cursor kept in row 1", len(m.view), m.cursor)
	}
}

// A job that is open twice from this cav (two panes) stays open until both
// are left.
func TestAJobOpenedTwiceStaysOpenUntilBothAreLeft(t *testing.T) {
	m, _, listing := attachModel(t)
	m.Update(listing(true))
	m.cursor = 0
	if a, b := m.openCurrent(), m.openCurrent(); a == nil || b == nil || m.openJobs["job0"] != 2 {
		t.Fatalf("setup: both opens should start, open jobs %v", m.openJobs)
	}
	if m.Update(steppedOut("← back", "job0")); m.openJobs["job0"] != 1 {
		t.Errorf("one of two left: open jobs %v, want the job still open once", m.openJobs)
	}
	if m.Update(steppedOut("← back", "job0")); len(m.openJobs) != 0 {
		t.Errorf("both left: open jobs %v, want none", m.openJobs)
	}
	if m.Update(steppedOut("← back", "job0")); len(m.openJobs) != 0 || m.openSessions != 0 {
		t.Errorf("a step-out with nothing open: open jobs %v, %d sessions; want nothing below zero", m.openJobs, m.openSessions)
	}
}

// The highlight of a new session gives up on time also while another session
// is open from this cav: a pane can stay open for hours, and a jump that late
// would land under the user's next key.
func TestAHighlightGivesUpOnTimeWhileAnotherSessionIsOpen(t *testing.T) {
	for _, how := range []string{"in a pane", "with the terminal handed over"} {
		m, _, listing := attachModel(t)
		m.Update(listing(true))
		m.cursor = 0
		if how == "in a pane" {
			m.openSessions, m.openJobs = 1, map[string]int{"job0": 1} // cav keeps running beside it
		} else if cmd := m.openCurrent(); cmd == nil || m.openJobs["job0"] != 1 {
			t.Fatalf("setup: the open should hand the terminal over, open jobs %v", m.openJobs)
		}
		m.Update(createdMsg{jobID: "job9", label: "elsewhere"}) // made meanwhile, not in this view
		m.selectBy = time.Now().Add(-time.Second)
		if how != "in a pane" {
			m.Update(steppedOut("", "job0")) // the step-out starts the wait again only for the job that was left
		}
		m.status = ""
		if m.Update(tickMsg{}); m.selectJobID != "" || m.needsTick() {
			t.Errorf("%s: after its time the highlight still waits for %q; want it given up", how, m.selectJobID)
		}
	}
}

// While the user types in the filter the list changes under the cursor with
// every key. The cursor stays a row there: enter opens the row it shows.
func TestTypingInTheFilterDoesNotPullTheCursorToTheSessionTheUserCameFrom(t *testing.T) {
	m := openModel(t, "alpha", "zzq-1", "zzq-2")
	m.input = textinput.New()
	m.refreshes = make(chan refreshResult)
	close(m.refreshes)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX", "")
	rr := refreshResult{sessions: m.all, roster: claude.Roster{}, states: map[string]string{}, live: map[string]bool{}}
	for i, s := range m.all {
		rr.roster[s.SessionID], rr.live[s.SessionID] = "job"+string(rune('0'+i)), true
	}
	m.Update(rr)
	m.cursor = 1
	if cmd := m.openCurrent(); cmd == nil || m.cameFrom != "job1" {
		t.Fatalf("setup: zzq-1 should open, came from %q", m.cameFrom)
	}
	m.Update(steppedOut("← back from zzq-1", "job1"))
	m.Update(keys("/"))
	m.Update(keys("q")) // alpha goes: zzq-1 is in row 0 now, zzq-2 in row 1
	if cur := m.current(); len(m.view) != 2 || m.cursor != 1 || cur == nil || cur.Name != "zzq-2" || m.cameFrom != "" {
		t.Errorf("typed in the filter: %d rows, cursor in row %d, came from %q; want the cursor kept in row 1 and the rule ended", len(m.view), m.cursor, m.cameFrom)
	}
}

// A second resume of the same session (the first did not start, or it was
// stopped again elsewhere) must not end the rule for the session the user
// came out of: the key that opens it is no move off it.
func TestASecondResumeKeepsTheCursorWithTheSession(t *testing.T) {
	m, old, fresh, listing := stoppedModel(t)
	m.Update(enterKey())
	m.Update(steppedOut("↩ resumed fresh", "job1")) // it did not start: still stopped
	stopped := listing(false)
	stopped.live = map[string]bool{old: true}
	stopped.states = map[string]string{fresh: "stopped"}
	m.Update(stopped)
	m.Update(keys("s"))
	if m.Update(enterKey()); m.cameFrom != "job1" {
		t.Fatalf("came from %q after the second resume, want job1", m.cameFrom)
	}
	m.Update(listing(true)) // it shows in the main window: the cursor goes to it
	m.Update(steppedOut("↩ resumed fresh", "job1"))
	m.Update(worksAbove(m, listing, fresh))
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Errorf("the list was sorted again: cursor in row %d, want it with the session the user came out of", m.cursor)
	}
}

// A resume that does not start leaves a highlight waiting. Back in the stopped
// window it must not pull the cursor off the row the user picks.
func TestAFailedResumeLeavesTheStoppedWindowAlone(t *testing.T) {
	m, fresh, listing := attachModel(t)
	old := m.all[0].SessionID
	bothStopped := listing(false)
	bothStopped.live = map[string]bool{}
	bothStopped.states = map[string]string{fresh: "stopped", old: "stopped"}
	m.Update(bothStopped)
	m.Update(keys("s"))
	m.cursor = slices.IndexFunc(m.view, func(s claude.Session) bool { return s.SessionID == fresh })
	other := 1 - m.cursor
	m.Update(enterKey())                            // the resume
	m.Update(steppedOut("↩ resumed fresh", "job1")) // it did not start
	m.Update(keys("s"))                             // the user goes for the other stopped session
	m.cursor = other
	if m.Update(tickMsg{}); m.cursor != other {
		t.Errorf("a tick moved the cursor to row %d in the stopped window; want the row the user picked", m.cursor)
	}
}

// A session made while the stopped window shows (F or C on a stopped one) is
// highlighted when the user is back in the main window.
func TestASessionMadeFromTheStoppedWindowIsHighlightedInTheMainOne(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(listing(false))
	m.Update(keys("s"))
	m.Update(createdMsg{jobID: "job1", label: "fresh"})
	m.Update(listing(true))
	if m.selectJobID != "job1" {
		t.Fatalf("the stopped window shows: the highlight must wait, still waiting for %q", m.selectJobID)
	}
	if m.Update(keys("s")); m.selectJobID != "" {
		t.Error("back in the main window, where the session is listed: the highlight must land with the key, not a tick later")
	}
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Errorf("back in the main window: cursor on %+v, want the new session", cur)
	}
}

// tab changes the directory, and with it the whole list: the cursor starts at
// the top there, from whichever row it came.
func TestTabEndsTheRuleFromAnyRow(t *testing.T) {
	for _, row := range []int{0, 1} {
		m, _, listing := attachModel(t)
		m.all[0].CWD, m.all[1].CWD = "/work/a", "/work/b"
		m.launchDir = "/work"
		m.Update(listing(true))
		m.cursor = row
		if cmd := m.openCurrent(); cmd == nil {
			t.Fatalf("setup: row %d should open", row)
		}
		m.Update(steppedOut("← back", m.cameFrom))
		m.Update(tea.KeyMsg{Type: tea.KeyTab})
		if on := m.cameFrom != "" && m.jobID(m.current()) == m.cameFrom; m.cursor != 0 || (m.cameFrom != "" && !on) {
			t.Errorf("tab from row %d: cursor in row %d, came from %q; want the top row, and no rule for a session the cursor is not on", row, m.cursor, m.cameFrom)
		}
	}
}

// The rule for the session the user came out of ends with the first key
// after cav moved the cursor off it, wherever that key lands.
func TestTheRuleEndsWhenCavMovedTheCursorOffTheSession(t *testing.T) {
	m, fresh, listing := attachModel(t)
	old := m.all[0].SessionID
	m.groupMode = groupStatusDir
	m.Update(listing(true))
	m.Update(worksAbove(m, listing, fresh)) // fresh in row 0, old in row 1
	m.cursor = 1
	if cmd := m.openCurrent(); cmd == nil || m.cameFrom != "job0" {
		t.Fatalf("setup: the session in row 1 should open, came from %q", m.cameFrom)
	}
	m.Update(steppedOut("← back from aaa", "job0"))
	m.selectJobID, m.selectBy = "job1", time.Now().Add(time.Minute) // a session made meanwhile
	if m.Update(tickMsg{}); m.cursor != 0 {
		t.Fatalf("setup: the highlight should move the cursor to row 0, got row %d", m.cursor)
	}
	if m.Update(keys("j")); m.cursor != 1 || m.cameFrom != "" {
		t.Fatalf("j moved back onto the old session: cursor in row %d, came from %q; want the rule ended", m.cursor, m.cameFrom)
	}
	m.Update(worksAbove(m, listing, old))
	if cur := m.current(); m.cursor != 1 || cur == nil || cur.SessionID != fresh {
		t.Errorf("the list was sorted again: cursor in row %d, want it kept in row 1", m.cursor)
	}
}

// Open a session through a filter, step out, clear the filter with esc. The
// key moves no cursor, the list grows under it: the cursor stays with the session.
func TestClearingTheFilterKeepsTheCursorOnTheSessionTheUserCameFrom(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.groupMode = groupStatusDir
	m.Update(worksAbove(m, listing, m.all[0].SessionID)) // aaa sorts above fresh
	m.filter = "fresh"
	m.recompute()
	if cur := m.current(); cur == nil || cur.SessionID != fresh {
		t.Fatalf("setup: the filter should leave only fresh, got %+v", cur)
	}
	if cmd := m.openCurrent(); cmd == nil {
		t.Fatal("setup: the open should start")
	}
	m.Update(steppedOut("← back from fresh", "job1"))
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cur := m.current(); cur == nil || cur.SessionID != fresh || m.cameFrom != "job1" {
		t.Errorf("after esc: cursor in row %d, came from %q; want the cursor on the session the user came out of", m.cursor, m.cameFrom)
	}
}

// `cav -o` with several matches shows every one of them to pick from: the
// selection goes to all directories when a match lives outside, and stays
// when none does. Matches that are all stopped show in the stopped window.
func TestOpenByNameShowsEveryMatchToPickFrom(t *testing.T) {
	shown := func(m *Model) []string {
		var names []string
		for _, s := range m.view {
			names = append(names, m.displayName(s))
		}
		return names
	}
	refresh := func(m *Model, states map[string]string) refreshResult {
		rr := refreshResult{sessions: m.all, roster: claude.Roster{}, states: states, live: map[string]bool{}}
		for i, s := range m.all {
			rr.roster[s.SessionID] = "job" + string(rune('0'+i))
			rr.live[s.SessionID] = states[s.SessionID] != "stopped"
		}
		return rr
	}

	// The start directory holds sessions that pass the filter by their path.
	m := openModel(t, "deploy-a", "deploy-b", "x1", "x2")
	m.all[0].CWD, m.all[1].CWD = "/work/a", "/work/b"
	m.all[2].CWD, m.all[3].CWD = "/src/deploy-tools", "/src/deploy-tools"
	m.launchDir, m.dirSel = "/src/deploy-tools", "/src/deploy-tools"
	m.autoOpen = "deploy"
	m.Update(refresh(m, map[string]string{}))
	if got := shown(m); !slices.Contains(got, "deploy-a") || !slices.Contains(got, "deploy-b") {
		t.Errorf("note %q, rows shown %q; want the two matches among them", m.status, got)
	}

	// One match in each window, both in the selected directory: it stays.
	m = openModel(t, "deploy-a", "deploy-b")
	m.all[0].CWD, m.all[1].CWD = "/work/a", "/work/a"
	m.launchDir, m.dirSel = "/work/a", "/work/a"
	m.autoOpen = "deploy"
	m.Update(refresh(m, map[string]string{m.all[1].SessionID: "stopped"}))
	if m.dirSel != "/work/a" || len(m.view) != 1 || !strings.Contains(m.status, "1 of them in the other window") {
		t.Errorf("a match in each window, both in the selected directory: selection %q, %d rows, note %q; want it kept, with the active match, and a note for the other", m.dirSel, len(m.view), m.status)
	}

	// A row that only passes the filter by its path is no match: the note
	// still tells of the match in the other window.
	m = openModel(t, "deploy-a", "deploy-b", "x1")
	m.all[2].CWD = "/src/deploy-tools"
	m.autoOpen = "deploy"
	m.Update(refresh(m, map[string]string{m.all[1].SessionID: "stopped"}))
	if m.stoppedView || len(m.view) != 2 || !strings.Contains(m.status, "1 of them in the other window") {
		t.Errorf("stopped window = %v, rows %q, note %q; want the main window, and a note for the stopped match", m.stoppedView, shown(m), m.status)
	}

	// Every match is stopped: the stopped window shows them.
	m = openModel(t, "deploy-a", "deploy-b", "one")
	m.autoOpen = "deploy"
	m.Update(refresh(m, map[string]string{m.all[0].SessionID: "stopped", m.all[1].SessionID: "stopped"}))
	if !m.stoppedView || len(m.view) != 2 {
		t.Errorf("both matches are stopped: stopped window = %v, %d rows; want the two shown there", m.stoppedView, len(m.view))
	}
}

// A listing that works is kept, also when it came by the fallback path (the
// records could not be read for one refresh). The next refresh merges with it.
func TestAListingFromTheFallbackPathIsKept(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const at = `"updatedAt":"2026-01-01T12:00:00Z"`
	writeJobState(t, home, "aaaa0001", `{"sessionId":"aaaa0001-sid","name":"with-worker","state":"working",`+at+`}`)
	writeJobState(t, home, "bbbb0001", `{"sessionId":"bbbb0001-sid","name":"asleep","state":"blocked",`+at+`}`)
	emptyScanState(t)
	mainRootFn = func(string) string { return "" }
	origCavs, origKept := otherCavsFn, recordsKept
	otherCavsFn = func() (int, bool) { return 0, true }
	recordsKept = func() bool { return true }
	t.Cleanup(func() { otherCavsFn, recordsKept = origCavs, origKept })
	w := worker("aaaa0001", "idle")
	listedAsleep := claude.Session{JobID: "bbbb0001", SessionID: "bbbb0001-sid", Kind: "background", Name: "asleep"}
	asleep := func(m *Model) *claude.Session {
		i := slices.IndexFunc(m.all, func(s claude.Session) bool { return s.SessionID == "bbbb0001-sid" })
		if i < 0 {
			t.Fatal("setup: the session with no process should be listed")
		}
		return &m.all[i]
	}
	src := &sessionSource{safetyPoll: time.Minute}
	m := openModel(t)

	stubLiveRecords(t, []claude.Session{w}, true) // cav starts under load: the listing is cut off
	stubLiveSessions(t, nil, errors.New("signal: killed"))
	m.Update(doRefresh(src, "", false))
	if !m.noListing || !m.attachesBare(asleep(m)) {
		t.Fatalf("setup: the listing failed: no listing = %v, want a bare attach", m.noListing)
	}

	w2 := worker("cccc0001", "idle") // a worker that started meanwhile
	stubLiveRecords(t, nil, false)   // ps is cut off once, and the CLI answers
	stubLiveSessions(t, []claude.Session{w, w2, listedAsleep}, nil)
	src.listedAt, src.force = time.Now().Add(-time.Hour), true // the last try is long ago, and the user pressed r
	m.Update(doRefresh(src, "", false))

	stubLiveRecords(t, []claude.Session{w, w2}, true) // the records answer again
	asked := stubLiveSessions(t, []claude.Session{w, w2, listedAsleep}, nil)
	m.Update(doRefresh(src, "", false))
	if m.noListing || !m.live["bbbb0001-sid"] || !m.attachesBare(asleep(m)) || *asked != 0 {
		t.Errorf("no listing = %v, listed = %v, bare attach = %v, claude asked %d times; want the kept listing, and no new question",
			m.noListing, m.live["bbbb0001-sid"], m.attachesBare(asleep(m)), *asked)
	}

	// The daemon drops the session: with records that can tell, and none for
	// it, the open respawns. This is every respawn on a claude that keeps records.
	stubLiveSessions(t, []claude.Session{w}, nil)
	src.force = true
	m.Update(doRefresh(src, "", false))
	if m.attachesBare(asleep(m)) {
		t.Error("not listed, no worker, and the records can tell: the open must respawn")
	}
}

// The header says so while cav does not know what the daemon lists: sessions
// can be missing from the list, and an open attaches with no respawn.
func TestTheHeaderSaysWhenTheListingFailed(t *testing.T) {
	m := openModel(t, "aaa")
	m.width, m.height = 120, 30
	if head := strings.Join(m.headerLines(), "\n"); strings.Contains(head, "claude agents failed") {
		t.Fatalf("no failure yet, but the header says: %s", head)
	}
	m.noListing = true
	if head := strings.Join(m.headerLines(), "\n"); !strings.Contains(head, "claude agents failed: retrying") {
		t.Errorf("the listing failed, the header must say so: %s", head)
	}
}

// The pane and the scratch session run the script openCurrent picked, with its
// env: the same one the popup and the plain handoff run.
func TestThePaneAndTheScratchSessionRunThePickedScript(t *testing.T) {
	for _, style := range []string{"pane", "switch"} {
		m, _, listing := attachModel(t)
		dir := t.TempDir()
		log := filepath.Join(dir, "tmux.log")
		fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + log + "\ncase \"$1\" in split-window|new-session) echo %7 ;; esac\n"
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("TMUX", "/tmp/fake,1,0")
		m.cfg.Attach.TmuxScratch, m.cfg.Attach.TmuxStyle = true, style
		m.Update(listing(true))
		m.cursor = 0
		given := func() string {
			b, _ := os.ReadFile(log)
			os.Remove(log)
			return string(b)
		}

		if cmd := m.openCurrent(); cmd == nil {
			t.Fatalf("%s: the open should start, error %v", style, m.err)
		}
		bare, _ := claude.OpenShell("job0", "aaa", false)
		if args := given(); !strings.Contains(args, bare) || strings.Contains(args, "respawn") ||
			!strings.Contains(args, "\nCAV_JOB=job0\n") || !strings.Contains(args, "\nCAV_TITLE=aaa\n") {
			t.Errorf("%s, a listed session: tmux must get the bare attach script and its env, got:\n%.300s", style, args)
		}

		m.live = map[string]bool{}
		if cmd := m.openCurrent(); cmd == nil {
			t.Fatalf("%s: the second open should start, error %v", style, m.err)
		}
		first, _ := claude.OpenShell("job0", "aaa", true)
		if args := given(); !strings.Contains(args, first) {
			t.Errorf("%s, a session that is not listed: tmux must get the script that respawns first, got:\n%.300s", style, args)
		}
	}
}
