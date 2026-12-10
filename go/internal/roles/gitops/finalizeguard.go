package gitops

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
)

// The finalize guard: what the cleanup agent may and may not do to a
// repository, enforced in code after it has run.
//
// Live on 2026-11-08 (job 77, issue #265) the cleanup agent was told to
// remove "pipeline leftovers", read the repository's own `.codeaf/factory.yaml`
// as one, and deleted it in "chore: finalize repo for handoff". The pull
// request carried the deletion, the person pressed Merge, and the
// repository's factory configuration was gone from main.
//
// THE CLEANUP MAY ONLY REMOVE WHAT THE RUN ITSELF CREATED, AND MAY ONLY EDIT
// .gitignore. Every other path it deleted or changed is put back to what it
// was before the cleanup ran, and each one is reported. The prompt says the
// same thing, but a prompt is a request; this is the rule.

// gitOut runs git in dir and returns trimmed stdout and whether it exited 0.
// A package variable so a test can see the argv; the default runs git.
var gitOut = func(ctx context.Context, dir string, args ...string) (string, bool) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if gitaccess.From(ctx) != nil {
		cmd.Env = gitaccess.Environment(ctx, os.Environ())
	}
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err == nil
}

// finalizeScope is what the guard needs to know before the agent runs.
type finalizeScope struct {
	repo    string
	preHead string // HEAD before the cleanup ran
	base    string // the commit the run started from
	// created are the tracked paths that exist at preHead but not at base:
	// the only tracked files the cleanup may remove.
	created []string
}

// openFinalizeScope records the repository's state before the cleanup runs.
// ok is false when repo is not a git repository with a commit, in which case
// there is nothing to guard and the cleanup runs unguarded as before.
//
// base is the run's starting commit when the caller knows it. Without it the
// guard tries the merge base with the remote's default branch, and failing
// that uses preHead itself — which protects every tracked file, the safe
// reading when nothing says which files are the run's.
func openFinalizeScope(ctx context.Context, repo, base string) (finalizeScope, bool) {
	preHead, ok := gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", "HEAD")
	if !ok || preHead == "" {
		return finalizeScope{}, false
	}
	s := finalizeScope{repo: repo, preHead: preHead}
	if b := strings.TrimSpace(base); b != "" {
		if sha, ok := gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", b+"^{commit}"); ok && sha != "" {
			s.base = sha
		}
	}
	if s.base == "" {
		for _, ref := range []string{"origin/HEAD", "origin/main", "origin/master"} {
			if mb, ok := gitOut(ctx, repo, "merge-base", "HEAD", ref); ok && mb != "" {
				s.base = mb
				break
			}
		}
	}
	if s.base == "" {
		s.base = preHead
	}
	if s.base != preHead {
		if out, ok := gitOut(ctx, repo, "diff", "--name-only", "--no-renames", "--diff-filter=A", "-z", s.base, preHead); ok {
			s.created = splitZ(out)
		}
	}
	return s, true
}

// restore puts back every path the cleanup was not allowed to touch, commits
// the restoration, and returns the restored paths (sorted). A path the
// cleanup deleted is allowed only if the run created it; a path it modified is
// allowed only if it is a .gitignore paired with a legitimate artifact removal.
// When no tracked artifact created by the run was removed, the verified tree
// is frozen: any .gitignore patterns are migrated to .git/info/exclude and
// HEAD is reset back to preHead. Non-.gitignore additions (such as untracked
// scratch files staged by finalize, #162) are never allowed.
func (s finalizeScope) restore(ctx context.Context) []string {
	out, ok := gitOut(ctx, s.repo, "diff", "--name-status", "--no-renames", "-z", s.preHead, "--")
	if !ok {
		return nil
	}
	created := make(map[string]bool, len(s.created))
	for _, p := range s.created {
		created[p] = true
	}
	fields := splitZ(out)
	legitimateDeleted := 0
	for i := 0; i+1 < len(fields); i += 2 {
		status, p := fields[i], fields[i+1]
		if status[0] == 'D' && created[p] {
			legitimateDeleted++
		}
	}
	var (
		restore       []string
		checkoutPaths []string
		addedPaths    []string
	)
	for i := 0; i+1 < len(fields); i += 2 {
		status, p := fields[i], fields[i+1]
		switch status[0] {
		case 'D':
			if !created[p] {
				restore = append(restore, p)
				checkoutPaths = append(checkoutPaths, p)
			}
		case 'M', 'T':
			if path.Base(p) != ".gitignore" {
				restore = append(restore, p)
				checkoutPaths = append(checkoutPaths, p)
			} else if legitimateDeleted == 0 {
				migrateGitignoreToExclude(ctx, s.repo, s.preHead, p)
				restore = append(restore, p)
				checkoutPaths = append(checkoutPaths, p)
			}
		case 'A':
			if path.Base(p) != ".gitignore" {
				restore = append(restore, p)
				addedPaths = append(addedPaths, p)
			} else if legitimateDeleted == 0 {
				migrateGitignoreToExclude(ctx, s.repo, s.preHead, p)
				restore = append(restore, p)
				addedPaths = append(addedPaths, p)
			}
		}
	}
	if len(restore) == 0 {
		return nil
	}
	sort.Strings(restore)
	if legitimateDeleted == 0 {
		if _, ok := gitOut(ctx, s.repo, "reset", "--hard", s.preHead); !ok {
			return nil
		}
		for _, p := range addedPaths {
			_ = os.RemoveAll(filepath.Join(s.repo, filepath.FromSlash(p)))
		}
		return restore
	}
	if len(checkoutPaths) > 0 {
		args := append([]string{"checkout", s.preHead, "--"}, checkoutPaths...)
		if _, ok := gitOut(ctx, s.repo, args...); !ok {
			return nil
		}
	}
	if len(addedPaths) > 0 {
		args := append([]string{"rm", "-f", "-q", "--ignore-unmatch", "--"}, addedPaths...)
		if _, ok := gitOut(ctx, s.repo, args...); !ok {
			return nil
		}
	}
	if _, clean := gitOut(ctx, s.repo, "diff", "--cached", "--quiet"); !clean {
		msg := "chore: restore files the cleanup removed or changed\n\n" +
			"The repo cleanup may only remove files this run created. Restored:\n  " +
			strings.Join(restore, "\n  ")
		if _, ok := gitOut(ctx, s.repo, "commit", "--no-verify", "-q", "-m", msg); !ok {
			// No committer identity in this clone: commit as the pipeline.
			gitOut(ctx, s.repo, "-c", "user.name=SWE-AF", "-c", "user.email=swe-af@agentfield.ai",
				"commit", "--no-verify", "-q", "-m", msg)
		}
	}
	return restore
}

// migrateGitignoreToExclude copies any ignore patterns added to relPath since
// preHead into .git/info/exclude so local ignore hygiene is preserved without
// mutating tracked .gitignore content.
func migrateGitignoreToExclude(ctx context.Context, repo, preHead, relPath string) {
	curBytes, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(relPath)))
	if err != nil {
		return
	}
	prevOut, existed := gitOut(ctx, repo, "show", preHead+":"+relPath)
	prevLines := make(map[string]bool)
	if existed {
		for _, line := range strings.Split(prevOut, "\n") {
			prevLines[strings.TrimSpace(line)] = true
		}
	}
	var added []string
	for _, raw := range strings.Split(string(curBytes), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || prevLines[line] {
			continue
		}
		prevLines[line] = true
		added = append(added, line)
	}
	if len(added) == 0 {
		return
	}
	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	if gp, ok := gitOut(ctx, repo, "rev-parse", "--git-path", "info/exclude"); ok && gp != "" {
		if filepath.IsAbs(gp) {
			excludePath = gp
		} else {
			excludePath = filepath.Join(repo, gp)
		}
	}
	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return
	}
	existing, _ := os.ReadFile(excludePath)
	existingLines := make(map[string]bool)
	for _, raw := range strings.Split(string(existing), "\n") {
		existingLines[strings.TrimSpace(raw)] = true
	}
	var toAppend []string
	for _, line := range added {
		if !existingLines[line] {
			existingLines[line] = true
			toAppend = append(toAppend, line)
		}
	}
	if len(toAppend) == 0 {
		return
	}
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteByte('\n')
	}
	for _, line := range toAppend {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	_ = os.WriteFile(excludePath, []byte(b.String()), 0o644)
}

func splitZ(s string) []string {
	var out []string
	for _, f := range strings.Split(s, "\x00") {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}
