package gitops

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/Agent-Field/SWE-AF/go/internal/afx"
	"github.com/Agent-Field/SWE-AF/go/internal/config"
	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
	"github.com/Agent-Field/SWE-AF/go/internal/nochange"
	gitprompts "github.com/Agent-Field/SWE-AF/go/internal/prompts/gitops"
	"github.com/Agent-Field/SWE-AF/go/internal/schemas"
)

// ---------------------------------------------------------------------------
// run_repo_finalize
// ---------------------------------------------------------------------------

// repoFinalizeInput mirrors run_repo_finalize's signature
// (execution_agents.py:1409).
type repoFinalizeInput struct {
	RepoPath       string `json:"repo_path"`
	ArtifactsDir   string `json:"artifacts_dir"`
	Model          string `json:"model"`
	PermissionMode string `json:"permission_mode"`
	AIProvider     string `json:"ai_provider"`
	// BaseRef is the commit the run started from. The cleanup may remove only
	// tracked files that did not exist there (see finalizeguard.go).
	BaseRef string `json:"base_ref"`
	// Strict enables the finalize guard when threaded from build_issue even if
	// SWE_STRICT_BUILD is unset.
	Strict bool `json:"strict"`
}

// RunRepoFinalize cleans up the repository after verification — removes
// artifacts and fortifies .gitignore. Non-blocking: failure does not affect
// build success. Returns a RepoFinalizeResult dict.
func RunRepoFinalize(ctx context.Context, deps *Deps, input map[string]any) (any, error) {
	in, err := afx.Bind[repoFinalizeInput](input)
	if err != nil {
		return nil, err
	}

	deps.App.Note(ctx, "Repo finalize starting", "repo_finalize", "start")

	var (
		scope   finalizeScope
		guarded bool
	)
	if in.Strict || config.StrictBuildEnabled() {
		scope, guarded = openFinalizeScope(ctx, in.RepoPath, in.BaseRef)
	}
	taskPrompt := gitprompts.RepoFinalizeTaskPrompt(in.RepoPath, scope.created...)

	provider, err := resolveProvider(in.AIProvider)
	if err != nil {
		return nil, err
	}
	model, err := resolveModel(in.Model, "git", provider)
	if err != nil {
		return nil, err
	}
	opts := roleOptions(provider, model, gitprompts.RepoFinalizeSystemPrompt, in.RepoPath,
		[]string{"Bash", "Read", "Write", "Glob", "Grep"}, in.PermissionMode)

	val, ok, err := runRole[schemas.RepoFinalizeResult](ctx, deps, taskPrompt, opts, "repo_finalize", "Repo finalize agent failed")
	if err != nil {
		return nil, err
	}

	// The guard runs whatever the agent answered: a cleanup that deleted a
	// file and then failed to report is exactly the one to check.
	var restored []string
	if guarded {
		restored = scope.restore(ctx)
		if len(restored) > 0 {
			deps.App.Note(ctx, fmt.Sprintf(
				"Repo finalize removed or changed %d file(s) that existed before it ran; restored: %s",
				len(restored), strings.Join(restored, ", ")), "repo_finalize", "restored")
		}
	}

	if ok {
		res := *val
		applyRestored(&res, restored)
		deps.App.Note(ctx, fmt.Sprintf("Repo finalize complete: %d files removed, gitignore_updated=%s",
			len(res.FilesRemoved), pyBool(res.GitignoreUpdated)), "repo_finalize", "complete")
		return res, nil
	}

	res := schemas.RepoFinalizeResult{
		Success: false,
		Summary: "Repo finalize agent failed to produce a valid result.",
	}
	applyRestored(&res, restored)
	return res, nil
}

// applyRestored reports the guard's restorations on the result: the restored
// paths leave files_removed (they were not removed in the end), join
// files_restored, and are named in the summary.
func applyRestored(res *schemas.RepoFinalizeResult, restored []string) {
	if len(restored) == 0 {
		return
	}
	back := make(map[string]bool, len(restored))
	for _, p := range restored {
		back[p] = true
		if path.Base(p) == ".gitignore" {
			res.GitignoreUpdated = false
		}
	}
	kept := res.FilesRemoved[:0:0]
	for _, p := range res.FilesRemoved {
		if !back[strings.TrimSuffix(p, "/")] && !restoredUnder(p, restored) {
			kept = append(kept, p)
		}
	}
	res.FilesRemoved = kept
	res.FilesRestored = restored
	res.Summary = strings.TrimSpace(res.Summary + " Restored files that existed before the cleanup and are not its to remove: " +
		strings.Join(restored, ", ") + ".")
}

// restoredUnder reports whether a removed directory entry (".codeaf/") held
// any restored path.
func restoredUnder(removed string, restored []string) bool {
	dir := strings.TrimSuffix(removed, "/") + "/"
	for _, p := range restored {
		if strings.HasPrefix(p, dir) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// run_github_pr
// ---------------------------------------------------------------------------

// githubPRInput mirrors run_github_pr's signature (execution_agents.py:1467).
type githubPRInput struct {
	RepoPath          string           `json:"repo_path"`
	IntegrationBranch string           `json:"integration_branch"`
	BaseBranch        string           `json:"base_branch"`
	Goal              string           `json:"goal"`
	BuildSummary      string           `json:"build_summary"`
	CompletedIssues   []map[string]any `json:"completed_issues"`
	AccumulatedDebt   []map[string]any `json:"accumulated_debt"`
	ArtifactsDir      string           `json:"artifacts_dir"`
	Model             string           `json:"model"`
	PermissionMode    string           `json:"permission_mode"`
	AIProvider        string           `json:"ai_provider"`
	Strict            bool             `json:"strict"`
}

// RunGitHubPR pushes the integration branch and creates a PR (opened ready
// for review — the github_pr prompt forbids --draft) on GitHub.
// Returns a GitHubPRResult dict.
func RunGitHubPR(ctx context.Context, deps *Deps, input map[string]any) (any, error) {
	in, err := afx.Bind[githubPRInput](input)
	if err != nil {
		return nil, err
	}

	// A BRANCH THAT CHANGES NO FILE OPENS NO PULL REQUEST, whatever commits it
	// carries (issue #309: two empty commits opened the 0-file PR #315). Gated
	// on strict (SWE_STRICT_BUILD or build_issue) so a plain call behaves as on
	// main when the switch is unset.
	if in.Strict || config.StrictBuildEnabled() {
		if v := nochange.Check(ctx, in.RepoPath, in.IntegrationBranch, in.BaseBranch); v.Known && v.Empty {
			deps.App.Note(ctx, nochange.Note, "github_pr", "skipped", "no_changes")
			return schemas.GitHubPRResult{Success: false, ErrorMessage: nochange.Note}, nil
		}
	}

	if gitaccess.From(ctx) != nil {
		cmd := exec.CommandContext(ctx, "git", "push", "-u", "origin", in.IntegrationBranch)
		cmd.Dir = in.RepoPath
		cmd.Env = gitaccess.Environment(ctx, os.Environ())
		if out, err := cmd.CombinedOutput(); err != nil {
			return schemas.GitHubPRResult{ErrorMessage: gitaccess.Redact(ctx, string(out))}, nil
		}
		title := strings.TrimSpace(strings.SplitN(in.Goal, "\n", 2)[0])
		title = regexp.MustCompile(`^Resolve (GitHub issue #\d+|this GitHub issue): `).ReplaceAllString(title, "")
		if len(title) > 120 {
			title = title[:120]
		}
		if title == "" {
			title = "SWE-AF change"
		}
		body := strings.TrimSpace(in.BuildSummary)
		if closing := regexp.MustCompile(`Closes #\d+`).FindString(in.Goal); closing != "" && !strings.Contains(body, closing) {
			body += "\n\n" + closing
		}
		r := gitaccess.Command(ctx, "pr", "create", "--base", in.BaseBranch, "--head", in.IntegrationBranch, "--title", title, "--body", body)
		if r.ExitCode != 0 {
			return schemas.GitHubPRResult{ErrorMessage: r.Stderr}, nil
		}
		m := regexp.MustCompile(`/pull/(\d+)`).FindStringSubmatch(r.Stdout)
		n := 0
		if len(m) > 1 {
			n, _ = strconv.Atoi(m[1])
		}
		return schemas.GitHubPRResult{Success: true, PRURL: strings.TrimSpace(r.Stdout), PRNumber: n}, nil
	}

	deps.App.Note(ctx, fmt.Sprintf("GitHub PR: pushing %s and creating PR",
		in.IntegrationBranch), "github_pr", "start")

	taskPrompt := gitprompts.GitHubPRTaskPrompt(gitprompts.GitHubPROptions{
		RepoPath:          in.RepoPath,
		IntegrationBranch: in.IntegrationBranch,
		BaseBranch:        in.BaseBranch,
		Goal:              in.Goal,
		BuildSummary:      in.BuildSummary,
		CompletedIssues:   in.CompletedIssues,
		AccumulatedDebt:   in.AccumulatedDebt,
	})

	provider, err := resolveProvider(in.AIProvider)
	if err != nil {
		return nil, err
	}
	model, err := resolveModel(in.Model, "git", provider)
	if err != nil {
		return nil, err
	}
	opts := roleOptions(provider, model, gitprompts.GitHubPRSystemPrompt, in.RepoPath,
		[]string{"Bash", "Write"}, in.PermissionMode)

	val, ok, err := runRole[schemas.GitHubPRResult](ctx, deps, taskPrompt, opts, "github_pr", "GitHub PR agent failed")
	if err != nil {
		return nil, err
	}
	if ok {
		deps.App.Note(ctx, fmt.Sprintf("GitHub PR complete: %s", val.PRURL), "github_pr", "complete")
		return *val, nil
	}

	return schemas.GitHubPRResult{
		Success:      false,
		ErrorMessage: "GitHub PR agent failed to produce a valid result.",
	}, nil
}
