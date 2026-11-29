package claude

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// slowTools puts a ps, a pgrep and a git that hang in front of the real ones,
// and gives every tool a short time limit.
func slowTools(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"ps", "pgrep", "git"} {
		// exec: the script becomes the sleep, so the kill ends all of it.
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	orig := toolTimeout
	toolTimeout = 200 * time.Millisecond
	t.Cleanup(func() { toolTimeout = orig })
}

// The refresh loop waits for ps, pgrep and git. One that hangs must be cut
// off, and count as "cannot tell", or the list stops for good.
func TestAToolThatHangsIsCutOff(t *testing.T) {
	slowTools(t)
	me := os.Getpid()
	for name, run := range map[string]func() bool{
		"ps":    func() bool { return len(procStarts([]int{me})) == 0 },
		"pgrep": func() bool { _, err := attachProcs(); return err != nil },
		"git":   func() bool { _, err := execGit(t.TempDir(), "rev-parse", "--show-toplevel"); return err != nil },
	} {
		start := time.Now()
		if noAnswer := run(); !noAnswer || time.Since(start) > 10*time.Second {
			t.Errorf("a %s that hangs: no answer = %v after %v; want no answer, soon", name, noAnswer, time.Since(start).Round(time.Millisecond))
		}
	}

	home := sessionHome(t)
	writeSessionFile(t, home, me, workerRecord(me, "aaaa0001"))
	if got, ok := LiveSessions(); ok {
		t.Errorf("ps gave no answer: LiveSessions() = %+v, true; want false", got)
	}
}

// claude writes a process start in UTC. ps prints local time by default, so
// cav must ask for UTC, or no worker would match its record outside UTC.
func TestProcStartsAsksForUTC(t *testing.T) {
	me := os.Getpid()
	cmd := exec.Command("ps", "-o", "lstart=", "-p", fmt.Sprint(me))
	cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		t.Skip("cannot run ps here: " + err.Error())
	}
	want := strings.Join(strings.Fields(string(out)), " ")

	t.Setenv("TZ", "Asia/Tokyo") // cav runs on a machine that is not in UTC
	if got := procStarts([]int{me})[me]; got != want {
		t.Errorf("procStarts = %q, want the UTC start %q", got, want)
	}
}

func TestSameStart(t *testing.T) {
	for _, tc := range []struct {
		name          string
		now, recorded string
		want          bool
	}{
		{"the same start", "Thu Nov 26 10:00:00 2026", "Thu Nov 26 10:00:00 2026", true},
		{"a day that ps pads with a space", "Sun Nov 1 09:03:07 2026", "Sun Nov  1 09:03:07 2026", true},
		{"a later process with the pid", "Fri Nov 27 09:00:00 2026", "Thu Nov 26 10:00:00 2026", false},
		{"a record with no start time", "Fri Nov 27 09:00:00 2026", "", true},
	} {
		if got := sameStart(tc.now, tc.recorded); got != tc.want {
			t.Errorf("%s: sameStart = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The claude that parked a job is another process than cav. ps must be asked
// about both: cav's line is what tells a ps that works from one that failed.
func TestAttachTargetsAsksPsAboutCavAndTheParkedProcess(t *testing.T) {
	me, other := os.Getpid(), os.Getppid()
	var asked []int
	orig := procStarts
	procStarts = func(pids []int) map[int]string {
		asked = pids
		return map[int]string{me: startedNow, other: startedNow}
	}
	t.Cleanup(func() { procStarts = orig })
	home, _ := withAttachProcs(t, nil, procs("76300 claude attach 58f5b117"))
	writeSessionFile(t, home, other, fmt.Sprintf(`{"pid":%d,"procStart":%q,"parkedJobId":"abcd0001"}`, other, startedNow))

	if _, err := AttachTargets(); !errors.Is(err, ErrAgentsView) {
		t.Errorf("a parked job of a running claude: err = %v, want ErrAgentsView", err)
	}
	if len(asked) != 2 || asked[0] != me || asked[1] != other {
		t.Errorf("ps was asked about %v, want cav (%d) and the parked process (%d)", asked, me, other)
	}
}
