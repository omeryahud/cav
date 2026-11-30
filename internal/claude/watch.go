package claude

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

// statEvery is how often the stat check runs. Tests shorten it.
var statEvery = time.Second

// Watcher tells when claude changes the files cav reads its sessions from, so
// cav can refresh on a change and not on a timer.
type Watcher struct {
	fs       *fsnotify.Watcher
	events   <-chan fsnotify.Event // fs.Events
	errs     <-chan error          // fs.Errors
	ticks    <-chan time.Time      // when the stat check runs
	stop     func()                // ends the ticks
	changed  chan struct{}
	sessions string // the process records: written in place, so fsnotify follows them
	jobs     string // the job directories

	// The stat check. It covers what fsnotify cannot follow on kqueue: a file
	// replaced by a rename, and one that lives only a moment.
	mu        sync.Mutex
	stamps    map[string]fileStamp // a file or a directory, and how it looked last
	keep      map[string]bool      // checked even while it does not exist
	records   map[string]fileStamp // each process record, and how it looked last
	recordsAt fileStamp            // the records directory when its names were read
}

// fileStamp tells one version of a file from the next. It is zero for no file.
type fileStamp struct {
	inode   uint64
	size    int64
	modTime int64
}

// NewWatcher watches the process records, the attach journal, the list of
// jobs, the roster and the extra files. It fails when it cannot watch the records.
func NewWatcher(extra ...string) (*Watcher, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	fs, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := newWatcher(filepath.Join(home, ".claude"), extra)
	w.fs, w.events, w.errs = fs, fs.Events, fs.Errors
	if err := fs.Add(w.sessions); err != nil {
		fs.Close()
		return nil, err
	}
	ticker := time.NewTicker(statEvery)
	w.ticks, w.stop = ticker.C, ticker.Stop
	go w.run()
	return w, nil
}

// newWatcher sets up the stat check under root, claude's directory. Only the
// process records also get fsnotify: cav needs their changes at once.
func newWatcher(root string, extra []string) *Watcher {
	w := &Watcher{
		changed:  make(chan struct{}, 1),
		sessions: filepath.Join(root, "sessions"),
		jobs:     filepath.Join(root, "jobs"),
		stamps:   map[string]fileStamp{},
		keep:     map[string]bool{},
	}
	// For the two directories a new stamp means that an entry came or went.
	checked := []string{w.jobs, filepath.Join(root, "daemon", "attach-journal"), filepath.Join(root, "daemon", "roster.json")}
	for _, path := range append(checked, extra...) {
		w.stamps[path], w.keep[path] = stampOf(path), true
	}
	w.sawRecords()
	return w
}

// Changed gets one token when something changed since the last one was taken.
func (w *Watcher) Changed() <-chan struct{} { return w.changed }

// Close stops the watch.
func (w *Watcher) Close() {
	w.fs.Close()
	w.stop()
}

// TrackJobs also checks the records of these jobs. A job is checked until its
// directory is gone: claude still writes the last state after the worker ends.
func (w *Watcher) TrackJobs(ids []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range ids {
		state := filepath.Join(w.jobs, id, "state.json")
		if _, tracked := w.stamps[state]; !tracked {
			w.stamps[state] = stampOf(state)
		}
	}
}

// Repair watches the process records again when their directory was removed
// and made again. Every refresh runs it.
func (w *Watcher) Repair() {
	if !w.Watching() {
		_ = w.fs.Add(w.sessions)
	}
}

// Watching reports whether fsnotify watches the process records now.
func (w *Watcher) Watching() bool {
	return slices.Contains(w.fs.WatchList(), w.sessions)
}

func stampOf(path string) fileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	s := fileStamp{size: fi.Size(), modTime: fi.ModTime().UnixNano()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.inode = uint64(st.Ino)
	}
	return s
}

// filesChanged reports whether something the stat check covers is new, gone
// or changed since the last look. It drops the record of a job that is gone.
func (w *Watcher) filesChanged() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	changed := w.recordsChanged()
	for file, seen := range w.stamps {
		now := stampOf(file)
		if now != seen {
			changed = true
			w.stamps[file] = now
		}
		if now == (fileStamp{}) && !w.keep[file] && !exists(filepath.Dir(file)) {
			delete(w.stamps, file)
		}
	}
	return changed
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// recordsChanged reports whether a process record came, went or changed with
// no event. fsnotify loses a record that lived only a moment, and its name.
func (w *Watcher) recordsChanged() bool {
	seen := w.records
	if stampOf(w.sessions) == w.recordsAt || !w.readRecords() {
		// No record came or went, as far as cav can tell: look at each one.
		w.records = make(map[string]fileStamp, len(seen))
		for path := range seen {
			w.records[path] = stampOf(path)
		}
	}
	return !maps.Equal(seen, w.records)
}

// sawRecords notes how the records look now. It runs at the start, and when
// fsnotify reports a record: the stat check must not report that change again.
func (w *Watcher) sawRecords() {
	w.mu.Lock()
	w.readRecords()
	w.mu.Unlock()
}

// readRecords takes the directory's stamp first: a change between the two
// reads then shows as a new stamp at the next look. Key files are left out.
func (w *Watcher) readRecords() (ok bool) {
	at := stampOf(w.sessions)
	entries, err := os.ReadDir(w.sessions)
	if err != nil && at != (fileStamp{}) {
		return false // the directory is there but not readable now: keep what cav knew
	}
	w.recordsAt = at
	w.records = make(map[string]fileStamp, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			path := filepath.Join(w.sessions, e.Name())
			w.records[path] = stampOf(path)
		}
	}
	return true
}

func (w *Watcher) run() {
	for {
		select {
		case ev, ok := <-w.events:
			if !ok {
				return
			}
			if w.matters(ev) {
				w.sawRecords() // before the token: the refresh reads after it
				w.notify()
			}
		case _, ok := <-w.errs:
			if !ok {
				return
			}
			w.notify() // an event may be lost: look again
		case <-w.ticks:
			if w.filesChanged() {
				w.notify()
			}
		}
	}
}

func (w *Watcher) notify() {
	select {
	case w.changed <- struct{}{}:
	default: // a token already waits
	}
}

// matters reports whether an fsnotify event is a change cav shows. Next to
// each process record lies a key file that cav does not read.
func (w *Watcher) matters(ev fsnotify.Event) bool {
	return ev.Op != fsnotify.Chmod && strings.HasSuffix(ev.Name, ".json")
}
