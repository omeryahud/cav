package claude

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withGit swaps execGit for a stub that dispatches on the joined args.
func withGit(t *testing.T, fn func(dir string, args []string) ([]byte, error)) {
	t.Helper()
	orig := execGit
	execGit = func(dir string, args ...string) ([]byte, error) { return fn(dir, args) }
	t.Cleanup(func() { execGit = orig })
}

func TestWorktreesParse(t *testing.T) {
	withGit(t, func(_ string, args []string) ([]byte, error) {
		if strings.Join(args, " ") == "worktree list --porcelain" {
			return []byte("worktree /r/cav\nHEAD abc\nbranch refs/heads/master\n\n" +
				"worktree /r/cav/.claude/worktrees/dp\nHEAD def\nbranch refs/heads/dp\n\n" +
				"worktree /r/cav/detached\nHEAD 999\ndetached\n"), nil
		}
		return nil, errors.New("unexpected")
	})
	wts, ok := Worktrees("/r/cav")
	if !ok {
		t.Fatal("Worktrees must report that git answered")
	}
	if len(wts) != 3 {
		t.Fatalf("got %d worktrees: %+v", len(wts), wts)
	}
	if wts[0] != (Worktree{Path: "/r/cav", Branch: "master"}) {
		t.Errorf("main = %+v", wts[0])
	}
	if wts[1] != (Worktree{Path: "/r/cav/.claude/worktrees/dp", Branch: "dp"}) {
		t.Errorf("linked = %+v", wts[1])
	}
	if wts[2].Branch != "" {
		t.Errorf("detached worktree should have no branch, got %q", wts[2].Branch)
	}
}

func TestMainRootReturnsFirstWorktree(t *testing.T) {
	withGit(t, func(_ string, args []string) ([]byte, error) {
		if strings.Join(args, " ") == "worktree list --porcelain" {
			// Called from inside the linked worktree, git still lists main first.
			return []byte("worktree /r/cav\nHEAD abc\nbranch refs/heads/master\n\n" +
				"worktree /r/cav/.claude/worktrees/dp\nHEAD def\nbranch refs/heads/dp\n"), nil
		}
		return nil, errors.New("unexpected")
	})
	if got := MainRoot("/r/cav/.claude/worktrees/dp"); got != "/r/cav" {
		t.Errorf("MainRoot from a linked worktree = %q, want the main checkout /r/cav", got)
	}
}

func TestRepoRoot(t *testing.T) {
	withGit(t, func(_ string, args []string) ([]byte, error) {
		if strings.Join(args, " ") == "rev-parse --show-toplevel" {
			return []byte("/r/cav\n"), nil
		}
		return nil, errors.New("not a repo")
	})
	if root, ok := RepoRoot("/r/cav/pkg"); !ok || root != "/r/cav" {
		t.Errorf("RepoRoot = %q %v", root, ok)
	}

	withGit(t, func(string, []string) ([]byte, error) { return nil, errors.New("fatal: not a git repository") })
	if _, ok := RepoRoot("/tmp/nope"); ok {
		t.Error("non-repo should report ok=false")
	}
}

func TestDefaultBranch(t *testing.T) {
	// origin/HEAD known -> that branch.
	withGit(t, func(_ string, args []string) ([]byte, error) {
		if strings.HasPrefix(strings.Join(args, " "), "symbolic-ref --short refs/remotes/origin/HEAD") {
			return []byte("origin/develop\n"), nil
		}
		return nil, errors.New("x")
	})
	if b, ok := DefaultBranch("/r"); !ok || b != "develop" {
		t.Errorf("origin/HEAD develop -> %q", b)
	}

	// No origin, main exists.
	withGit(t, func(_ string, args []string) ([]byte, error) {
		j := strings.Join(args, " ")
		if strings.Contains(j, "origin/HEAD") {
			return nil, errors.New("no origin")
		}
		if strings.Contains(j, "refs/heads/main") {
			return []byte(""), nil
		}
		return nil, errors.New("no such ref")
	})
	if b, ok := DefaultBranch("/r"); !ok || b != "main" {
		t.Errorf("main fallback -> %q", b)
	}

	// git gives no answer in time: no guess, and no second wait for it.
	asked := 0
	withGit(t, func(string, []string) ([]byte, error) { asked++; return nil, errToolCutOff })
	if b, ok := DefaultBranch("/r"); ok || asked != 1 {
		t.Errorf("git cut off: got %q, %v after %d git runs; want no answer after one run", b, ok, asked)
	}
	if wts, ok := Worktrees(t.TempDir()); ok || wts != nil {
		t.Errorf("git cut off: Worktrees = %v, %v; want no answer, which is not \"no worktrees\"", wts, ok)
	}

	// git fails in a repo that is there: no answer. In one that is gone: none.
	withGit(t, func(string, []string) ([]byte, error) { return nil, errors.New("exit status 128") })
	if _, ok := Worktrees(t.TempDir()); ok {
		t.Error("git failed in a directory that exists: that is no answer")
	}
	if wts, ok := Worktrees(filepath.Join(t.TempDir(), "gone")); !ok || wts != nil {
		t.Errorf("the repo is gone: Worktrees = %v, %v; want none, and that is an answer", wts, ok)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := Worktrees(filepath.Join(file, "sub")); ok {
		t.Error("a directory cav cannot look at is not a repo that is gone: that is no answer")
	}
}
