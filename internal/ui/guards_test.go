package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/omeryahud/cav/internal/claude"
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
	m.mode = modeList
	m.Update(listing(true))
	if !opened(m, fresh) {
		t.Error("the prompt is closed: the next refresh must open the session")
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
	m.Update(refresh(false))
	if !has() || m.dirSel != feat {
		t.Fatalf("two refreshes from before W: worktree shown = %v, selection %q; want the new worktree kept and selected", has(), m.dirSel)
	}
	m.Update(refresh(true))
	if m.wtChange.path != "" || len(m.worktrees[repo]) != 2 {
		t.Errorf("the refresh shows the worktree: change still kept = %q, %d worktrees; want it settled, listed once", m.wtChange.path, len(m.worktrees[repo]))
	}

	m.Update(worktreeRemovedMsg{repo: repo, path: feat})
	m.Update(refresh(true)) // from before X
	if has() {
		t.Error("a refresh from before X must not bring the removed worktree back")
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

// A session that was just made can have a worker the list does not show yet.
// Opening it must attach, not respawn a worker that is starting.
func TestHasWorkerLooksAtTheRecordsToo(t *testing.T) {
	m := openModel(t, "a")
	s := &m.all[0]
	m.roster = claude.Roster{s.SessionID: "aaaa0001"}
	orig := liveRecord
	t.Cleanup(func() { liveRecord = orig })
	asked, runs := "", false
	liveRecord = func(jobID string) (claude.Session, bool) { asked = jobID; return claude.Session{}, runs }

	if m.hasWorker(s) || asked != "aaaa0001" {
		t.Errorf("no worker in the list or the records: hasWorker = true or the records were not asked (%q)", asked)
	}
	runs = true
	if !m.hasWorker(s) {
		t.Error("the records show a worker the list does not have yet: hasWorker must be true")
	}
	asked, runs = "", false
	if m.live[s.SessionID] = true; !m.hasWorker(s) || asked != "" {
		t.Errorf("the list shows the worker: hasWorker must be true with no read of the records (asked %q)", asked)
	}
}

// d on a session while its stop round runs: the user wants it in the stopped
// window. The round's keep-here mark must not hold it in the main pane.
func TestRemoveDuringAStopRoundWins(t *testing.T) {
	now := time.Now()
	m := autoStopModel(t, now)
	quietJob(t, m)
	cmd := m.autoStopIdle(now, now, now)
	if cmd == nil || m.auto.target != "aaaa0001" {
		t.Fatalf("setup: a round should start and name its target, got %q", m.auto.target)
	}
	m.justStopped["a-sid"] = true // d: the session is hidden and its stop is on its way
	m.status = "stopping a…"

	m.Update(cmd())
	if m.unparked.Has("a-sid") {
		t.Error("the mark of the round must be taken away: the user moved the session to the stopped window")
	}
	if m.auto.busy || m.auto.target != "" || m.status != "stopping a…" {
		t.Errorf("after the round: busy = %v, target %q, note %q; want the round over and the note of d left alone", m.auto.busy, m.auto.target, m.status)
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
	})
	cwdRepoCache, wtCache, wtScanAt = map[string]string{}, map[string][]claude.Worktree{}, time.Time{}
}

// A known repo is asked again only by a full scan, a directory in no repo is
// never asked about, and the caller gets its own copy of the lists.
func TestScanWorktreesAsksGitOnlyWhenItMust(t *testing.T) {
	emptyScanState(t)
	mainRootFn = func(cwd string) string { return strings.TrimSuffix(cwd, "/none") }
	var asked []string
	lists := map[string]int{"/repo": 2}
	worktreesFn = func(repo string) ([]claude.Worktree, bool) {
		asked = append(asked, repo)
		return make([]claude.Worktree, lists[repo]), true
	}
	scan := func() map[string][]claude.Worktree {
		_, wt := scanWorktrees([]string{"/repo", "/none"})
		return wt
	}

	first := scan()
	if _, listed := first[""]; listed || len(asked) != 1 || asked[0] != "/repo" {
		t.Fatalf("git was asked about %q, lists = %v; want only the repo: a directory in no repo has no worktrees", asked, first)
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
}

// git that gives no answer is not "no worktrees", and a refresh must not wait
// for it once per directory.
func TestScanWorktreesKeepsWhatItKnowsWhenGitGivesNoAnswer(t *testing.T) {
	emptyScanState(t)
	mainRootFn = func(string) string { return "/repo" }
	answers := true
	worktreesFn = func(repo string) ([]claude.Worktree, bool) {
		return []claude.Worktree{{Path: repo, Branch: "main"}, {Path: repo + "/wt", Branch: "feat"}}, answers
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
	gitBudget = 20 * time.Millisecond
	mainRootFn = func(string) string { asked++; time.Sleep(50 * time.Millisecond); return "" } // a git that hangs
	scanWorktrees([]string{"/a", "/b", "/c", "/d"})
	if asked != 1 {
		t.Errorf("a git that hangs was asked %d times in one refresh, want once: the budget was spent", asked)
	}

	asked = 0
	cwdRepoCache = map[string]string{}
	mainRootFn = func(cwd string) string { return cwd } // four repos, none known yet
	worktreesFn = func(string) ([]claude.Worktree, bool) { asked++; time.Sleep(50 * time.Millisecond); return nil, false }
	scanWorktrees([]string{"/a", "/b", "/c", "/d"})
	if asked != 1 {
		t.Errorf("a git that hangs was asked for %d worktree lists in one refresh, want one", asked)
	}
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
