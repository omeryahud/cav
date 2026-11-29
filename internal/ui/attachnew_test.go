package ui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/omeryahud/cav/internal/claude"
	"github.com/omeryahud/cav/internal/config"
)

// attachModel is a model with an old session and a new one, "fresh" (job1),
// and a refresh that lists the new one with or without a worker.
func attachModel(t *testing.T) (m *Model, fresh string, listing func(live bool) refreshResult) {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // opening a session may write the trust flag
	t.Setenv("TMUX", "")
	m = openModel(t, "aaa", "fresh")
	m.refreshes = make(chan refreshResult)
	close(m.refreshes) // the wait for the next refresh returns at once: see commands
	fresh = m.all[1].SessionID
	listing = func(live bool) refreshResult {
		return refreshResult{sessions: m.all, roster: claude.Roster{fresh: "job1"},
			states: map[string]string{}, live: map[string]bool{fresh: live}}
	}
	return m, fresh, listing
}

// opened reports whether cav opened the session: an open stamps the entry time.
func opened(m *Model, sessionID string) bool { return m.entered.At(sessionID) != 0 }

// commands counts the commands a handler returned: a batch holds several. It
// runs a lone command, which returns at once only on a model from attachModel.
func commands(t *testing.T, m *Model, cmd tea.Cmd) int {
	t.Helper()
	if cmd == nil {
		return 0
	}
	select {
	case <-m.refreshes:
	default:
		t.Fatal("commands needs a model from attachModel: a wait for the next refresh would hang")
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		return len(batch)
	}
	return 1
}

// `cav -n -a`: the new session is highlighted when it is listed and opened
// when its worker runs. Before that an open would respawn a starting worker.
func TestAttachNewOpensTheSessionOnceItsWorkerRuns(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	if !strings.Contains(m.status, "created fresh") {
		t.Errorf("note = %q, want it to name the new session", m.status)
	}
	if _, cmd := m.update(listing(false)); commands(t, m, cmd) != 1 {
		t.Fatalf("no worker yet: %d commands, want only the wait for the next refresh", commands(t, m, cmd))
	}
	if cur := m.current(); cur == nil || cur.SessionID != fresh || opened(m, fresh) || m.attachJob != "job1" {
		t.Fatalf("no worker yet: cursor on %+v, opened = %v, waiting for %q; want it highlighted and still waiting", cur, opened(m, fresh), m.attachJob)
	}

	m.cursor = 0 // the user moved on meanwhile
	_, cmd := m.update(listing(true))
	if cur := m.current(); !opened(m, fresh) || m.attachJob != "" || cur == nil || cur.SessionID != fresh {
		t.Errorf("the worker runs: opened = %v, still waiting for %q, cursor on %+v; want the session opened", opened(m, fresh), m.attachJob, cur)
	}
	if n := commands(t, m, cmd); n != 2 {
		t.Errorf("the worker runs: %d commands, want the attach next to the wait for the next refresh", n)
	}
}

// The worker can run before `claude --bg` returns. No refresh is due then, so
// the session must open when the create reports.
func TestAttachNewOpensAtOnceWhenTheWorkerAlreadyRuns(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(listing(true))
	_, cmd := m.update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	if cur := m.current(); cmd == nil || !opened(m, fresh) || m.attachJob != "" || cur == nil || cur.SessionID != fresh {
		t.Errorf("command = %v, opened = %v, waiting for %q, cursor on %+v; want the session opened at once", cmd != nil, opened(m, fresh), m.attachJob, cur)
	}
}

// The same moments without -a only highlight.
func TestANewSessionWithoutAttachIsOnlyHighlighted(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(listing(true))
	_, cmd := m.update(createdMsg{jobID: "job1", label: "fresh"})
	if cur := m.current(); cmd != nil || cur == nil || cur.SessionID != fresh || opened(m, fresh) || m.attachJob != "" {
		t.Errorf("command = %v, cursor on %+v, opened = %v, waiting for %q; want it highlighted, not opened", cmd != nil, cur, opened(m, fresh), m.attachJob)
	}
}

// A worker that never starts must not leave -a armed: a session made later
// would then open by itself. The wait ends on the tick, with no refresh.
func TestAttachNewGivesUpWhenTheWorkerDoesNotStart(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	if wait := time.Until(m.attachBy); wait <= 0 || wait > m.cfg.Timeouts.Command {
		t.Fatalf("the wait ends in %v, want within timeouts.commandMs", wait)
	}
	m.Update(listing(false))
	m.status = ""
	if !m.needsTick() {
		t.Fatal("the tick must run while -a waits: it is what ends the wait on time")
	}

	m.attachBy = time.Now().Add(-time.Second)
	m.Update(tickMsg{})
	if m.attachJob != "" || opened(m, fresh) || !strings.Contains(m.status, "did not start") {
		t.Errorf("after its time: waiting for %q, opened = %v, note %q; want it given up with a note", m.attachJob, opened(m, fresh), m.status)
	}
	m.Update(listing(true))
	if opened(m, fresh) {
		t.Error("a worker that comes after cav gave up must not open the session")
	}
}

// The end of the wait counts also when the refresh that shows the worker is
// the first thing after it: the user does something else by then.
func TestAttachNewDoesNotOpenAfterItsTime(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	m.attachBy = time.Now().Add(-time.Second)
	m.Update(listing(true))
	if opened(m, fresh) || m.attachJob != "" || !strings.Contains(m.status, "started too late") {
		t.Errorf("a worker shown after the wait ended: opened = %v, waiting for %q, note %q; want it left closed, with a note", opened(m, fresh), m.attachJob, m.status)
	}
}

// When the wait ends with the session not opened, the note must give the
// real reason, and say nothing when the user opened the session by hand.
func TestAttachNewSaysWhyItDidNotOpen(t *testing.T) {
	m, _, _ := attachModel(t)
	m.Update(createdMsg{label: "fresh", attach: true}) // `claude --bg` printed no job id cav can read
	if m.attachJob != "" || !strings.Contains(m.status, "could not read its job id") {
		t.Errorf("no job id: waiting for %q, note %q; want nothing armed and a note", m.attachJob, m.status)
	}

	late := func(m *Model) {
		m.attachBy = time.Now().Add(-time.Second)
		m.Update(tickMsg{})
	}
	m, _, _ = attachModel(t)
	m.Update(createdMsg{jobID: "job9", label: "lost", attach: true}) // never listed
	if late(m); !strings.Contains(m.status, "did not start") {
		t.Errorf("never listed: note %q, want one that says it did not start", m.status)
	}

	m, fresh, listing := attachModel(t)
	m.Update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	m.filter = "aaa" // the new session runs, but the filter hides it
	m.Update(listing(true))
	if opened(m, fresh) {
		t.Fatal("setup: a hidden session cannot be opened")
	}
	if late(m); !strings.Contains(m.status, "not in this view") {
		t.Errorf("hidden by a filter: note %q, want one that says the session runs but is not in this view", m.status)
	}

	m, _, listing = attachModel(t)
	m.Update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	m.Update(listing(false))
	m.openCurrent() // by hand, and the user stays past the end of the wait
	m.status = "← back from fresh"
	if late(m); m.status != "← back from fresh" || m.attachJob != "" {
		t.Errorf("opened by hand: note %q, waiting for %q; want the note left alone and the wait over", m.status, m.attachJob)
	}
}

// A prompt that is open takes the keys. Opening the session under it would
// send the `y` meant for the prompt into the session.
func TestAttachNewWaitsWhileAPromptIsOpen(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.Update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	m.mode = modeConfirm
	m.Update(listing(true))
	if opened(m, fresh) || m.attachJob != "job1" {
		t.Fatalf("a prompt is open: opened = %v, waiting for %q; want the open to wait", opened(m, fresh), m.attachJob)
	}

	m.mode = modeList
	m.Update(tickMsg{})
	if !opened(m, fresh) {
		t.Error("the prompt is closed: the next tick must open the session")
	}
}

// Opened by hand while -a waits: it must not open a second time.
func TestAttachNewDoesNotOpenWhatTheUserOpened(t *testing.T) {
	m, _, listing := attachModel(t)
	m.Update(createdMsg{jobID: "job1", label: "fresh", attach: true})
	m.Update(listing(false))

	if cmd := m.openCurrent(); cmd == nil {
		t.Fatal("setup: the session should open by hand")
	}
	m.cursor = 0 // stepped out, moved on
	m.Update(listing(true))
	if m.attachJob != "" || m.cursor != 0 {
		t.Errorf("the worker runs: still waiting for %q, cursor at %d; want no second open and the cursor left alone", m.attachJob, m.cursor)
	}
}

// -a belongs to the session `cav -n` makes. A create that fails arms nothing,
// and a create from the TUI never attaches.
func TestAttachTravelsWithTheCreateItBelongsTo(t *testing.T) {
	m, fresh, listing := attachModel(t)
	m.attachNew = true
	m.Update(actionMsg{err: errors.New("claude --bg: failed")})
	m.Update(createdMsg{jobID: "job1", label: "fresh"}) // a later `n`
	m.Update(listing(true))
	if m.attachJob != "" || opened(m, fresh) {
		t.Errorf("a later create: waiting for %q, opened = %v; want only a highlight", m.attachJob, opened(m, fresh))
	}

	fakeClaude(t)
	ns := config.Defaults().NewSession
	for _, attach := range []bool{true, false} {
		msg, ok := createCmd(t.TempDir(), "n", "", ns, 10*time.Second, attach)().(createdMsg)
		if !ok || msg.attach != attach {
			t.Errorf("createCmd(attach %v) gave %+v, want a createdMsg that carries it", attach, msg)
		}
	}
}

// Init starts the refresh loop and, for `cav -n`, the create.
func TestInitStartsTheLoopAndTheStartupCreate(t *testing.T) {
	loopHome(t)
	fakeClaude(t)
	start := func(newDir string) (*Model, tea.Cmd) {
		m := openModel(t, "aaa")
		m.initNewDir, m.initNewName = newDir, "x"
		cmd := m.Init()
		t.Cleanup(func() { close(m.quit) })
		return m, cmd
	}

	_, cmd := start("")
	if cmd == nil {
		t.Fatal("Init must wait for the first refresh")
	}
	if _, ok := cmd().(refreshResult); !ok {
		t.Error("with no -n, Init returns only the wait for a refresh, and the loop must send one")
	}
	_, cmd = start(t.TempDir())
	if batch, ok := cmd().(tea.BatchMsg); !ok || len(batch) != 2 {
		t.Errorf("with -n, Init must return the wait for a refresh and the create, got %d commands", len(batch))
	}
}

// `cav -n x -a` starts the create with the flag. `cav` alone starts none.
func TestStartupCreateCarriesTheAttachFlag(t *testing.T) {
	m, _, _ := attachModel(t)
	if m.startupCreate() != nil {
		t.Fatal("no -n: there must be no create at startup")
	}

	fakeClaude(t)
	m.initNewDir, m.initNewName, m.attachNew = t.TempDir(), "x", true
	if msg, ok := m.startupCreate()().(createdMsg); !ok || !msg.attach || msg.label != "x" {
		t.Errorf("startupCreate gave %+v, want the create of x with -a", msg)
	}
	m.attachNew = false
	if msg, ok := m.startupCreate()().(createdMsg); !ok || msg.attach {
		t.Errorf("without -a: startupCreate gave %+v, want no attach", msg)
	}
}
