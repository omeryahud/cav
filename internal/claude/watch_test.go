package claude

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// claudeDir makes the directories claude keeps under a new root.
func claudeDir(t *testing.T, root string) {
	t.Helper()
	for _, dir := range []string{"sessions", "daemon/attach-journal", "jobs/aaaa0001", "jobs/bbbb0001"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// fastStat makes the stat check run often for the length of a test.
func fastStat(t *testing.T) {
	t.Helper()
	orig := statEvery
	statEvery = 20 * time.Millisecond
	t.Cleanup(func() { statEvery = orig })
}

// watchedHome returns a home with claude's directories and a watcher on it.
func watchedHome(t *testing.T, extra ...string) (root string, w *Watcher) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root = filepath.Join(home, ".claude")
	claudeDir(t, root)
	fastStat(t)
	w, err := NewWatcher(extra...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	return root, w
}

// statWatcher is a watcher with the stat check only: no fsnotify, no clock,
// no goroutine. It tracks job aaaa0001, whose record is state.
func statWatcher(t *testing.T) (w *Watcher, root, state string) {
	t.Helper()
	root = t.TempDir()
	claudeDir(t, root)
	state = filepath.Join(root, "jobs", "aaaa0001", "state.json")
	write(t, state, "{}")
	w = newWatcher(root, nil)
	w.TrackJobs([]string{"aaaa0001"})
	return w, root, state
}

// fedWatcher runs the watcher's loop on events the test feeds by hand, in
// place of fsnotify's. The stat check runs for real.
func fedWatcher(t *testing.T) (w *Watcher, root string, feed chan<- fsnotify.Event) {
	t.Helper()
	root = t.TempDir()
	claudeDir(t, root)
	fastStat(t)
	events := make(chan fsnotify.Event)
	w = newWatcher(root, nil)
	w.events, w.errs = events, make(chan error)
	go w.run()
	t.Cleanup(func() { close(events) })
	return w, root, events
}

// changed waits for a token. The wait is long: a loaded machine is slow.
func changed(w *Watcher) bool {
	select {
	case <-w.Changed():
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// quiet reports whether no token comes during many runs of the stat check.
func quiet(w *Watcher) bool {
	select {
	case <-w.Changed():
		return false
	case <-time.After(15 * statEvery):
		return true
	}
}

// settle takes the tokens of the events still on their way.
func settle(w *Watcher) {
	for {
		select {
		case <-w.Changed():
		case <-time.After(time.Second):
			return
		}
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// replace writes path the way claude writes a job record: a temp file, then a rename.
func replace(t *testing.T, path string, n int) {
	t.Helper()
	tmp := fmt.Sprintf("%s.tmp.%04x", path, n)
	write(t, tmp, fmt.Sprintf(`{"n":%d}`, n))
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// openFiles counts this process's open file descriptors. It reads the names
// only: with a kqueue open, a stat of each entry of /dev/fd fails on macOS.
func openFiles(t *testing.T) int {
	t.Helper()
	dir, err := os.Open("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}

// Which fsnotify events are a change cav shows. No clock in this test.
func TestWatcherMatters(t *testing.T) {
	w := &Watcher{}
	for _, tc := range []struct {
		name string
		path string
		op   fsnotify.Op
		want bool
	}{
		{"a process record", "/h/.claude/sessions/123.json", fsnotify.Write, true},
		{"a process record goes away", "/h/.claude/sessions/123.json", fsnotify.Remove, true},
		{"a key file next to it", "/h/.claude/sessions/123.abc.key", fsnotify.Create, false},
		{"a mode change", "/h/.claude/sessions/123.json", fsnotify.Chmod, false},
		{"the directory itself", "/h/.claude/sessions", fsnotify.Remove, false},
	} {
		if got := w.matters(fsnotify.Event{Name: tc.path, Op: tc.op}); got != tc.want {
			t.Errorf("%s: matters = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// What counts as a change of a file that claude replaces by a rename.
func TestWatcherChecksTheReplacedFiles(t *testing.T) {
	w, root, state := statWatcher(t)
	roster := filepath.Join(root, "daemon", "roster.json")
	if w.filesChanged() {
		t.Error("nothing changed since the job was tracked")
	}
	replace(t, state, 1)
	if !w.filesChanged() || w.filesChanged() {
		t.Error("a replaced record must count as a change, once")
	}
	write(t, filepath.Join(root, "jobs", "bbbb0001", "state.json"), "{}")
	if w.filesChanged() {
		t.Error("the record of a job with no worker is not checked")
	}

	write(t, roster, "{}")
	if !w.filesChanged() {
		t.Error("a roster that appears must count as a change")
	}
	remove(t, roster)
	if !w.filesChanged() {
		t.Error("a roster that goes must count as a change")
	}
	write(t, roster, "{}")
	if !w.filesChanged() {
		t.Error("the roster is checked also while it does not exist")
	}
}

// Each part of the stamp catches a change the other two miss.
func TestWatcherStampTellsTwoVersionsApart(t *testing.T) {
	w, _, state := statWatcher(t)
	old := time.Now().Add(-time.Hour)
	backdate := func() {
		if err := os.Chtimes(state, old, old); err != nil {
			t.Fatal(err)
		}
	}
	replace(t, state, 1)
	backdate()
	w.filesChanged()

	replace(t, state, 2) // a new file of the same size, then given the same time
	backdate()
	if !w.filesChanged() {
		t.Error("a new file of the same size and time must count: its inode differs")
	}
	write(t, state, `{"n":3}`) // in place: the same inode and size
	if !w.filesChanged() {
		t.Error("a write in place of the same size must count: its time differs")
	}
	write(t, state, `{"n":"four"}`)
	backdate()
	w.filesChanged()
	write(t, state, `{"n":5}`)
	backdate()
	if !w.filesChanged() {
		t.Error("a write in place with the same time must count: its size differs")
	}
}

// A job is checked from the first TrackJobs call until its directory is gone.
func TestWatcherTracksAJobUntilItIsDeleted(t *testing.T) {
	w, root, state := statWatcher(t)
	replace(t, state, 1)
	w.TrackJobs([]string{"aaaa0001", "bbbb0001"}) // tracked twice: the old stamp must stay
	if !w.filesChanged() {
		t.Error("tracking a job again must not hide a change since the last look")
	}
	w.TrackJobs(nil) // the workers ended: claude still writes the last state
	replace(t, state, 2)
	if !w.filesChanged() {
		t.Error("the last state of a job whose worker ended must count")
	}

	remove(t, filepath.Join(root, "jobs", "aaaa0001"))
	changed := w.filesChanged()
	if _, tracked := w.stamps[state]; !changed || tracked {
		t.Errorf("a deleted job: changed = %v, still tracked = %v; want a change, and the job out of the check", changed, tracked)
	}
}

// The list of jobs and the attach journal are directories checked by their
// stamp: it moves when an entry comes, goes, or is replaced by a rename.
func TestWatcherSeesEntriesComeAndGo(t *testing.T) {
	w, root, _ := statWatcher(t)
	entry := filepath.Join(root, "daemon", "attach-journal", "gesture.json")
	for _, step := range []struct {
		name string
		do   func()
	}{
		{"an attach starts", func() { write(t, entry, "{}") }},
		{"its journal entry is replaced", func() { replace(t, entry, 1) }},
		{"the attach ends", func() { remove(t, entry) }},
		{"a job appears", func() { claudeJob(t, root, "cccc0001") }},
		{"a job with no worker is deleted", func() { remove(t, filepath.Join(root, "jobs", "bbbb0001")) }},
	} {
		// A directory's time has a coarse clock on some systems: step it back.
		for _, dir := range []string{"jobs", "daemon/attach-journal"} {
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(root, dir), old, old); err != nil {
				t.Fatal(err)
			}
		}
		w.filesChanged()
		step.do()
		if !w.filesChanged() {
			t.Errorf("%s: must count as a change", step.name)
		}
	}
}

func claudeJob(t *testing.T, root, id string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "jobs", id), 0o755); err != nil {
		t.Fatal(err)
	}
}

// One change of a record must start one refresh: fsnotify reports it, so the
// stat check must not report it a second time.
func TestWatcherReportsARecordChangeOnce(t *testing.T) {
	w, root, feed := fedWatcher(t)
	record := filepath.Join(root, "sessions", "123.json")
	if !quiet(w) {
		t.Fatal("nothing changed since the start: the stat check must stay quiet")
	}

	write(t, record, "{}")
	feed <- fsnotify.Event{Name: record, Op: fsnotify.Create}
	if !changed(w) || !quiet(w) {
		t.Error("a new record that fsnotify reported must give one token, not two")
	}
	remove(t, record)
	feed <- fsnotify.Event{Name: record, Op: fsnotify.Remove}
	if !changed(w) || !quiet(w) {
		t.Error("a record's end that fsnotify reported must give one token, not two")
	}
}

// fsnotify misses the end of a record that lived too short to be opened. The
// stat check sees it, also when the event of the key file next to it comes.
func TestWatcherSeesARecordGoWithoutAnEvent(t *testing.T) {
	w, root, feed := fedWatcher(t)
	key := filepath.Join(root, "sessions", "123.abc.key")
	record := filepath.Join(root, "sessions", "123.json")
	write(t, key, "k")
	feed <- fsnotify.Event{Name: key, Op: fsnotify.Create}
	if !quiet(w) {
		t.Error("a key file alone is no change")
	}
	write(t, record, "{}")
	feed <- fsnotify.Event{Name: record, Op: fsnotify.Create}
	if !changed(w) {
		t.Fatal("setup: the new record must give a token")
	}

	remove(t, record) // no event for the record
	remove(t, key)
	feed <- fsnotify.Event{Name: key, Op: fsnotify.Remove}
	if !changed(w) {
		t.Error("a record that goes with no event of its own must count as a change")
	}
}

// A record that is there when cav starts is no change.
func TestWatcherStartsQuietWithRecordsThere(t *testing.T) {
	root := t.TempDir()
	claudeDir(t, root)
	write(t, filepath.Join(root, "sessions", "123.json"), "{}")
	w := newWatcher(root, nil)
	if w.filesChanged() {
		t.Error("the records that are there at the start are not a change")
	}
}

func TestWatcherTellsWhenASessionChanges(t *testing.T) {
	root, w := watchedHome(t)
	w.TrackJobs([]string{"aaaa0001"})

	record := filepath.Join(root, "sessions", "123.json")
	for _, path := range []string{
		record,
		filepath.Join(root, "daemon", "roster.json"),
		filepath.Join(root, "daemon", "attach-journal", "gesture.json"),
		filepath.Join(root, "jobs", "aaaa0001", "state.json"),
	} {
		write(t, path, "{}")
		if !changed(w) {
			t.Errorf("%s: a new file must count as a change", path)
		}
		settle(w)
	}

	write(t, record, `{"status":"idle"}`) // claude rewrites a record in place
	if !changed(w) {
		t.Error("a record written in place must count as a change")
	}
	settle(w)
	remove(t, record)
	if !changed(w) {
		t.Error("a record that goes away (the process ended) must count as a change")
	}
	settle(w)
	remove(t, filepath.Join(root, "jobs", "bbbb0001"))
	if !changed(w) {
		t.Error("a job that is deleted must count as a change, also one with no worker")
	}
}

// fsnotify on kqueue loses files that are replaced by a rename or that live
// only a moment, and leaves them open. cav keeps such files out of it.
func TestWatcherLeaksNoOpenFiles(t *testing.T) {
	root, w := watchedHome(t)
	state := filepath.Join(root, "jobs", "aaaa0001", "state.json")
	write(t, state, "{}")
	w.TrackJobs([]string{"aaaa0001"})
	settle(w)
	before := openFiles(t)

	for i := 0; i < 40; i++ {
		replace(t, state, i)
		time.Sleep(20 * time.Millisecond)
		w.Repair() // every refresh runs it
	}
	if !changed(w) {
		t.Fatal("a burst of replaces must count as a change")
	}
	for i := 100; i < 104; i++ {
		settle(w)
		replace(t, state, i)
		if !changed(w) {
			t.Fatalf("replace %d after the burst gave no token: the record is not followed", i)
		}
	}
	// An attach: its journal entry is replaced a few times, claimed, deleted.
	for i := 0; i < 30; i++ {
		entry := filepath.Join(root, "daemon", "attach-journal", fmt.Sprintf("gesture-%d.json", i))
		write(t, entry, "{}")
		replace(t, entry, 1)
		replace(t, entry, 2)
		if err := os.Rename(entry, entry+".claimed"); err != nil {
			t.Fatal(err)
		}
		remove(t, entry+".claimed")
	}
	if !changed(w) {
		t.Error("attaches must count as a change")
	}
	settle(w)
	if after := openFiles(t); after != before {
		t.Errorf("open files went from %d to %d over 44 replaces and 30 attaches, want no change", before, after)
	}
}

// The records directory can be removed and made again. fsnotify drops its
// watch then, and the repair every refresh runs must set it again.
func TestWatcherRepairsTheRecordsWatch(t *testing.T) {
	root, w := watchedHome(t)
	sessions := filepath.Join(root, "sessions")
	remove(t, sessions)
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	settle(w)
	w.Repair()
	if !slices.Contains(w.fs.WatchList(), sessions) {
		t.Fatal("process records made again must be watched after a repair")
	}
	record := filepath.Join(sessions, "9.json")
	write(t, record, "{}")
	settle(w)
	write(t, record, `{"status":"idle"}`) // in place: only fsnotify sees this
	if !changed(w) {
		t.Error("a record written in place in the new directory must count as a change")
	}
}

// The attach journal is not there on every machine at the start. It is
// checked by stat, so it needs no watch of its own once claude makes it.
func TestWatcherSeesAJournalMadeLater(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".claude")
	if err := os.MkdirAll(filepath.Join(root, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	fastStat(t)
	w, err := NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)

	journal := filepath.Join(root, "daemon", "attach-journal")
	if err := os.MkdirAll(journal, 0o755); err != nil {
		t.Fatal(err)
	}
	settle(w)
	write(t, filepath.Join(journal, "gesture.json"), "{}")
	if !changed(w) {
		t.Error("an attach in a journal made after the start must count as a change")
	}
}

// Another cav saves its marks by a rename: that must wake this cav too.
func TestWatcherTellsWhenAnExtraFileChanges(t *testing.T) {
	marks := filepath.Join(t.TempDir(), "unparked.json")
	write(t, marks, "[]")
	_, w := watchedHome(t, marks)

	replace(t, marks, 1)
	if !changed(w) {
		t.Error("a replaced extra file must count as a change")
	}
}

// An fsnotify error can mean a lost event, so cav looks again.
func TestWatcherRefreshesOnAnFsnotifyError(t *testing.T) {
	events, errs := make(chan fsnotify.Event), make(chan error)
	w := &Watcher{events: events, errs: errs, changed: make(chan struct{}, 1)}
	go w.run()
	defer close(events)

	events <- fsnotify.Event{Name: "/h/.claude/sessions/1.json", Op: fsnotify.Chmod}
	errs <- errors.New("the event queue overflowed")
	if !changed(w) {
		t.Error("an fsnotify error must count as a change")
	}
}

// Many changes at once leave one token: cav refreshes once for a burst.
func TestWatcherMergesABurst(t *testing.T) {
	w := &Watcher{changed: make(chan struct{}, 1)}
	for i := 0; i < 20; i++ {
		w.notify()
	}
	<-w.Changed()
	select {
	case <-w.Changed():
		t.Error("a burst must leave one token, not two")
	default:
	}
}

// With no watch on the process records cav must poll: a watcher that watches
// nothing would leave it with no refresh at all.
func TestNewWatcherFailsWithoutTheProcessRecords(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if w, err := NewWatcher(); err == nil {
		w.Close()
		t.Error("with no sessions directory there is nothing to watch: want an error")
	}

	if os.Geteuid() == 0 {
		return // root opens a directory of any mode
	}
	sessions := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chmod(sessions, 0)
	t.Cleanup(func() { os.Chmod(sessions, 0o755) })
	if w, err := NewWatcher(); err == nil {
		w.Close()
		t.Error("a sessions directory that cannot be opened: want an error")
	}
}
