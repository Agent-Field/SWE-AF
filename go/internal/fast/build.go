// Package fast is the speed-optimized single-pass build node (swe-fast). It is a
// 1:1 behavioural port of swe_af/fast/*: single-pass flat planning, strictly
// sequential single-coder execution, one verification pass (no fix cycles), and
// a thin set of delegating wrappers around the full-pipeline execution roles.
//
// The node exposes four first-class reasoners — build, fast_plan_tasks,
// fast_execute_tasks, fast_verify (see Handlers) — plus seven delegating
// wrapper names (see Wrappers) that the wiring task registers backed by the
// full-pipeline role handlers. Every inter-reasoner hop goes through the
// injected CallFn (a closure over agent.Call + envelope.UnwrapCallResult) so the
// control-plane DAG renders identically to Python's app.call graph.
package fast

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Agent-Field/SWE-AF/go/internal/config"
	"github.com/Agent-Field/SWE-AF/go/internal/critcheck"
	"github.com/Agent-Field/SWE-AF/go/internal/gitaccess"
	"github.com/Agent-Field/SWE-AF/go/internal/harnessx"
	"github.com/Agent-Field/SWE-AF/go/internal/nochange"
	"github.com/Agent-Field/SWE-AF/go/internal/projectcheck"
	"github.com/Agent-Field/SWE-AF/go/internal/schemas"
	"github.com/Agent-Field/SWE-AF/go/internal/workspace"
)

// ---------------------------------------------------------------------------
// Registration surface (consumed by T6.2)
// ---------------------------------------------------------------------------

// CallFn dispatches to a reasoner by target (e.g. "swe-fast.run_coder") with the
// same keyword args Python passes to app.call. The wiring task supplies a
// closure over agent.Call + envelope.UnwrapCallResult (so the returned map is
// already unwrapped); tests supply a scripted function. It is structurally
// identical to coding.CallFn, so a single closure satisfies both.
type CallFn func(ctx context.Context, target string, kwargs map[string]any) (map[string]any, error)

// Noter is the fire-and-forget observability channel. It matches the SDK's
// *agent.Agent.Note method (and coding.Noter), so the concrete agent satisfies
// it directly while tests supply a recorder. Every Python router.note(...) /
// app.note(...) maps to Note(ctx, message, tags...) with verbatim text+tags.
type Noter interface {
	Note(ctx context.Context, message string, tags ...string)
}

// Handler is the registration signature every fast reasoner exposes, matching
// the roles packages so T6.2 wires them uniformly.
type Handler func(ctx context.Context, deps *Deps, input map[string]any) (any, error)

// Handlers returns the name→handler map for the fast node's first-class
// reasoners, keyed by the EXACT Python reasoner names. T6.2 ranges over this to
// register each reasoner on the swe-fast node.
func Handlers() map[string]Handler {
	return map[string]Handler{
		"build":              Build,
		"fast_plan_tasks":    FastPlanTasks,
		"fast_execute_tasks": FastExecuteTasks,
		"fast_verify":        FastVerify,
	}
}

// defaultNodeID is the fast node's default identity when NODE_ID is unset. It
// is the same identity the Python fast node uses (module-level default
// os.getenv("NODE_ID", "swe-fast")), because the two are one node rather than
// siblings — whichever is serving, the trigger is swe-fast.<reasoner>.
const defaultNodeID = "swe-fast"

// ---------------------------------------------------------------------------
// Shared collaborators
// ---------------------------------------------------------------------------

// Deps carries the seams every fast reasoner needs. Harness drives the
// structured-output subprocess (fast_plan_tasks); Call is the app.call seam used
// by fast_execute_tasks, fast_verify and the build orchestrator; Note is the
// observability channel; NodeID is the target prefix (default "swe-fast")
// used when composing app.call targets — mirroring Python's f"{NODE_ID}.<reasoner>".
type Deps struct {
	Harness harnessx.HarnessCaller
	Call    CallFn
	Note    Noter
	NodeID  string
}

// nodeID returns the configured node id, defaulting to "swe-fast" when NodeID
// is unset.
func (d *Deps) nodeID() string {
	if d != nil && d.NodeID != "" {
		return d.NodeID
	}
	return defaultNodeID
}

// note is a nil-safe wrapper so call sites need no guard, mirroring the Python
// _note helper's tolerance of an unattached router.
func (d *Deps) note(ctx context.Context, msg string, tags ...string) {
	if d != nil && d.Note != nil {
		d.Note.Note(ctx, msg, tags...)
	}
}

// ---------------------------------------------------------------------------
// build orchestrator (ports fast/app.py::build)
// ---------------------------------------------------------------------------

type buildInput struct {
	Goal              string         `json:"goal"`
	RepoPath          string         `json:"repo_path"`
	RepoURL           string         `json:"repo_url"`
	ArtifactsDir      string         `json:"artifacts_dir"`
	AdditionalContext string         `json:"additional_context"`
	Config            map[string]any `json:"config"`
}

// UnmarshalJSON seeds the Python parameter defaults (artifacts_dir=".artifacts").
func (b *buildInput) UnmarshalJSON(data []byte) error {
	*b = buildInput{ArtifactsDir: ".artifacts"}
	type alias buildInput
	return json.Unmarshal(data, (*alias)(b))
}

// repoNameRe ports the regex in fast/app.py::_repo_name_from_url.
var repoNameRe = regexp.MustCompile(`/([^/]+?)(?:\.git)?$`)

// repoNameFromURL ports _repo_name_from_url: extract the repo name from a URL.
func repoNameFromURL(url string) string {
	m := repoNameRe.FindStringSubmatch(strings.TrimRight(url, "/"))
	if m != nil {
		return m[1]
	}
	return "repo"
}

// runtimeToProvider ports fast/app.py::_runtime_to_provider — the fast-specific
// runtime→ai_provider map (note: anything not claude_code/codex/aforge →
// "opencode").
func runtimeToProvider(runtime string) string {
	switch runtime {
	case "claude_code":
		return "claude"
	case "codex":
		return "codex"
	case "aforge":
		return "aforge"
	default:
		return "opencode"
	}
}

type gitResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// runProjectCheck is the seam tests replace; the default is the real check.
var runProjectCheck = projectcheck.Run

// reconcileCriteria is the seam tests replace; the default re-runs failed
// criteria and repairs or stops counting the malformed ones (package critcheck).
var reconcileCriteria = critcheck.ReconcileFrom

func runGit(ctx context.Context, dir string, args ...string) gitResult {
	cmd := exec.CommandContext(ctx, "git", args...)
	if gitaccess.From(ctx) != nil {
		cmd.Env = gitaccess.Environment(ctx, os.Environ())
	}
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
			if stderr.Len() == 0 {
				stderr.WriteString(err.Error())
			}
		}
	}
	return gitResult{stdout: stdout.String(), stderr: stderr.String(), exitCode: exitCode}
}

var credentialURLRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)([^/@\s]+)@`)

func redactCredentials(text, repoURL string) string {
	safeURL := credentialURLRe.ReplaceAllString(repoURL, `${1}***@`)
	if repoURL != "" {
		text = strings.ReplaceAll(text, repoURL, safeURL)
	}

	// Git normally repeats the full URL in diagnostics. Also redact a password
	// if a transport happens to report that component separately.
	if match := credentialURLRe.FindStringSubmatch(repoURL); len(match) == 3 {
		if _, password, ok := strings.Cut(match[2], ":"); ok && password != "" {
			text = strings.ReplaceAll(text, password, "***")
		}
	}
	return credentialURLRe.ReplaceAllString(text, `${1}***@`)
}

func normalizedRemote(remote string) string {
	return strings.TrimSuffix(strings.TrimRight(remote, "/"), ".git")
}

func cloneRepo(ctx context.Context, deps *Deps, repoURL, repoPath string, reclone bool) error {
	if err := os.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		return err
	}
	clone := runGit(ctx, "", "clone", repoURL, repoPath)
	if clone.exitCode == 0 {
		return nil
	}

	errMsg := redactCredentials(strings.TrimSpace(clone.stderr), repoURL)
	if reclone {
		return fmt.Errorf("git re-clone failed: %s", errMsg)
	}
	deps.note(ctx, fmt.Sprintf("Clone failed (exit %d): %s", clone.exitCode, errMsg),
		"fast_build", "clone", "error")
	return fmt.Errorf("git clone failed (exit %d): %s", clone.exitCode, errMsg)
}

// prepareRepo clones a remote repository before git_init, resets an existing
// clone to a clean remote baseline, or creates a local-only workspace.
func prepareRepo(
	ctx context.Context,
	deps *Deps,
	repoURL, repoPath, defaultBranch string,
	pathWasDerived bool,
) error {
	gitDir := filepath.Join(repoPath, ".git")
	switch {
	case repoURL != "" && !pathExists(gitDir):
		// Leftovers the node itself made — a workspace from a build that died
		// before git init, or from before this node cloned at all — would make
		// `git clone` refuse a non-empty destination. Derived paths are ours to
		// clear; a path the caller chose is not (the clone then fails loudly).
		if pathWasDerived && isNonEmptyDir(repoPath) {
			deps.note(ctx, fmt.Sprintf(
				"Clearing stale workspace at %s (no git repo) before cloning", repoPath),
				"fast_build", "clone", "reclone")
			_ = os.RemoveAll(repoPath)
		}
		deps.note(ctx, fmt.Sprintf("Cloning %s → %s", redactCredentials(repoURL, repoURL), repoPath),
			"fast_build", "clone")
		return cloneRepo(ctx, deps, repoURL, repoPath, false)
	case repoURL != "" && pathExists(gitDir):
		// A caller-supplied checkout may deliberately be a fork, have local-only
		// branches, or contain untracked work. Repository preparation must not
		// mutate it; the build pipeline receives it exactly as supplied.
		if !pathWasDerived {
			return nil
		}

		origin := runGit(ctx, repoPath, "remote", "get-url", "origin")
		sameRemote := origin.exitCode == 0 &&
			normalizedRemote(strings.TrimSpace(origin.stdout)) == normalizedRemote(repoURL)
		if !sameRemote {
			// Derived paths are keyed on the repo name alone, so two repos with
			// the same name (different orgs) land here. Never build on the other
			// repo's clone — it would edit and open a PR against the wrong one.
			deps.note(ctx, fmt.Sprintf(
				"Workspace at %s is a clone of a different remote — re-cloning", repoPath),
				"fast_build", "clone", "reclone")
			_ = os.RemoveAll(repoPath)
			return cloneRepo(ctx, deps, repoURL, repoPath, true)
		}

		deps.note(ctx, fmt.Sprintf("Repo already exists at %s — resetting to origin/%s",
			repoPath, defaultBranch), "fast_build", "clone", "reset")

		worktreesDir := filepath.Join(repoPath, ".worktrees")
		if isDir(worktreesDir) {
			_ = os.RemoveAll(worktreesDir)
		}
		runGit(ctx, repoPath, "worktree", "prune")

		if fetch := runGit(ctx, repoPath, "fetch", "origin"); fetch.exitCode != 0 {
			deps.note(ctx, fmt.Sprintf("git fetch failed: %s",
				redactCredentials(strings.TrimSpace(fetch.stderr), repoURL)),
				"fast_build", "clone", "error")
		}

		runGit(ctx, repoPath, "checkout", "-f", defaultBranch)
		reset := runGit(ctx, repoPath, "reset", "--hard", "origin/"+defaultBranch)
		if reset.exitCode != 0 {
			deps.note(ctx, fmt.Sprintf("Reset to origin/%s failed — re-cloning", defaultBranch),
				"fast_build", "clone", "reclone")
			_ = os.RemoveAll(repoPath)
			return cloneRepo(ctx, deps, repoURL, repoPath, true)
		}
	default:
		if err := os.MkdirAll(repoPath, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isNonEmptyDir(path string) bool {
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) > 0
}

// Build ports fast/app.py::build — the speed-optimized end-to-end pipeline:
// git_init → fast_plan_tasks → fast_execute_tasks → fast_verify → repo_finalize
// → github_pr, every stage invoked via CallFn (app.call parity).
func Build(ctx context.Context, deps *Deps, input map[string]any) (any, error) {
	in, err := bind[buildInput](input)
	if err != nil {
		return nil, err
	}

	cfg, err := config.LoadFastBuildConfig(in.Config)
	if err != nil {
		return nil, err
	}

	// Allow repo_url from direct parameter (overrides config).
	effectiveRepoURL := in.RepoURL
	if effectiveRepoURL == "" {
		effectiveRepoURL = cfg.RepoURL
	}

	repoPath := in.RepoPath
	pathWasDerived := repoPath == ""
	// Auto-derive repo_path from repo_url when not specified.
	if effectiveRepoURL != "" && repoPath == "" {
		repoPath = filepath.Join(workspace.Root(), repoNameFromURL(effectiveRepoURL))
	}
	if repoPath == "" {
		return nil, errors.New("Either repo_path or repo_url must be provided")
	}

	defaultBranch := cfg.GithubPRBase
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	if err := prepareRepo(ctx, deps, effectiveRepoURL, repoPath, defaultBranch, pathWasDerived); err != nil {
		return nil, err
	}

	// The commit the work starts from: the project build check compares the
	// finished work against it (see package projectcheck).
	baseSHA := strings.TrimSpace(runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", "HEAD").stdout)

	resolved, err := config.FastResolveModels(cfg)
	if err != nil {
		return nil, err
	}
	aiProvider := runtimeToProvider(cfg.Runtime)
	absRepo, err := filepath.Abs(repoPath)
	if err != nil {
		return nil, err
	}
	absArtifactsDir := filepath.Join(absRepo, in.ArtifactsDir)

	node := deps.nodeID()

	// ── 1. GIT INIT (1 attempt, non-fatal) ──────────────────────────────────
	deps.note(ctx, "Fast build: git init", "fast_build", "git_init")
	var gitConfig map[string]any
	rawGit, gitErr := deps.Call(ctx, node+".run_git_init", map[string]any{
		"repo_path":       repoPath,
		"goal":            in.Goal,
		"artifacts_dir":   absArtifactsDir,
		"model":           resolved["git_model"],
		"permission_mode": cfg.PermissionMode,
		"ai_provider":     aiProvider,
		"build_id":        "",
	})
	if gitErr != nil {
		deps.note(ctx, fmt.Sprintf("Git init exception (non-fatal): %s", gitErr),
			"fast_build", "git_init", "error")
	} else {
		gitInit := rawGit
		if mapBool(gitInit, "success") {
			gitConfig = map[string]any{
				"integration_branch":    gitInit["integration_branch"],
				"original_branch":       gitInit["original_branch"],
				"initial_commit_sha":    gitInit["initial_commit_sha"],
				"mode":                  gitInit["mode"],
				"remote_url":            getString(gitInit, "remote_url", ""),
				"remote_default_branch": getString(gitInit, "remote_default_branch", ""),
			}
			deps.note(ctx, fmt.Sprintf("Git init: mode=%v, branch=%v",
				gitInit["mode"], gitInit["integration_branch"]),
				"fast_build", "git_init", "complete")
		} else {
			deps.note(ctx, fmt.Sprintf("Git init failed (non-fatal): %s",
				getString(gitInit, "error_message", "unknown")),
				"fast_build", "git_init", "error")
		}
	}

	// ── 2. PLAN + EXECUTE (wrapped in build_timeout) ────────────────────────
	deps.note(ctx, fmt.Sprintf("Fast build: plan + execute (timeout=%ds)", cfg.BuildTimeoutSeconds),
		"fast_build", "plan_execute")

	planAndExecute := func(pctx context.Context) (map[string]any, map[string]any, error) {
		// 2a. PLAN
		planResult, err := deps.Call(pctx, node+".fast_plan_tasks", map[string]any{
			"goal":               in.Goal,
			"repo_path":          repoPath,
			"max_tasks":          cfg.MaxTasks,
			"pm_model":           resolved["pm_model"],
			"permission_mode":    cfg.PermissionMode,
			"ai_provider":        aiProvider,
			"additional_context": in.AdditionalContext,
			"artifacts_dir":      absArtifactsDir,
		})
		if err != nil {
			return nil, nil, err
		}
		// Respell the criteria forms their tool is known to refuse (#291).
		for _, rw := range critcheck.FixPlan(planResult) {
			deps.note(ctx, fmt.Sprintf("Acceptance check respelled before work: %q became %q", rw.From, rw.To),
				"fast_build", "plan", "criterion_check", "respelled")
		}
		tasks := planResult["tasks"]
		if tasks == nil {
			tasks = []any{}
		}
		deps.note(ctx, fmt.Sprintf("Plan complete: %d tasks", listLen(tasks)),
			"fast_build", "plan", "complete")

		// 2b. EXECUTE
		executionResult, err := deps.Call(pctx, node+".fast_execute_tasks", map[string]any{
			"tasks":                tasks,
			"repo_path":            repoPath,
			"coder_model":          resolved["coder_model"],
			"permission_mode":      cfg.PermissionMode,
			"ai_provider":          aiProvider,
			"task_timeout_seconds": cfg.TaskTimeoutSeconds,
			"artifacts_dir":        absArtifactsDir,
			"agent_max_turns":      cfg.AgentMaxTurns,
		})
		if err != nil {
			return nil, nil, err
		}
		return planResult, executionResult, nil
	}

	planResult, executionResult, timedOut, err := runWithBuildTimeout(
		ctx, planAndExecute, time.Duration(cfg.BuildTimeoutSeconds)*time.Second)
	if err != nil {
		return nil, err
	}
	if timedOut {
		deps.note(ctx, fmt.Sprintf("Build timed out after %ds", cfg.BuildTimeoutSeconds),
			"fast_build", "timeout")
		return &schemas.FastBuildResult{
			PlanResult: map[string]any{},
			ExecutionResult: map[string]any{
				"timed_out":       true,
				"task_results":    []any{},
				"completed_count": 0,
				"failed_count":    0,
			},
			Success: false,
			Summary: fmt.Sprintf("Build timed out after %ds", cfg.BuildTimeoutSeconds),
		}, nil
	}

	// ── 3. VERIFY (one pass, no fix cycles) ─────────────────────────────────
	deps.note(ctx, "Fast build: verify", "fast_build", "verify")
	prdDict, ok := planResult["prd"].(map[string]any)
	if !ok || len(prdDict) == 0 {
		prdDict = map[string]any{
			"validated_description": in.Goal,
			"acceptance_criteria":   []any{},
			"must_have":             []any{},
			"nice_to_have":          []any{},
			"out_of_scope":          []any{},
		}
	}
	taskResults := executionResult["task_results"]
	if taskResults == nil {
		taskResults = []any{}
	}
	var verification map[string]any
	rawVerify, verifyErr := deps.Call(ctx, node+".fast_verify", map[string]any{
		"prd":             prdDict,
		"repo_path":       repoPath,
		"task_results":    taskResults,
		"verifier_model":  resolved["verifier_model"],
		"permission_mode": cfg.PermissionMode,
		"ai_provider":     aiProvider,
		"artifacts_dir":   absArtifactsDir,
	})
	if verifyErr != nil {
		deps.note(ctx, fmt.Sprintf("Verify failed (non-fatal): %s", verifyErr),
			"fast_build", "verify", "error")
		verification = map[string]any{
			"passed":  false,
			"summary": fmt.Sprintf("Verification failed: %s", verifyErr),
		}
	} else {
		verification = rawVerify
	}
	// A check the tool refused to run is repaired or not counted (issue #291);
	// this runs before the project check, which it can never lift.
	if !mapBool(verification, "passed") {
		for _, f := range reconcileCriteria(ctx, repoPath, baseSHA, verification) {
			tag := "not_counted"
			if f.Action != critcheck.NotCounted {
				tag = "repaired"
			}
			deps.note(ctx, f.Note(), "fast_build", "verify", "criterion_check", tag)
		}
	}
	// A RED BUILD FAILS THE RUN WHATEVER THE VERIFIER SAID: the project's own
	// build and test commands run here, in code, outside the plan, when
	// SWE_STRICT_BUILD is enabled.
	strict := config.StrictBuildEnabled()
	if strict {
		if check := runProjectCheck(ctx, repoPath, baseSHA); check.Ran && !check.Passed {
			deps.note(ctx, fmt.Sprintf("Project build check failed: `%s` exited %d",
				check.FailedCommand, check.ExitCode), "fast_build", "verify", "project_check", "failed")
			check.Fold(verification, "")
		}
	}
	success := mapBool(verification, "passed")

	// ── 4. REPO FINALIZE (non-fatal) ────────────────────────────────────────
	deps.note(ctx, "Fast build: finalize", "fast_build", "finalize")
	finalizeInput := map[string]any{
		"repo_path":       repoPath,
		"artifacts_dir":   absArtifactsDir,
		"model":           resolved["git_model"],
		"permission_mode": cfg.PermissionMode,
		"ai_provider":     aiProvider,
		"base_ref":        baseSHA,
	}
	if strict {
		finalizeInput["strict"] = true
	}
	if _, finErr := deps.Call(ctx, node+".run_repo_finalize", finalizeInput); finErr != nil {
		deps.note(ctx, fmt.Sprintf("Finalize failed (non-fatal): %s", finErr),
			"fast_build", "finalize", "error")
	}

	// ── 5. GITHUB PR (if enabled and remote present) ────────────────────────
	prURL := ""
	remoteURL := ""
	if gitConfig != nil {
		remoteURL = getString(gitConfig, "remote_url", "")
	}
	if remoteURL != "" && cfg.EnableGithubPR {
		deps.note(ctx, "Fast build: GitHub PR", "fast_build", "github_pr")
		baseBranch := cfg.GithubPRBase
		if baseBranch == "" && gitConfig != nil {
			baseBranch = getString(gitConfig, "remote_default_branch", "")
		}
		if baseBranch == "" {
			baseBranch = "main"
		}
		completedCount := intOf(executionResult["completed_count"])
		totalCount := listLen(executionResult["task_results"])
		buildSummary := fmt.Sprintf("%s: %d/%d tasks completed, verification: %s",
			partialOrSuccess(success), completedCount, totalCount, getString(verification, "summary", ""))

		completedIssues := completedIssuesFromResults(taskResults)
		// A NOTHING-TO-CHANGE RUN OPENS NO PULL REQUEST (issue #309): when
		// SWE_STRICT_BUILD is enabled, the branch is compared with the base by
		// its tree, not its commits.
		integrationBranch, _ := gitConfig["integration_branch"].(string)
		var rawPR map[string]any
		var prErr error
		var nc nochange.Verdict
		if strict {
			nc = nochange.Check(ctx, repoPath, integrationBranch, baseBranch, baseSHA)
		}
		if strict && nc.Known && nc.Empty {
			deps.note(ctx, nochange.Note, "fast_build", "github_pr", "skipped", "no_changes")
		} else {
			prInput := map[string]any{
				"repo_path":          repoPath,
				"integration_branch": gitConfig["integration_branch"],
				"base_branch":        baseBranch,
				"goal":               in.Goal,
				"build_summary":      buildSummary,
				"completed_issues":   completedIssues,
				"accumulated_debt":   []any{},
				"artifacts_dir":      absArtifactsDir,
				"model":              resolved["git_model"],
				"permission_mode":    cfg.PermissionMode,
				"ai_provider":        aiProvider,
			}
			if strict {
				prInput["strict"] = true
			}
			rawPR, prErr = deps.Call(ctx, node+".run_github_pr", prInput)
		}
		if prErr != nil {
			deps.note(ctx, fmt.Sprintf("PR creation failed (non-fatal): %s", prErr),
				"fast_build", "github_pr", "error")
		} else {
			prURL = getString(rawPR, "pr_url", "")
			if prURL != "" {
				deps.note(ctx, fmt.Sprintf("Draft PR: %s", prURL),
					"fast_build", "github_pr", "complete")
			}
		}
	}

	completedCount := intOf(executionResult["completed_count"])
	totalCount := listLen(executionResult["task_results"])
	summary := fmt.Sprintf("%s: %d/%d tasks completed",
		partialOrSuccess(success), completedCount, totalCount)
	if len(verification) > 0 {
		summary += fmt.Sprintf(", verification: %s", getString(verification, "summary", ""))
	}

	return &schemas.FastBuildResult{
		PlanResult:      planResult,
		ExecutionResult: executionResult,
		Verification:    verification,
		Success:         success,
		Summary:         summary,
		PRURL:           prURL,
	}, nil
}

// runWithBuildTimeout runs fn under a deadline context, mirroring the Python
// asyncio.wait_for around _plan_and_execute. It returns (plan, exec, timedOut,
// err): timedOut is true only when the build deadline (not parent cancellation)
// fired; a non-timeout error from planning/execution propagates via err (as
// Python's non-TimeoutError exceptions propagate past the except clause).
func runWithBuildTimeout(
	ctx context.Context,
	fn func(context.Context) (map[string]any, map[string]any, error),
	timeout time.Duration,
) (plan, exec map[string]any, timedOut bool, err error) {
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type res struct {
		plan, exec map[string]any
		err        error
	}
	ch := make(chan res, 1)
	go func() {
		p, e, err := fn(bctx)
		ch <- res{p, e, err}
	}()

	select {
	case <-bctx.Done():
		if ctx.Err() != nil {
			return nil, nil, false, ctx.Err() // parent cancelled → propagate
		}
		return nil, nil, true, nil // build-level timeout
	case r := <-ch:
		if r.err != nil {
			return nil, nil, false, r.err
		}
		return r.plan, r.exec, false, nil
	}
}

// partialOrSuccess mirrors Python's f"{'Success' if success else 'Partial'}".
func partialOrSuccess(success bool) string {
	if success {
		return "Success"
	}
	return "Partial"
}

// completedIssuesFromResults ports the list comprehension building the PR's
// completed_issues from the execution task_results (only outcome=="completed").
func completedIssuesFromResults(taskResults any) []map[string]any {
	out := []map[string]any{}
	items, ok := taskResults.([]any)
	if !ok {
		return out
	}
	for _, it := range items {
		r, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if getString(r, "outcome", "") == "completed" {
			out = append(out, map[string]any{
				"issue_name":     getString(r, "task_name", ""),
				"result_summary": getString(r, "summary", ""),
			})
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Shared helpers (used across the fast package's reasoners)
// ---------------------------------------------------------------------------

// bind decodes an untyped reasoner input map into a typed value T, round-tripping
// through JSON so T's UnmarshalJSON runs and seeds the Python parameter defaults
// for absent keys (same mechanism as afx.Bind).
func bind[T any](input map[string]any) (T, error) {
	var out T
	b, err := json.Marshal(input)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	return out, nil
}

// mapBool mirrors dict.get(key, False) for a bool-valued key.
func mapBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if v, ok := m[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// getString mirrors dict.get(key, default) for a string-valued key.
func getString(m map[string]any, key, def string) string {
	if m == nil {
		return def
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return def
}

// intOf coerces a JSON number (int or float64) to int; anything else → 0.
// Mirrors Python's dict.get(key, 0) where the value is an integer count.
func intOf(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// listLen mirrors len(x) for a JSON list held as []any (or a typed slice); a
// non-list (or nil) yields 0, matching len([]).
func listLen(v any) int {
	switch s := v.(type) {
	case []any:
		return len(s)
	case []map[string]any:
		return len(s)
	case []string:
		return len(s)
	}
	return 0
}

// stringSlice coerces a JSON list value into []string, always returning a
// non-nil slice so it marshals to [] (not null), matching Pydantic's list[str]
// default of []. Non-string elements are skipped.
func stringSlice(v any) []string {
	out := []string{}
	switch s := v.(type) {
	case []string:
		return append(out, s...)
	case []any:
		for _, e := range s {
			if str, ok := e.(string); ok {
				out = append(out, str)
			}
		}
	}
	return out
}

// pyRepr renders a string the way Python's repr() does for the common case:
// wrapped in single quotes with backslash and single-quote escaped. Used to keep
// note strings that interpolate {value!r} byte-identical to Python.
func pyRepr(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}
