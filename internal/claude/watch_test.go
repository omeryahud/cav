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

// watchedHome returns a home with the directories claude keeps, and a watcher
// on it that checks the replaced files often.
func watchedHome(t *testing.T, extra ...string) (root string, w *Watcher) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root = filepath.Join(home, ".claude")
	for _, dir := range []string{"sessions", "daemon/attach-journal", "jobs/aaaa0001", "jobs/bbbb0001"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	orig := statEvery
	statEvery = 20 * time.Millisecond
	t.Cleanup(func() { statEvery = orig })
	w, err := NewWatcher(extra...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	return root, w
}

// changed waits for a token. The wait is long: on a loaded machine the first
// event after a new file can take over a second.
func changed(w *Watcher) bool {
	select {
	case <-w.Changed():
		return true
	case <-time.After(5 * time.Second):
		return false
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
	w := &Watcher{sessions: "/h/.claude/sessions"}
	for _, tc := range []struct {
		name string
		path string
		op   fsnotify.Op
		want bool
	}{
		{"a process record", "/h/.claude/sessions/123.json", fsnotify.Write, true},
		{"a process record goes away", "/h/.claude/sessions/123.json", fsnotify.Remove, true},
		{"a key file next to it", "/h/.claude/sessions/123.abc.key", fsnotify.Create, false},
		{"an attach starts", "/h/.claude/daemon/attach-journal/gesture.json", fsnotify.Create, true},
		{"a job appears", "/h/.claude/jobs/cccc0001", fsnotify.Create, true},
		{"a job goes", "/h/.claude/jobs/cccc0001", fsnotify.Remove, true},
		{"a mode change", "/h/.claude/sessions/123.json", fsnotify.Chmod, false},
	} {
		if got := w.matters(fsnotify.Event{Name: tc.path, Op: tc.op}); got != tc.want {
			t.Errorf("%s: matters = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// statWatcher is a watcher with the stat check only: no fsnotify, no clock,
// no goroutine. It checks the roster and tracks job aaaa0001.
func statWatcher(t *testing.T) (w *Watcher, root, state, roster string) {
	t.Helper()
	root = t.TempDir()
	for _, dir := range []string{"sessions", "jobs/aaaa0001", "jobs/bbbb0001"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state, roster = filepath.Join(root, "jobs", "aaaa0001", "state.json"), filepath.Join(root, "daemon", "roster.json")
	write(t, state, "{}")
	w = &Watcher{sessions: filepath.Join(root, "sessions"), jobs: filepath.Join(root, "jobs"),
		stamps: map[string]fileStamp{roster: stampOf(roster)}, keep: map[string]bool{roster: true}}
	w.TrackJobs([]string{"aaaa0001"})
	return w, root, state, roster
}

// What counts as a change of a file that claude replaces by a rename.
func TestWatcherChecksTheReplacedFiles(t *testing.T) {
	w, root, state, roster := statWatcher(t)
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

	if err := os.MkdirAll(filepath.Dir(roster), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, roster, "{}")
	if !w.filesChanged() {
		t.Error("a roster that appears must count as a change")
	}
	if err := os.Remove(roster); err != nil {
		t.Fatal(err)
	}
	if !w.filesChanged() || len(w.stamps) != 2 {
		t.Error("a roster that goes must count, and it is checked also while it does not exist")
	}
}

// Each part of the stamp catches a change the other two miss.
func TestWatcherStampTellsTwoVersionsApart(t *testing.T) {
	w, _, state, _ := statWatcher(t)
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
	w, root, state, _ := statWatcher(t)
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

	if err := os.RemoveAll(filepath.Join(root, "jobs", "aaaa0001")); err != nil {
		t.Fatal(err)
	}
	if !w.filesChanged() || len(w.stamps) != 2 {
		t.Errorf("a deleted job must count as a change and leave the check: %d files checked, want the roster and one job", len(w.stamps))
	}
}

// fsnotify misses the end of a record that lived too short to be opened. The
// directory's own stamp still shows it, unless fsnotify reported the change.
func TestWatcherSeesARecordGoWithoutAnEvent(t *testing.T) {
	w, _, _, _ := statWatcher(t)
	w.stamps[w.sessions], w.keep[w.sessions] = stampOf(w.sessions), true
	record := filepath.Join(w.sessions, "123.json")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(w.sessions, old, old); err != nil {
		t.Fatal(err)
	}
	w.filesChanged()

	write(t, record, "{}")
	w.sawRecords() // fsnotify reported the new record
	if w.filesChanged() {
		t.Error("a change fsnotify reported must not be reported a second time")
	}
	if err := os.Chtimes(w.sessions, old, old); err != nil {
		t.Fatal(err)
	}
	w.sawRecords()
	if err := os.Remove(record); err != nil { // no event for this one
		t.Fatal(err)
	}
	if !w.filesChanged() {
		t.Error("a record that goes with no event must show in the directory's stamp")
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
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if !changed(w) {
		t.Error("a record that goes away (the process ended) must count as a change")
	}
	settle(w)
	if err := os.RemoveAll(filepath.Join(root, "jobs", "bbbb0001")); err != nil {
		t.Fatal(err)
	}
	if !changed(w) {
		t.Error("a job that is deleted must count as a change, also one with no worker")
	}
}

// fsnotify on kqueue can stop following a file that is replaced by a rename,
// and a watch set again by hand leaked open files. The stat check has neither.
func TestWatcherFollowsARecordThroughManyReplaces(t *testing.T) {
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
	settle(w)
	if after := openFiles(t); after != before {
		t.Errorf("open files went from %d to %d over 44 replaces, want no change", before, after)
	}
}

// A directory made after cav started is watched from the next refresh.
func TestWatcherRepairsAMissingDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".claude")
	sessions := filepath.Join(root, "sessions")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)

	journal := filepath.Join(root, "daemon", "attach-journal")
	if err := os.MkdirAll(journal, 0o755); err != nil {
		t.Fatal(err)
	}
	w.Repair()
	write(t, filepath.Join(journal, "gesture.json"), "{}")
	if !changed(w) {
		t.Error("an attach journal made after the start must be watched after a repair")
	}

	if err := os.RemoveAll(sessions); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	settle(w)
	w.Repair()
	if !slices.Contains(w.fs.WatchList(), sessions) {
		t.Fatal("process records made again must be watched after a repair")
	}
	write(t, filepath.Join(sessions, "9.json"), "{}")
	if !changed(w) {
		t.Error("a record in the new directory must count as a change")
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
