package issue

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

// runGit executes `git -C repoPath args...` and returns (stdout, detail,
// exitCode). detail is stderr when present, else stdout, else the exec error —
// mirroring git_ops._git's error-detail selection.
func runGit(ctx context.Context, repoPath string, args ...string) (string, string, int) {
	cmd := exec.Command("git", append([]string{"-C", repoPath}, args...)...)
	if gitaccess.From(ctx) != nil {
		cmd = exec.CommandContext(ctx, "git", append([]string{"-C", repoPath}, args...)...)
		cmd.Env = gitaccess.Environment(ctx, os.Environ())
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()

	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}

	out := strings.TrimSpace(stdout.String())
	detail := strings.TrimSpace(stderr.String())
	if detail == "" {
		detail = out
	}
	if detail == "" && err != nil {
		detail = err.Error()
	}
	return gitaccess.Redact(ctx, out), gitaccess.Redact(ctx, detail), code
}
