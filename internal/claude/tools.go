package claude

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// toolTimeout bounds one run of ps, pgrep or a git query: the refresh loop
// waits for them, so one that hangs must be cut off. Tests shorten it.
var toolTimeout = 5 * time.Second

// errToolCutOff means a tool did not answer in time. That is "cannot tell",
// never "nothing there".
var errToolCutOff = errors.New("no answer in time")

// leftOpen is how long cav waits for the output of a program that has ended
// or was killed: a child of it can keep the output open. Tests shorten it.
var leftOpen = time.Second

// ended drops the error of a program that ended well while a child of it
// kept the output open: what the program printed is complete.
func ended(err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

// runTool runs a helper program and returns what it printed. A program that
// outlasts toolTimeout is killed, and a child that keeps its output open is cut off.
func runTool(dir string, env []string, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.WaitDelay = dir, leftOpen
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.Output()
	switch {
	case errors.Is(err, exec.ErrWaitDelay):
		return out, nil
	case ctx.Err() != nil:
		return nil, errToolCutOff
	}
	return out, err
}

// nothingMatched reports whether pgrep ended with "no process matched".
func nothingMatched(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1
}

// OtherCavs counts the other cav processes of this user. Each open cav costs
// work, so the header warns about the ones left open. ok is false when pgrep failed.
func OtherCavs() (n int, ok bool) {
	out, err := runTool("", nil, "pgrep", "-x", "cav")
	if err != nil {
		return 0, nothingMatched(err)
	}
	return countOthers(string(out), os.Getpid()), true
}

// countOthers counts the pids pgrep printed, without cav's own.
func countOthers(pids string, me int) (n int) {
	for _, f := range strings.Fields(pids) {
		if pid, err := strconv.Atoi(f); err == nil && pid != me {
			n++
		}
	}
	return n
}
