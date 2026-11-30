package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// slowTools puts a ps, a pgrep and a git in front of the real ones. Each runs
// script, which is to hang, and every tool gets a short time limit.
func slowTools(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"ps", "pgrep", "git"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	orig, origOpen := toolTimeout, leftOpen
	toolTimeout = time.Second // a new script can take a few hundred ms to start
	leftOpen = 200 * time.Millisecond
	t.Cleanup(func() { toolTimeout, leftOpen = orig, origOpen })
}

// A tool that is cut off gave no answer. One that fails gave one, and one
// that ends well gave all of it, also when a child keeps the output open.
func TestRunToolTellsACutOffFromAnAnswer(t *testing.T) {
	slowTools(t, "exec sleep 12")
	if _, err := runTool("", nil, "git"); !errors.Is(err, errToolCutOff) {
		t.Errorf("a tool that hangs: err = %v, want errToolCutOff", err)
	}
	slowTools(t, "exit 3")
	toolTimeout = 20 * time.Second // a script can take long to start on a loaded machine
	if _, err := runTool("", nil, "git"); err == nil || errors.Is(err, errToolCutOff) {
		t.Errorf("a tool that fails: err = %v, want its own error", err)
	}

	slowTools(t, "sleep 12 &\necho done")
	toolTimeout = 20 * time.Second // the answer must not wait for this
	start := time.Now()
	out, err := runTool("", nil, "git")
	if string(out) != "done\n" || err != nil || time.Since(start) > 10*time.Second {
		t.Errorf("a tool that ends well while a child keeps the output open: %q, %v after %v; want its answer, soon",
			out, err, time.Since(start).Round(time.Millisecond))
	}
}

// claude can leave a child that keeps the output open (a daemon it started).
// What claude printed is complete then: cav takes it and does not wait.
func TestAClaudeChildThatKeepsTheOutputOpenDoesNotHoldCav(t *testing.T) {
	orig := leftOpen
	leftOpen = 200 * time.Millisecond
	t.Cleanup(func() { leftOpen = orig })
	fake := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
sleep 12 &
case "$1" in
agents) echo '[]' ;;
stop) ;;
logs) echo screen ;;
*) echo 'backgrounded · abcd1234 · x' ;;
esac
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_BIN", fake)
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()

	if ss, err := List(ctx); err != nil || len(ss) != 0 {
		t.Errorf("List = %v, %v; want the empty listing", ss, err)
	}
	if err := Stop(ctx, "abcd1234"); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if id, err := Create(ctx, t.TempDir(), "x", "", "", ""); err != nil || id != "abcd1234" {
		t.Errorf("Create = %q, %v; want the job id", id, err)
	}
	if id, err := Fork(ctx, "sid", "", t.TempDir(), "x"); err != nil || id != "abcd1234" {
		t.Errorf("Fork = %q, %v; want the job id", id, err)
	}
	if out, err := Logs(ctx, "abcd1234"); err != nil || string(out) != "screen\n" {
		t.Errorf("Logs = %q, %v; want what claude printed", out, err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("five claude calls took %v: cav waited for the child", took.Round(time.Millisecond))
	}
}

// pgrep ends with 1 when no process matched. That is an answer: "none". Any
// other failure is no answer, or auto-stop would take "cannot tell" for "no attach".
func TestPgrepThatMatchesNothingIsAnAnswer(t *testing.T) {
	slowTools(t, "exit 1")
	toolTimeout = 20 * time.Second
	if procs, err := attachProcs(); err != nil || len(procs) != 0 {
		t.Errorf("pgrep matched nothing: attachProcs = %v, %v; want none and no error", procs, err)
	}
	if n, ok := OtherCavs(); !ok || n != 0 {
		t.Errorf("pgrep matched nothing: OtherCavs = %d, %v; want 0, true", n, ok)
	}

	slowTools(t, "exit 2")
	toolTimeout = 20 * time.Second
	if _, err := attachProcs(); err == nil {
		t.Error("pgrep failed: attachProcs must report an error")
	}
	if _, ok := OtherCavs(); ok {
		t.Error("pgrep failed: OtherCavs must give no answer")
	}
}

// One script opens a session, with a respawn first only when asked for one.
func TestOpenShellRespawnsOnlyWhenAsked(t *testing.T) {
	bare, env := OpenShell("abcd1234", "a name", false)
	first, _ := OpenShell("abcd1234", "a name", true)
	if strings.Contains(bare, "respawn") || !strings.Contains(first, `respawn "$CAV_JOB" && cav_attach "$CAV_JOB"`) {
		t.Errorf("OpenShell: a respawn in the bare script, or none in the other")
	}
	if !strings.HasSuffix(bare, `cav_attach "$CAV_JOB"`) || len(env) != 3 || env[1] != "CAV_JOB=abcd1234" || env[2] != "CAV_TITLE=a name" {
		t.Errorf("OpenShell: the bare script must end in the attach, with the job and the title in its env, got %q", env)
	}
	if cmd := ShellCmd(bare, env); len(cmd.Args) != 3 || cmd.Args[2] != bare || !slices.Contains(cmd.Env, "CAV_JOB=abcd1234") {
		t.Errorf("ShellCmd must run the script with sh and its env, got %q", cmd.Args[:2])
	}
}

func TestCountOthers(t *testing.T) {
	for _, tc := range []struct {
		pids string
		me   int
		want int
	}{
		{"12\n34\n56\n", 34, 2},
		{"34\n", 34, 0},
		{"", 34, 0},
		{"12\n56\n", 34, 2},
	} {
		if got := countOthers(tc.pids, tc.me); got != tc.want {
			t.Errorf("countOthers(%q, %d) = %d, want %d", tc.pids, tc.me, got, tc.want)
		}
	}
}

// The refresh loop waits for ps, pgrep and git. One that hangs must be cut
// off and count as "cannot tell", or the list never moves again.
func TestAToolThatHangsIsCutOff(t *testing.T) {
	me := os.Getpid()
	for kind, script := range map[string]string{
		"hangs":                      "exec sleep 12",
		"hangs in a child process":   "sleep 12\necho late", // the kill ends the script, not the sleep
		"prints a line, then hangs":  fmt.Sprintf("echo '%d Thu Nov 26 10:00:00 2026'\nexec sleep 12", me),
		"prints cav, then is killed": fmt.Sprintf("echo '%d Thu Nov 26 10:00:00 2026'\nkill -9 $$", me),
	} {
		slowTools(t, script)
		for name, run := range map[string]func() bool{
			"ps":         func() bool { return procStarts([]int{me}) == nil },
			"pgrep":      func() bool { _, err := attachProcs(); return err != nil },
			"other cavs": func() bool { _, ok := OtherCavs(); return !ok },
			"git":        func() bool { _, err := execGit(t.TempDir(), "rev-parse", "--show-toplevel"); return err != nil },
		} {
			start := time.Now()
			if noAnswer := run(); !noAnswer || time.Since(start) > 10*time.Second {
				t.Errorf("a %s that %s: no answer = %v after %v; want no answer, soon", name, kind, noAnswer, time.Since(start).Round(time.Millisecond))
			}
		}
	}

	home := sessionHome(t)
	writeSessionFile(t, home, me, workerRecord(me, "aaaa0001"))
	if got, ok := LiveSessions(); ok {
		t.Errorf("ps gave no answer: LiveSessions() = %+v, true; want false", got)
	}
}

// With the real pgrep the count is an answer, also when it is zero.
func TestOtherCavsCountsWithTheRealPgrep(t *testing.T) {
	if n, ok := OtherCavs(); !ok || n < 0 {
		t.Errorf("OtherCavs() = %d, %v; want an answer", n, ok)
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
