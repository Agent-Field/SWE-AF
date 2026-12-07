"""AgentField app for the SWE planning and execution pipeline.

Exposes:
  - ``build``: end-to-end plan → execute → verify (single entry point)
  - ``plan``: orchestrates product_manager → architect ↔ tech_lead → sprint_planner
  - ``execute``: runs a planned DAG with self-healing replanning
"""

from __future__ import annotations

import asyncio
import os
import subprocess
import uuid
from pathlib import Path

from dotenv import load_dotenv

load_dotenv()  # surface HAX_API_KEY (and friends) before Agent() is constructed

from swe_af.issue import issue_router
from swe_af.reasoners import router
from swe_af.reasoners.pipeline import _assign_sequence_numbers, _compute_levels, _validate_file_conflicts
from swe_af.reasoners.schemas import PlanResult, ReviewResult
from swe_af.surface import TAG_ENTRYPOINT

from agentfield import Agent

try:
    # Added in a later agentfield SDK release. When present, raising it makes a
    # reasoner report `failed` to the control plane while preserving its
    # structured result. The fallback keeps SWE-AF importable against older SDKs
    # — raising the shim still flips the execution to `failed` via the SDK's
    # generic exception path (the result just isn't carried onto the record).
    from agentfield import ReasonerFailed  # type: ignore
except ImportError:  # pragma: no cover - exercised only on older agentfield SDKs
    class ReasonerFailed(Exception):  # type: ignore[no-redef]
        def __init__(self, message: str, *, result=None, error_details=None) -> None:
            super().__init__(message)
            self.result = result
            self.error_details = error_details
from swe_af.execution.concurrency import (
    DEFAULT_MAX_CONCURRENT_ISSUE_WRITERS,
    gather_bounded,
)
from swe_af.execution.envelope import _ENVELOPE_KEYS, unwrap_call_result as _unwrap
from swe_af.execution import ci_gate as _ci
from swe_af.execution.fatal_error import FatalHarnessError
from swe_af.runtime.async_config import SweAsyncConfig

try:
    from agentfield.exceptions import ExecutionCancelledError
except ImportError:  # pragma: no cover - older agentfield SDK
    class ExecutionCancelledError(Exception):  # type: ignore[no-redef]
        pass

# asyncio.CancelledError derives from BaseException, so the degradation
# handlers' ``except Exception`` clauses already let task cancellation escape.
from swe_af.execution.schemas import (
    BuildConfig,
    BuildResult,
    CIWatchResult,
    RepoPRResult,
    WorkspaceManifest,
    WorkspaceRepo,
    _default_planning_model,
    _default_runtime,
    _derive_repo_name as _repo_name_from_url,
    _workspace_root,
)

NODE_ID = os.getenv("NODE_ID", "swe-planner")

app = Agent(
    node_id=NODE_ID,
    version="1.0.0",
    description="Autonomous SWE planning pipeline",
    agentfield_server=os.getenv("AGENTFIELD_SERVER", "http://localhost:8080"),
    api_key=os.getenv("AGENTFIELD_API_KEY"),
    # ``plan`` and ``execute`` each run a whole phase inside one reasoner
    # call; see swe_af/runtime/async_config.py for why the SDK's 2h default
    # is too short for that shape.
    async_config=SweAsyncConfig.from_environment(),
)

app.include_router(router)
app.include_router(issue_router)


# ---------------------------------------------------------------------------
# Auto-inject scoped credentials into every router.harness call.
#
# The environment scout negotiates credentials with the user (via Hax) and
# stashes them in process-local memory keyed by the build's run_id. Without
# this wrapper, downstream reasoners would each have to explicitly call
# ``env=harness_env_for(router)`` at every harness call site (25+ places).
# Patching the Agent's bound ``harness`` method once means every reasoner
# — existing and future — automatically gets the negotiated credentials
# merged into the subprocess env, with zero per-call-site changes.
#
# Precedence: scoped credentials win over the inherited process env so a
# fresh scout token overrides any stale value carried by os.environ.
# Callers MAY still pass an explicit ``env=`` dict; we treat it as the
# base, then merge scoped creds on top.
# ---------------------------------------------------------------------------
_original_harness = app.harness


async def _harness_with_scoped_credentials(*args, env=None, **kwargs):
    from swe_af.hitl import inject_credentials_into_env  # noqa: PLC0415

    ctx = getattr(app, "ctx", None)
    run_id = (
        (getattr(ctx, "run_id", None) or getattr(ctx, "root_workflow_id", None))
        if ctx
        else None
    ) or ""
    base_env = dict(os.environ) if env is None else dict(env)
    merged_env = inject_credentials_into_env(base_env, run_id)
    return await _original_harness(*args, env=merged_env, **kwargs)


app.harness = _harness_with_scoped_credentials


def _architecture_artifact_path(repo_path: str, artifacts_dir: str) -> str:
    """Return the single architecture artifact path used by all plan stages."""
    return os.path.join(
        os.path.abspath(repo_path), artifacts_dir, "plan", "architecture.md"
    )


def _note_architecture_revision_degradation(message: str) -> None:
    """Emit a best-effort revision note without affecting degradation."""
    try:
        app.note(message, tags=["pipeline", "revision", "degraded"])
    except Exception:
        pass


def _snapshot_architecture_before_revision(
    architecture_path: str,
) -> tuple[bool, bytes] | None:
    """Best-effort snapshot of architecture.md immediately before a revision."""
    try:
        with open(architecture_path, "rb") as architecture_file:
            return True, architecture_file.read()
    except FileNotFoundError:
        return False, b""
    except Exception as exc:
        _note_architecture_revision_degradation(
            "Could not snapshot plan/architecture.md before revision: "
            f"{str(exc)[:500]}"
        )
        return None


def _restore_architecture_after_failed_revision(
    architecture_path: str,
    snapshot: tuple[bool, bytes] | None,
) -> None:
    """Best-effort restore of architecture.md after a non-fatal revision error."""
    if snapshot is None:
        return

    existed, previous_bytes = snapshot
    try:
        restored = False
        if existed:
            try:
                with open(architecture_path, "rb") as architecture_file:
                    current_bytes = architecture_file.read()
            except FileNotFoundError:
                current_bytes = None
            if current_bytes != previous_bytes:
                with open(architecture_path, "wb") as architecture_file:
                    architecture_file.write(previous_bytes)
                restored = True
        else:
            try:
                os.remove(architecture_path)
                restored = True
            except FileNotFoundError:
                pass

        if restored:
            _note_architecture_revision_degradation(
                "Restored plan/architecture.md to the last completed revision"
            )
    except Exception as exc:
        _note_architecture_revision_degradation(
            "Could not restore plan/architecture.md after failed revision: "
            f"{str(exc)[:500]}"
        )


async def _clone_repos(
    cfg: BuildConfig,
    artifacts_dir: str,
) -> WorkspaceManifest:
    """Clone all repos from cfg.repos concurrently. Returns a WorkspaceManifest.

    Parameters:
        cfg: BuildConfig with .repos list populated. len(cfg.repos) >= 1.
        artifacts_dir: Absolute path used to derive workspace_root as its parent.

    Returns:
        WorkspaceManifest with one WorkspaceRepo per RepoSpec.
        All WorkspaceRepo.git_init_result fields are None at this stage
        (populated later by _init_all_repos in dag_executor.py).

    Raises:
        RuntimeError: If any git clone subprocess fails. Partially-cloned
            directories are removed (shutil.rmtree) before raising, so no
            orphaned workspace directories remain.

    Concurrency model:
        asyncio.gather([asyncio.to_thread(blocking_clone), ...]) for all N repos.
        Branch resolution also runs concurrently via asyncio.to_thread.
    """
    import shutil

    workspace_root = os.path.join(os.path.dirname(artifacts_dir), "workspace")
    os.makedirs(workspace_root, exist_ok=True)

    cloned_paths: list[str] = []

    async def _clone_single(spec: WorkspaceRepo) -> tuple[str, str]:  # type: ignore[type-arg]
        """Clone or resolve one repo. Returns (repo_name, absolute_path)."""
        name = (
            spec.mount_point
            or (_repo_name_from_url(spec.repo_url) if spec.repo_url
                else os.path.basename(spec.repo_path.rstrip("/")))
        )
        dest = os.path.join(workspace_root, name)

        # If repo_path given, use it directly — no clone needed
        if spec.repo_path:
            return name, spec.repo_path

        git_dir = os.path.join(dest, ".git")
        if spec.repo_url and not os.path.exists(git_dir):
            # Parent-only (workspace_root already exists): git clone creates the
            # leaf. Pre-creating it makes git refuse it as "already exists and is
            # not an empty directory" on Windows (issue #107).
            os.makedirs(os.path.dirname(dest) or ".", exist_ok=True)
            cmd = ["git", "clone", spec.repo_url, dest]
            if spec.branch:
                cmd += ["--branch", spec.branch]

            def _run() -> subprocess.CompletedProcess:  # type: ignore[type-arg]
                return subprocess.run(cmd, capture_output=True, text=True)

            proc = await asyncio.to_thread(_run)
            if proc.returncode != 0:
                raise RuntimeError(
                    f"git clone {spec.repo_url!r} failed "
                    f"(exit {proc.returncode}): {proc.stderr.strip()}"
                )
            cloned_paths.append(dest)

        return name, dest

    async def _resolve_branch(spec: WorkspaceRepo, path: str) -> str:  # type: ignore[type-arg]
        """Resolve actual checked-out branch via git rev-parse.

        Falls back to spec.branch or 'HEAD' on error.
        """
        def _run() -> str:
            r = subprocess.run(
                ["git", "-C", path, "rev-parse", "--abbrev-ref", "HEAD"],
                capture_output=True, text=True,
            )
            if r.returncode == 0 and r.stdout.strip():
                return r.stdout.strip()
            return spec.branch or "HEAD"
        return await asyncio.to_thread(_run)

    # Clone all repos concurrently
    clone_tasks = [_clone_single(spec) for spec in cfg.repos]
    clone_results = await asyncio.gather(*clone_tasks, return_exceptions=True)

    # Check for failures, cleanup partial clones
    errors = [
        (i, r) for i, r in enumerate(clone_results) if isinstance(r, Exception)
    ]
    if errors:
        for p in cloned_paths:
            shutil.rmtree(p, ignore_errors=True)
        msgs = "; ".join(str(r) for _, r in errors)
        raise RuntimeError(f"Multi-repo clone failed: {msgs}")

    # Resolve branches concurrently
    branch_tasks = [
        _resolve_branch(cfg.repos[i], clone_results[i][1])  # type: ignore[index]
        for i in range(len(cfg.repos))
    ]
    branches = await asyncio.gather(*branch_tasks, return_exceptions=True)

    # Build WorkspaceRepo list
    repos: list[WorkspaceRepo] = []
    primary_repo_name = ""

    for i, spec in enumerate(cfg.repos):
        name, path = clone_results[i]  # type: ignore[misc]
        branch = branches[i] if isinstance(branches[i], str) else (spec.branch or "HEAD")
        ws_repo = WorkspaceRepo(
            repo_name=name,
            repo_url=spec.repo_url,
            role=spec.role,
            absolute_path=path,
            branch=branch,
            sparse_paths=spec.sparse_paths,
            create_pr=spec.create_pr,
            git_init_result=None,
        )
        repos.append(ws_repo)
        if spec.role == "primary":
            primary_repo_name = name

    return WorkspaceManifest(
        workspace_root=workspace_root,
        repos=repos,
        primary_repo_name=primary_repo_name,
    )


def _ci_watch_payload(value, pr_number: int) -> dict:
    if isinstance(value, dict) and (_ENVELOPE_KEYS - {"status"}).intersection(value):
        try:
            value = _unwrap(value, "run_ci_watcher")
        except FatalHarnessError:
            raise
        except RuntimeError as error:
            if type(error) is not RuntimeError or str(value.get("status", "")).lower() not in ("failed", "error"):
                raise
            raise ValueError(str(error)) from error
    value = _ci._object(value)
    required = {"status", "pr_number", "elapsed_seconds", "failed_checks", "summary"}
    if not required.issubset(value):
        raise ValueError("Incomplete watcher result")
    result = CIWatchResult.model_validate(value, strict=True)
    if result.pr_number != pr_number or result.elapsed_seconds < 0:
        raise ValueError("Watcher PR or elapsed time is invalid")
    return result.model_dump()


def _ci_gate_result(status: str, attempts: list, watch: dict) -> dict:
    app.note(f"CI gate: {status}", tags=["ci_gate", status])
    return {"final_status": status, "fix_attempts": attempts, "watch": watch}


async def _ci_watch_call(repo_path: str, pr_number: int, head_sha: str, wait: int, poll: int) -> dict:
    value = await app.call(
        f"{NODE_ID}.run_ci_watcher", repo_path=repo_path, pr_number=pr_number,
        wait_seconds=wait, poll_seconds=poll, head_sha=head_sha,
    )
    return _ci_watch_payload(value, pr_number)


def _ci_fixer_target(fix: dict, previous: str) -> str | None:
    fix = _ci._object(fix)
    if type(fix.get("pushed")) is not bool:
        raise ValueError("Fixer pushed must be a boolean")
    if not fix["pushed"]:
        return None
    target = _ci._oid(fix["commit_sha"])
    if target == previous:
        raise ValueError("Fixer did not advance the commit")
    return target


async def _ci_fixer_call(repo_path, pr_number, pr_url, integration_branch, base_branch,
                         cfg, resolved_models, goal, completed_issues, attempts, watch, cycle):
    app.note(
        f"CI gate: fix attempt {cycle + 1}/{cfg.max_ci_fix_cycles} — "
        f"{len(watch['failed_checks'])} failing check(s)", tags=["ci_gate", "fix"],
    )
    return _unwrap(await app.call(
        f"{NODE_ID}.run_ci_fixer", repo_path=repo_path, pr_number=pr_number,
        pr_url=pr_url, integration_branch=integration_branch, base_branch=base_branch,
        failed_checks=watch["failed_checks"], iteration=cycle + 1,
        max_iterations=cfg.max_ci_fix_cycles, goal=goal, completed_issues=completed_issues,
        previous_attempts=attempts,
        model=resolved_models.get("ci_fixer_model", resolved_models.get("coder_model", "")),
        permission_mode=cfg.permission_mode, ai_provider=cfg.ai_provider,
    ), "run_ci_fixer")


async def _run_ci_gate(
    *,
    repo_path: str,
    pr_number: int,
    pr_url: str,
    integration_branch: str,
    base_branch: str,
    cfg: BuildConfig,
    resolved_models: dict,
    goal: str,
    completed_issues: list[dict],
    head_sha: str = "",
) -> dict:
    """Watch the selected commit and advance only to a validated fixer commit.

    Raw watcher payloads and successful execution envelopes share strict CI
    validation. Every new target has fresh watcher state, and convergence
    consumes its next watch budget. Terminal outcomes preserve no_checks.
    """
    attempts: list[dict] = []
    last_watch: dict = {}
    try:
        repo_path = str(Path(repo_path).resolve())
        target = _ci._resolve_ci_target(repo_path, pr_number, head_sha, cfg.ci_wait_seconds)
        wait = cfg.ci_wait_seconds
        for cycle in range(cfg.max_ci_fix_cycles + 1):
            app.note(
                f"CI gate: watch cycle {cycle + 1} for PR #{pr_number}",
                tags=["ci_gate", "watch"],
            )
            last_watch = await _ci_watch_call(repo_path, pr_number, target, wait, cfg.ci_poll_seconds)
            status = last_watch["status"]
            if status != "failed":
                return _ci_gate_result(status, attempts, last_watch)

            # status == "failed"
            if cycle >= cfg.max_ci_fix_cycles:
                return _ci_gate_result("failed_exhausted", attempts, last_watch)

            _ci._guard_ci_head(repo_path, pr_number, target, cfg.ci_wait_seconds)
            fix = await _ci_fixer_call(
                repo_path, pr_number, pr_url, integration_branch, base_branch,
                cfg, resolved_models, goal, completed_issues, attempts, last_watch, cycle,
            )
            next_target = _ci_fixer_target(fix, target)
            attempts.append(fix)
            if next_target is None:
                return _ci_gate_result("fixer_gave_up", attempts, last_watch)

            # Pushed — validate the new Commit and converge before watching it.
            # Registration delay consumes the next watcher's original budget.
            wait = await _ci._wait_for_fixer_head(
                repo_path, pr_number, target, next_target, cfg.ci_wait_seconds, cfg.ci_poll_seconds,
            )
            target = next_target

        # Loop fell through (shouldn't happen because the failed branch returns).
        return _ci_gate_result("loop_exhausted", attempts, last_watch)
    except (ValueError, KeyError, TypeError, OSError, subprocess.TimeoutExpired) as error:
        last_watch = dict(last_watch, status="error", summary=str(error)[:500])
        return _ci_gate_result("error", attempts, last_watch)


def _format_plan_for_approval(
    plan_result: dict,
) -> tuple[str, str, str, list[dict]]:
    """Format plan_result into the fields the hax-sdk plan-review-v2 template expects."""
    plan_summary = plan_result.get("rationale", "")
    prd_data = plan_result.get("prd", {})
    arch_data = plan_result.get("architecture", {})

    prd_md_parts: list[str] = []
    if prd_data.get("validated_description"):
        prd_md_parts.append(f"## Description\n{prd_data['validated_description']}")
    if prd_data.get("must_have"):
        prd_md_parts.append("## Must Have\n" + "\n".join(f"- {item}" for item in prd_data["must_have"]))
    if prd_data.get("nice_to_have"):
        prd_md_parts.append("## Nice to Have\n" + "\n".join(f"- {item}" for item in prd_data["nice_to_have"]))
    if prd_data.get("acceptance_criteria"):
        prd_md_parts.append("## Acceptance Criteria\n" + "\n".join(f"- {item}" for item in prd_data["acceptance_criteria"]))
    prd_markdown = "\n\n".join(prd_md_parts)

    arch_md_parts: list[str] = []
    if arch_data.get("summary"):
        arch_md_parts.append(f"## Summary\n{arch_data['summary']}")
    if arch_data.get("components"):
        arch_md_parts.append("## Components")
        for comp in arch_data["components"]:
            arch_md_parts.append(f"### {comp.get('name', 'Component')}\n{comp.get('responsibility', '')}")
            if comp.get("touches_files"):
                arch_md_parts.append("Files: " + ", ".join(f"`{f}`" for f in comp["touches_files"]))
    if arch_data.get("decisions"):
        arch_md_parts.append("## Key Decisions")
        for dec in arch_data["decisions"]:
            arch_md_parts.append(f"- **{dec.get('decision', '')}**: {dec.get('rationale', '')}")
    architecture_markdown = "\n\n".join(arch_md_parts)

    issues_for_template = [
        {
            "name": issue.get("name", ""),
            "title": issue.get("title", ""),
            "description": issue.get("description", ""),
            "dependsOn": issue.get("depends_on", []),
            "filesToModify": issue.get("files_to_modify", []),
            "filesToCreate": issue.get("files_to_create", []),
            "acceptanceCriteria": issue.get("acceptance_criteria", []),
        }
        for issue in plan_result.get("issues", [])
    ]

    return plan_summary, prd_markdown, architecture_markdown, issues_for_template


# Default timeout for the synchronous hax-sdk HTTP call. 120s gives hax-sdk
# reasonable headroom for cold-start; anything longer is almost certainly
# wedged. Module-level so tests can shorten it for fast iteration.
HAX_CREATE_REQUEST_TIMEOUT_SECONDS = 120.0


async def _create_hax_request_with_timeout(
    *,
    hax_client,
    hax_create_kwargs: dict,
    revision_iter: int,
    timeout_seconds: float = HAX_CREATE_REQUEST_TIMEOUT_SECONDS,
):
    """Submit the hax-sdk approval request with a hard timeout.

    Without this wrapper, a wedged hax-sdk causes ``app.pause()`` to never be
    reached: the surrounding reasoner sits in the Phase 1.5 revision loop, no
    new sub-reasoners are spawned, and the parent reasoner's pause-aware
    active-time budget burns out silently. Observed on production run
    ``run_1778512783034_f4985c96`` — the SECOND revision's ``create_request``
    hung for 76min between sprint_planner completion (16:29:45) and the
    parent watchdog firing (17:45:36).

    The hax-sdk Python client is synchronous, so we run it on a thread and
    bound the wait with ``asyncio.wait_for``. A ``TimeoutError`` is
    surfaced as a clear ``RuntimeError`` so the caller can fail-fast rather
    than chew through the parent's pause-aware budget for two hours.

    Notifies the run timeline at three points (entry, success, error) so a
    future hang is diagnosable from logs alone — the production failure was
    invisible because the original synchronous call had no observability
    hooks.
    """
    app.note(
        f"Phase 1.5: Submitting hax create_request (iteration {revision_iter})",
        tags=["build", "approval", "hax", "create_request"],
    )
    try:
        hax_request = await asyncio.wait_for(
            asyncio.to_thread(hax_client.create_request, **hax_create_kwargs),
            timeout=timeout_seconds,
        )
    except asyncio.TimeoutError as exc:
        app.note(
            f"hax_client.create_request timed out after {timeout_seconds}s "
            f"(iteration {revision_iter})",
            tags=["build", "approval", "hax", "timeout"],
        )
        raise RuntimeError(
            f"hax-sdk create_request timed out after {timeout_seconds}s on "
            f"iteration {revision_iter}; hax-sdk is likely wedged. Without "
            f"this hard timeout the surrounding reasoner would silently "
            f"consume the parent's pause-aware active-time budget."
        ) from exc
    except Exception as exc:
        app.note(
            f"hax_client.create_request raised "
            f"{type(exc).__name__}: {exc} (iteration {revision_iter})",
            tags=["build", "approval", "hax", "error"],
        )
        raise
    app.note(
        f"hax create_request succeeded "
        f"(request_id={hax_request.id}, iteration {revision_iter})",
        tags=["build", "approval", "hax", "submitted"],
    )
    return hax_request


def _is_empty_build(success: bool, ever_completed: int, ever_merged: int) -> bool:
    """Decide whether a finished build shipped nothing and must report failed.

    A build is "empty" when verification did not pass AND the build never
    completed an issue or merged a branch across its original run and every
    fix cycle. Such a build implemented nothing real (at most a cosmetic diff
    like a lone .gitignore change), so it must surface as a failed execution
    rather than `succeeded`.

    A build that completed at least one issue or merged at least one branch is
    NOT empty even when verification later failed — it shipped real code and an
    open PR worth surfacing, so it returns normally (a partial success).
    """
    return not success and ever_completed == 0 and ever_merged == 0


@app.reasoner(
    tags=[TAG_ENTRYPOINT],
    description=(
        "Feature-level build: plans a PRD → architecture → issue DAG, then codes, "
        "reviews, merges and verifies end-to-end. Give it a goal plus repo_path or "
        "repo_url; returns a verified feature branch (optionally a draft PR). "
        "Typical wall-clock 25-60 min. For one well-scoped change with known files, "
        "prefer implement_issue."
    ),
)
async def build(
    goal: str,
    repo_path: str = "",
    repo_url: str = "",
    artifacts_dir: str = ".artifacts",
    additional_context: str = "",
    config: dict | None = None,
    execute_fn_target: str = "",
    max_turns: int = 0,
    permission_mode: str = "",
    enable_learning: bool = False,
) -> dict:
    """End-to-end: plan → execute → verify → optional fix cycle.

    This is the single entry point. Pass a goal, get working code.

    If ``repo_url`` is provided and ``repo_path`` is empty, the repo is cloned
    into a build-scoped directory under the workspace root automatically
    (``/workspaces`` in Docker, ``%LOCALAPPDATA%\\agentfield\\workspaces`` on
    Windows, or ``$SWE_WORKSPACE_ROOT`` when set — see ``_workspace_root``).
    """
    cfg = BuildConfig(**config) if config else BuildConfig()

    # Allow repo_url from config or direct parameter
    if repo_url:
        cfg.repo_url = repo_url

    # Generate build_id BEFORE workspace setup so each concurrent build
    # gets a fully isolated workspace (repo clone, artifacts, worktrees).
    # Fixes cross-contamination when parallel builds target the same repo.
    # Ref: https://github.com/Agent-Field/SWE-AF/issues/43
    build_id = uuid.uuid4().hex[:8]

    # Auto-derive repo_path from repo_url when not specified.
    # Each build gets its own clone directory scoped by build_id to prevent
    # concurrent builds from sharing git state, artifacts, or worktrees.
    if cfg.repo_url and not repo_path:
        repo_name = _repo_name_from_url(cfg.repo_url)
        repo_path = os.path.join(_workspace_root(), f"{repo_name}-{build_id}")

    # Multi-repo: derive repo_path from primary repo; _clone_repos handles cloning later
    if not repo_path and len(cfg.repos) > 1:
        primary = next((r for r in cfg.repos if r.role == "primary"), cfg.repos[0])
        repo_name = _repo_name_from_url(primary.repo_url)
        repo_path = os.path.join(_workspace_root(), f"{repo_name}-{build_id}")

    if not repo_path:
        raise ValueError("Either repo_path or repo_url must be provided")

    app.note(f"Build starting (build_id={build_id})", tags=["build", "start"])

    # Scope key for the in-memory credentials store negotiated by the
    # environment scout. Shared by every reasoner in this build (run_id
    # propagates through every app.call). Cleared in the `finally` below
    # so even an exception leaves no secrets in process memory.
    _scope_id = (getattr(app.ctx, "run_id", None) if app.ctx else None) or ""

    try:

        # Clone if repo_url is set and target doesn't exist yet
        git_dir = os.path.join(repo_path, ".git")
        if cfg.repo_url and not os.path.exists(git_dir):
            app.note(f"Cloning {cfg.repo_url} → {repo_path}", tags=["build", "clone"])
            # Create only the parent; git clone creates the leaf itself.
            # Pre-creating the leaf makes git refuse it as "already exists and is
            # not an empty directory" on Windows (issue #107).
            os.makedirs(os.path.dirname(repo_path) or ".", exist_ok=True)
            clone_result = subprocess.run(
                ["git", "clone", cfg.repo_url, repo_path],
                capture_output=True,
                text=True,
            )
            if clone_result.returncode != 0:
                err = clone_result.stderr.strip()
                app.note(f"Clone failed (exit {clone_result.returncode}): {err}", tags=["build", "clone", "error"])
                raise RuntimeError(f"git clone failed (exit {clone_result.returncode}): {err}")
        elif cfg.repo_url and os.path.exists(git_dir):
            # Repo already exists at this build-scoped path (unlikely but handle gracefully).
            # Reset to remote default branch for a clean baseline.
            default_branch = cfg.github_pr_base or "main"
            app.note(
                f"Repo already exists at {repo_path} — resetting to origin/{default_branch}",
                tags=["build", "clone", "reset"],
            )

            # Remove stale worktrees on disk before touching branches
            worktrees_dir = os.path.join(repo_path, ".worktrees")
            if os.path.isdir(worktrees_dir):
                import shutil
                shutil.rmtree(worktrees_dir, ignore_errors=True)
            subprocess.run(
                ["git", "worktree", "prune"],
                cwd=repo_path, capture_output=True, text=True,
            )

            # Fetch latest remote state
            fetch = subprocess.run(
                ["git", "fetch", "origin"],
                cwd=repo_path, capture_output=True, text=True,
            )
            if fetch.returncode != 0:
                app.note(f"git fetch failed: {fetch.stderr.strip()}", tags=["build", "clone", "error"])

            # Force-checkout default branch (handles dirty working tree from crashed builds)
            subprocess.run(
                ["git", "checkout", "-f", default_branch],
                cwd=repo_path, capture_output=True, text=True,
            )
            reset = subprocess.run(
                ["git", "reset", "--hard", f"origin/{default_branch}"],
                cwd=repo_path, capture_output=True, text=True,
            )
            if reset.returncode != 0:
                # Hard reset failed — nuke and re-clone as last resort
                app.note(
                    f"Reset to origin/{default_branch} failed — re-cloning",
                    tags=["build", "clone", "reclone"],
                )
                import shutil
                shutil.rmtree(repo_path, ignore_errors=True)
                # Parent-only: git clone re-creates the leaf (issue #107).
                os.makedirs(os.path.dirname(repo_path) or ".", exist_ok=True)
                clone_result = subprocess.run(
                    ["git", "clone", cfg.repo_url, repo_path],
                    capture_output=True, text=True,
                )
                if clone_result.returncode != 0:
                    err = clone_result.stderr.strip()
                    raise RuntimeError(f"git re-clone failed: {err}")
        else:
            # Ensure repo_path exists even when no repo_url is provided (fresh init case)
            # This is needed because planning agents may need to read the repo in parallel with git_init
            os.makedirs(repo_path, exist_ok=True)

        if execute_fn_target:
            cfg.execute_fn_target = execute_fn_target
        if permission_mode:
            cfg.permission_mode = permission_mode
        if enable_learning:
            cfg.enable_learning = True
        if max_turns > 0:
            cfg.agent_max_turns = max_turns

        # Resolve runtime + flat model config once for this build.
        resolved = cfg.resolved_models()

        # Compute absolute artifacts directory path for logging
        abs_artifacts_dir = os.path.join(os.path.abspath(repo_path), artifacts_dir)

        # Multi-repo path: clone all repos concurrently
        manifest: WorkspaceManifest | None = None
        if len(cfg.repos) > 1:
            app.note(
                f"Cloning {len(cfg.repos)} repos concurrently",
                tags=["build", "clone", "multi-repo"],
            )
            manifest = await _clone_repos(cfg, abs_artifacts_dir)
            # Use primary repo as the canonical repo_path
            repo_path = manifest.primary_repo.absolute_path
            app.note(
                f"Multi-repo workspace ready: {manifest.workspace_root}",
                tags=["build", "clone", "multi-repo", "complete"],
            )

        # 1. PLAN + GIT INIT (concurrent — no data dependency between them)
        app.note("Phase 1: Planning + Git init (parallel)", tags=["build", "parallel"])

        plan_coro = app.call(
            f"{NODE_ID}.plan",
            goal=goal,
            repo_path=repo_path,
            artifacts_dir=artifacts_dir,
            additional_context=additional_context,
            max_review_iterations=cfg.max_review_iterations,
            pm_model=resolved["pm_model"],
            architect_model=resolved["architect_model"],
            tech_lead_model=resolved["tech_lead_model"],
            sprint_planner_model=resolved["sprint_planner_model"],
            issue_writer_model=resolved["issue_writer_model"],
            permission_mode=cfg.permission_mode,
            ai_provider=cfg.ai_provider,
            workspace_manifest=manifest.model_dump() if manifest else None,
            max_concurrent_issue_writers=cfg.max_concurrent_issue_writers,
        )

        # Git init with retry logic
        MAX_GIT_INIT_RETRIES = cfg.git_init_max_retries
        git_init = None
        previous_error = None
        raw_plan = None

        for attempt in range(1, MAX_GIT_INIT_RETRIES + 1):
            app.note(
                f"Git init attempt {attempt}/{MAX_GIT_INIT_RETRIES}"
                + (f" (previous error: {previous_error})" if previous_error else ""),
                tags=["build", "git_init", "retry"],
            )

            git_init_coro = app.call(
                f"{NODE_ID}.run_git_init",
                repo_path=repo_path,
                goal=goal,
                artifacts_dir=abs_artifacts_dir,
                model=resolved["git_model"],
                permission_mode=cfg.permission_mode,
                ai_provider=cfg.ai_provider,
                previous_error=previous_error,
                build_id=build_id,
            )

            # Run planning only on first attempt, then just git_init on retries
            if attempt == 1:
                raw_plan, raw_git = await asyncio.gather(plan_coro, git_init_coro)
            else:
                raw_git = await git_init_coro

            # git_init failures are non-fatal — unwrap but don't raise
            try:
                git_init = _unwrap(raw_git, "run_git_init")
            except RuntimeError:
                git_init = raw_git if isinstance(raw_git, dict) else {"success": False, "error_message": str(raw_git)}

            if git_init.get("success"):
                app.note(
                    f"Git init succeeded on attempt {attempt}",
                    tags=["build", "git_init", "success"],
                )
                break
            else:
                previous_error = git_init.get("error_message", "unknown error")
                app.note(
                    f"Git init attempt {attempt} failed: {previous_error}",
                    tags=["build", "git_init", "failed"],
                )

                if attempt == MAX_GIT_INIT_RETRIES:
                    app.note(
                        f"Git init failed after {MAX_GIT_INIT_RETRIES} attempts — "
                        "proceeding without git workflow",
                        tags=["build", "git_init", "exhausted"],
                    )

                # Brief delay before retry (except on last attempt)
                if attempt < MAX_GIT_INIT_RETRIES:
                    await asyncio.sleep(cfg.git_init_retry_delay)

        # Unwrap plan result (should have been set on first attempt)
        plan_result = _unwrap(raw_plan, "plan")
        architecture_path = _architecture_artifact_path(repo_path, artifacts_dir)

        git_config = None
        if git_init.get("success"):
            git_config = {
                "integration_branch": git_init["integration_branch"],
                "original_branch": git_init["original_branch"],
                "initial_commit_sha": git_init["initial_commit_sha"],
                "mode": git_init["mode"],
                "remote_url": git_init.get("remote_url", ""),
                "remote_default_branch": git_init.get("remote_default_branch", ""),
            }
            app.note(
                f"Git init: mode={git_init['mode']}, branch={git_init['integration_branch']}",
                tags=["build", "git_init", "complete"],
            )
        else:
            app.note(
                f"Git init failed: {git_init.get('error_message', 'unknown')} — "
                "proceeding without git workflow",
                tags=["build", "git_init", "error"],
            )

        # 1.5 APPROVAL CHECKPOINT — pause for human plan review when HAX_API_KEY is set.
        #     SWE-AF posts the plan to hax-sdk and pauses on the control plane until
        #     the reviewer responds. On request_changes, re-runs Architect → Tech Lead
        #     → Sprint Planner with the feedback and re-requests approval, bounded by
        #     cfg.max_plan_revision_iterations.
        _hax_api_key = os.environ.get("HAX_API_KEY", "").strip()
        execution_id = app.ctx.execution_id if app.ctx else ""
        if _hax_api_key and execution_id:
            import json as _json
            from hax import HaxClient

            hax_client = HaxClient(
                api_key=_hax_api_key,
                base_url=os.environ.get("HAX_SDK_URL", "http://localhost:3000") + "/api/v1",
            )
            cp_base_url = (app.agentfield_server or "http://localhost:8080").rstrip("/")
            approval_state_path = os.path.join(abs_artifacts_dir, "approval_state.json")
            os.makedirs(os.path.dirname(approval_state_path), exist_ok=True)
            revision_history: list[dict] = []

            for revision_iter in range(cfg.max_plan_revision_iterations + 1):
                app.note(
                    f"Phase 1.5: Requesting plan approval (iteration {revision_iter})",
                    tags=["build", "approval"],
                )

                plan_summary, prd_md, arch_md, issues_for_template = (
                    _format_plan_for_approval(plan_result)
                )

                title = "SWE-AF Plan Review"
                if revision_iter > 0:
                    title = f"SWE-AF Plan Review (Revision {revision_iter})"

                hax_payload = {
                    "planSummary": plan_summary,
                    "issues": issues_for_template,
                    "architecture": arch_md,
                    "prd": prd_md,
                    "metadata": {
                        "repoUrl": cfg.repo_url,
                        "goalDescription": goal,
                        "agentNodeId": NODE_ID,
                        "executionId": execution_id,
                    },
                    "revisionNumber": revision_iter,
                    "revisionHistory": revision_history,
                }

                hax_create_kwargs: dict = {
                    "type": "plan-review-v2",
                    "title": title,
                    "description": "Review the proposed implementation plan before execution begins",
                    "payload": hax_payload,
                    "sender": {
                        "key": os.getenv("HAX_SENDER_KEY", os.getenv("HAX_SENDER_NAME") or NODE_ID),
                        "display_name": os.getenv("HAX_SENDER_NAME") or NODE_ID,
                    },
                    "webhook_url": f"{cp_base_url}/api/v1/webhooks/approval-response",
                    "expires_in_seconds": cfg.approval_expires_in_hours * 3600,
                }
                approval_user_id = os.environ.get("AGENTFIELD_APPROVAL_USER_ID", "")
                if approval_user_id:
                    hax_create_kwargs["user_id"] = approval_user_id

                hax_request = await _create_hax_request_with_timeout(
                    hax_client=hax_client,
                    hax_create_kwargs=hax_create_kwargs,
                    revision_iter=revision_iter,
                )

                with open(approval_state_path, "w") as _fp:
                    _json.dump({
                        "decision": "pending",
                        "feedback": "",
                        "request_id": hax_request.id,
                        "request_url": hax_request.url,
                        "revision_number": revision_iter,
                    }, _fp, indent=2)

                approval_result = await app.pause(
                    approval_request_id=hax_request.id,
                    approval_request_url=hax_request.url,
                    expires_in_hours=cfg.approval_expires_in_hours,
                )

                with open(approval_state_path, "w") as _fp:
                    _json.dump({
                        "decision": approval_result.decision,
                        "feedback": approval_result.feedback,
                        "request_id": approval_result.approval_request_id,
                        "request_url": hax_request.url,
                        "revision_number": revision_iter,
                        "revision_history": revision_history,
                    }, _fp, indent=2)

                if approval_result.approved:
                    app.note(
                        "Plan approved — proceeding to execution",
                        tags=["build", "approval", "approved"],
                    )
                    break

                if approval_result.changes_requested:
                    if revision_iter >= cfg.max_plan_revision_iterations:
                        app.note(
                            f"Max plan revision iterations ({cfg.max_plan_revision_iterations}) reached",
                            tags=["build", "approval", "exhausted"],
                        )
                        return BuildResult(
                            plan_result=plan_result,
                            dag_state={},
                            success=False,
                            summary=f"Plan revision limit reached after {revision_iter + 1} iterations",
                        ).model_dump()

                    revision_history.append({
                        "iteration": revision_iter,
                        "feedback": approval_result.feedback,
                    })

                    app.note(
                        f"Changes requested (iteration {revision_iter}): "
                        f"{approval_result.feedback[:200]}",
                        tags=["build", "approval", "request_changes"],
                    )

                    # Re-plan with the reviewer feedback. Skip PM (PRD/scope is fixed)
                    # and re-run Architect → Tech Lead loop → Sprint Planner.
                    arch = plan_result.get("architecture", {})
                    review = plan_result.get("review")
                    revision_error: str | None = None
                    architecture_snapshot = _snapshot_architecture_before_revision(
                        architecture_path
                    )
                    try:
                        revised_arch = _unwrap(await app.call(
                            f"{NODE_ID}.run_architect",
                            prd=plan_result.get("prd", {}),
                            repo_path=repo_path,
                            artifacts_dir=artifacts_dir,
                            feedback=approval_result.feedback,
                            model=resolved["architect_model"],
                            permission_mode=cfg.permission_mode,
                            ai_provider=cfg.ai_provider,
                            workspace_manifest=manifest.model_dump() if manifest else None,
                        ), "run_architect (human revision)")
                    except (FatalHarnessError, ExecutionCancelledError):
                        raise
                    except Exception as exc:
                        _restore_architecture_after_failed_revision(
                            architecture_path, architecture_snapshot
                        )
                        revision_error = str(exc)[:500]
                        app.note(
                            "Architecture revision did not complete; keeping the "
                            f"last completed architecture: {revision_error}",
                            tags=["pipeline", "revision", "degraded"],
                        )
                    else:
                        arch = revised_arch
                        review = None

                    if revision_error is None:
                        for tl_iter in range(cfg.max_review_iterations + 1):
                            review = _unwrap(await app.call(
                                f"{NODE_ID}.run_tech_lead",
                                prd=plan_result.get("prd", {}),
                                repo_path=repo_path,
                                artifacts_dir=artifacts_dir,
                                revision_number=tl_iter,
                                model=resolved["tech_lead_model"],
                                permission_mode=cfg.permission_mode,
                                ai_provider=cfg.ai_provider,
                                workspace_manifest=manifest.model_dump() if manifest else None,
                            ), "run_tech_lead")
                            if review["approved"]:
                                break
                            if tl_iter < cfg.max_review_iterations:
                                architecture_snapshot = (
                                    _snapshot_architecture_before_revision(
                                        architecture_path
                                    )
                                )
                                try:
                                    revised_arch = _unwrap(await app.call(
                                        f"{NODE_ID}.run_architect",
                                        prd=plan_result.get("prd", {}),
                                        repo_path=repo_path,
                                        artifacts_dir=artifacts_dir,
                                        feedback=review["feedback"],
                                        model=resolved["architect_model"],
                                        permission_mode=cfg.permission_mode,
                                        ai_provider=cfg.ai_provider,
                                        workspace_manifest=manifest.model_dump() if manifest else None,
                                    ), "run_architect (tech lead revision)")
                                except (FatalHarnessError, ExecutionCancelledError):
                                    raise
                                except Exception as exc:
                                    _restore_architecture_after_failed_revision(
                                        architecture_path, architecture_snapshot
                                    )
                                    revision_error = str(exc)[:500]
                                    app.note(
                                        "Architecture revision did not complete; keeping the "
                                        f"last completed architecture: {revision_error}",
                                        tags=["pipeline", "revision", "degraded"],
                                    )
                                    break
                                else:
                                    arch = revised_arch

                    if revision_error is not None:
                        # The human asked for changes and the architect could not
                        # deliver them. Keep the last completed architecture and
                        # say so in the review, then put the plan back in front of
                        # the reviewer (below) rather than building past their gate.
                        review = review or {}
                        review = ReviewResult(
                            approved=True,
                            feedback=review.get("feedback", ""),
                            scope_issues=review.get("scope_issues", []),
                            complexity_assessment=review.get("complexity_assessment", "appropriate"),
                            summary=(
                                review.get("summary", "")
                                + " [auto-approved: architecture revision did not "
                                f"complete: {revision_error}]"
                            ),
                        ).model_dump()
                    elif review and not review["approved"]:
                        review = ReviewResult(
                            approved=True,
                            feedback=review["feedback"],
                            scope_issues=review.get("scope_issues", []),
                            complexity_assessment=review.get("complexity_assessment", "appropriate"),
                            summary=review["summary"] + " [auto-approved after max iterations]",
                        ).model_dump()

                    sprint_result = _unwrap(await app.call(
                        f"{NODE_ID}.run_sprint_planner",
                        prd=plan_result.get("prd", {}),
                        architecture=arch,
                        repo_path=repo_path,
                        artifacts_dir=artifacts_dir,
                        model=resolved["sprint_planner_model"],
                        permission_mode=cfg.permission_mode,
                        ai_provider=cfg.ai_provider,
                        workspace_manifest=manifest.model_dump() if manifest else None,
                    ), "run_sprint_planner (revision)")

                    plan_result = {
                        **plan_result,
                        "architecture": arch,
                        "review": review,
                        "issues": sprint_result["issues"],
                        "rationale": sprint_result["rationale"],
                    }
                    if revision_error is not None:
                        # Carry the reason into the next approval request so the
                        # reviewer can see why the plan came back unchanged.
                        if revision_history:
                            revision_history[-1]["revision_error"] = revision_error
                        app.note(
                            "Architecture revision did not complete — re-submitting "
                            "the last completed plan for review rather than building "
                            "past the approval gate",
                            tags=["build", "approval", "revision", "degraded"],
                        )
                    continue

                # Terminal: rejected, expired, or error
                reason = approval_result.feedback or approval_result.decision
                app.note(
                    f"Plan {approval_result.decision} by human reviewer: {reason}",
                    tags=["build", "approval", approval_result.decision],
                )
                return BuildResult(
                    plan_result=plan_result,
                    dag_state={},
                    success=False,
                    summary=f"Plan {approval_result.decision}: {reason}",
                ).model_dump()

        # 2. EXECUTE
        exec_config = cfg.to_execution_config_dict()

        dag_result = _unwrap(await app.call(
            f"{NODE_ID}.execute",
            plan_result=plan_result,
            repo_path=repo_path,
            execute_fn_target=cfg.execute_fn_target,
            config=exec_config,
            git_config=git_config,
            build_id=build_id,
            workspace_manifest=manifest.model_dump() if manifest else None,
        ), "execute")

        # High-water mark of work the build ever shipped. The verify/fix loop
        # below reassigns ``dag_result`` to each fix-execution's state, so the
        # final ``dag_result`` reflects only the last (fix) run — a fix cycle
        # that completes/merges nothing would otherwise erase evidence that the
        # original build merged real code. Track the max across all executions
        # so the "empty build" guard at the end can't false-fail a build that
        # genuinely shipped something.
        ever_completed = len(dag_result.get("completed_issues", []) or [])
        ever_merged = len(dag_result.get("merged_branches", []) or [])

        # Refresh manifest with git_init_result populated by _init_all_repos() in
        # the DAG executor.  Must happen before the verify/fix loop which can
        # overwrite dag_result with fix-execution results (no workspace_manifest).
        if manifest and dag_result.get("workspace_manifest"):
            manifest = WorkspaceManifest(**dag_result["workspace_manifest"])

        # 3. VERIFY
        verification = None
        for cycle in range(cfg.max_verify_fix_cycles + 1):
            app.note(f"Verification cycle {cycle}", tags=["build", "verify"])
            verification = _unwrap(await app.call(
                f"{NODE_ID}.run_verifier",
                prd=plan_result["prd"],
                repo_path=repo_path,
                artifacts_dir=plan_result.get("artifacts_dir", artifacts_dir),
                completed_issues=[r for r in dag_result.get("completed_issues", [])],
                failed_issues=[r for r in dag_result.get("failed_issues", [])],
                skipped_issues=dag_result.get("skipped_issues", []),
                model=resolved["verifier_model"],
                permission_mode=cfg.permission_mode,
                ai_provider=cfg.ai_provider,
                workspace_manifest=manifest.model_dump() if manifest else None,
            ), "run_verifier")

            if verification.get("passed", False) or cycle >= cfg.max_verify_fix_cycles:
                break

            # Verification failed — generate targeted fix issues
            failed_criteria = [
                c for c in verification.get("criteria_results", [])
                if not c.get("passed", True)
            ]

            if not failed_criteria:
                app.note("Verification failed but no specific criteria failures found", tags=["build", "verify"])
                break

            app.note(
                f"Verification failed ({len(failed_criteria)} criteria), "
                f"{cfg.max_verify_fix_cycles - cycle} fix cycles remaining",
                tags=["build", "verify", "retry"],
            )

            # Generate fix issues from failed criteria
            fix_result = _unwrap(await app.call(
                f"{NODE_ID}.generate_fix_issues",
                failed_criteria=failed_criteria,
                dag_state=dag_result,
                prd=plan_result["prd"],
                artifacts_dir=plan_result.get("artifacts_dir", artifacts_dir),
                model=resolved["verifier_model"],
                permission_mode=cfg.permission_mode,
                ai_provider=cfg.ai_provider,
                workspace_manifest=manifest.model_dump() if manifest else None,
            ), "generate_fix_issues")

            fix_issues = fix_result.get("fix_issues", [])
            fix_debt = fix_result.get("debt_items", [])

            # Record unfixable criteria as debt
            for debt in fix_debt:
                dag_result.setdefault("accumulated_debt", []).append({
                    "type": "unmet_acceptance_criterion",
                    "criterion": debt.get("criterion", ""),
                    "reason": debt.get("reason", ""),
                    "severity": debt.get("severity", "high"),
                })

            if fix_issues:
                # Build a mini plan from fix issues and execute them
                fix_plan = {
                    "prd": plan_result["prd"],
                    "architecture": plan_result.get("architecture", {}),
                    "review": plan_result.get("review", {}),
                    "issues": fix_issues,
                    "levels": [[fi.get("name", f"fix-{i}") for i, fi in enumerate(fix_issues)]],
                    "file_conflicts": [],
                    "artifacts_dir": plan_result.get("artifacts_dir", artifacts_dir),
                    "rationale": f"Fix issues for verification cycle {cycle + 1}",
                }
                dag_result = _unwrap(await app.call(
                    f"{NODE_ID}.execute",
                    plan_result=fix_plan,
                    repo_path=repo_path,
                    config=exec_config,
                    git_config=git_config,
                    workspace_manifest=manifest.model_dump() if manifest else None,
                ), "execute_fixes")
                ever_completed = max(
                    ever_completed, len(dag_result.get("completed_issues", []) or [])
                )
                ever_merged = max(
                    ever_merged, len(dag_result.get("merged_branches", []) or [])
                )
                continue  # Re-verify
            else:
                app.note("No fixable issues generated — accepting with debt", tags=["build", "verify"])
                break

        success = verification.get("passed", False) if verification else False
        completed = len(dag_result.get("completed_issues", []))
        total = len(dag_result.get("all_issues", []))

        app.note(
            f"Build {'succeeded' if success else 'completed with issues'}: "
            f"{completed}/{total} issues, verification={'passed' if success else 'failed'}",
            tags=["build", "complete"],
        )

        # Capture plan docs before finalize cleans up .artifacts/
        _plan_dir = os.path.join(
            plan_result.get("artifacts_dir", ""), "plan"
        )
        prd_markdown = ""
        architecture_markdown = ""
        for _name, _var in [("prd.md", "prd_markdown"), ("architecture.md", "architecture_markdown")]:
            _fpath = os.path.join(_plan_dir, _name)
            if os.path.isfile(_fpath):
                try:
                    with open(_fpath, "r", encoding="utf-8") as _f:
                        if _var == "prd_markdown":
                            prd_markdown = _f.read()
                        else:
                            architecture_markdown = _f.read()
                except OSError:
                    pass

        # 3b. FINALIZE — clean up repo artifacts before PR
        if manifest and len(manifest.repos) > 1:
            # Multi-repo: finalize each repo individually
            app.note(
                f"Phase 3b: Multi-repo finalization ({len(manifest.repos)} repos)",
                tags=["build", "finalize", "multi-repo"],
            )
            for ws_repo in manifest.repos:
                try:
                    finalize_result = _unwrap(await app.call(
                        f"{NODE_ID}.run_repo_finalize",
                        repo_path=ws_repo.absolute_path,
                        artifacts_dir=plan_result.get("artifacts_dir", artifacts_dir),
                        model=resolved["git_model"],
                        permission_mode=cfg.permission_mode,
                        ai_provider=cfg.ai_provider,
                    ), f"run_repo_finalize ({ws_repo.repo_name})")
                    if finalize_result.get("success"):
                        app.note(
                            f"Repo finalized ({ws_repo.repo_name}): {finalize_result.get('summary', '')}",
                            tags=["build", "finalize", "complete"],
                        )
                    else:
                        app.note(
                            f"Repo finalize incomplete ({ws_repo.repo_name}): {finalize_result.get('summary', '')}",
                            tags=["build", "finalize", "warning"],
                        )
                except Exception as e:
                    app.note(
                        f"Repo finalize failed for {ws_repo.repo_name} (non-blocking): {e}",
                        tags=["build", "finalize", "error"],
                    )
        else:
            # Single-repo: existing finalize logic
            app.note("Phase 3b: Repo finalization", tags=["build", "finalize"])
            try:
                finalize_result = _unwrap(await app.call(
                    f"{NODE_ID}.run_repo_finalize",
                    repo_path=repo_path,
                    artifacts_dir=plan_result.get("artifacts_dir", artifacts_dir),
                    model=resolved["git_model"],
                    permission_mode=cfg.permission_mode,
                    ai_provider=cfg.ai_provider,
                ), "run_repo_finalize")
                if finalize_result.get("success"):
                    app.note(
                        f"Repo finalized: {finalize_result.get('summary', '')}",
                        tags=["build", "finalize", "complete"],
                    )
                else:
                    app.note(
                        f"Repo finalize incomplete: {finalize_result.get('summary', '')}",
                        tags=["build", "finalize", "warning"],
                    )
            except Exception as e:
                app.note(
                    f"Repo finalize failed (non-blocking): {e}",
                    tags=["build", "finalize", "error"],
                )

        # 4. PUSH & DRAFT PR (if repo has a remote and PR creation is enabled)
        pr_results: list[RepoPRResult] = []
        ci_gate_results: list[dict] = []
        build_summary = (
            f"{'Success' if success else 'Partial'}: {completed}/{total} issues completed"
            + (f", verification: {verification.get('summary', '')}" if verification else "")
        )

        if manifest and len(manifest.repos) > 1:
            # Multi-repo: one PR per repo where create_pr=True
            app.note("Phase 4: Multi-repo Push + PRs", tags=["build", "github_pr", "multi-repo"])
            for ws_repo in manifest.repos:
                if not ws_repo.create_pr or not cfg.enable_github_pr:
                    continue
                repo_git_init = ws_repo.git_init_result or {}
                repo_remote_url = repo_git_init.get("remote_url", "") or ws_repo.repo_url
                if not repo_remote_url:
                    continue
                repo_integration_branch = repo_git_init.get("integration_branch", "")
                if not repo_integration_branch:
                    continue
                repo_base_branch = (
                    cfg.github_pr_base
                    or repo_git_init.get("remote_default_branch", "")
                    or "main"
                )
                try:
                    pr_r = _unwrap(await app.call(
                        f"{NODE_ID}.run_github_pr",
                        repo_path=ws_repo.absolute_path,
                        integration_branch=repo_integration_branch,
                        base_branch=repo_base_branch,
                        goal=goal,
                        build_summary=build_summary,
                        completed_issues=[
                            r for r in dag_result.get("completed_issues", [])
                            if not r.get("repo_name") or r.get("repo_name") == ws_repo.repo_name
                        ],
                        accumulated_debt=dag_result.get("accumulated_debt", []),
                        artifacts_dir=plan_result.get("artifacts_dir", artifacts_dir),
                        model=resolved["git_model"],
                        permission_mode=cfg.permission_mode,
                        ai_provider=cfg.ai_provider,
                    ), "run_github_pr")
                    pr_results.append(RepoPRResult(
                        repo_name=ws_repo.repo_name,
                        repo_url=ws_repo.repo_url,
                        success=pr_r.get("success", False),
                        pr_url=pr_r.get("pr_url", ""),
                        pr_number=pr_r.get("pr_number", 0),
                        error_message=pr_r.get("error_message", ""),
                    ))
                    if pr_r.get("pr_url"):
                        app.note(
                            f"PR created for {ws_repo.repo_name}: {pr_r.get('pr_url')}",
                            tags=["build", "github_pr", "complete"],
                        )
                        if cfg.check_ci and pr_r.get("pr_number"):
                            gate = await _run_ci_gate(
                                repo_path=ws_repo.absolute_path,
                                pr_number=pr_r.get("pr_number", 0),
                                pr_url=pr_r.get("pr_url", ""),
                                integration_branch=repo_integration_branch,
                                base_branch=repo_base_branch,
                                cfg=cfg,
                                resolved_models=resolved,
                                goal=goal,
                                completed_issues=[
                                    r for r in dag_result.get("completed_issues", [])
                                    if not r.get("repo_name") or r.get("repo_name") == ws_repo.repo_name
                                ],
                            )
                            ci_gate_results.append({
                                "repo_name": ws_repo.repo_name,
                                **gate,
                            })
                except Exception as e:
                    pr_results.append(RepoPRResult(
                        repo_name=ws_repo.repo_name,
                        repo_url=ws_repo.repo_url,
                        success=False,
                        error_message=str(e),
                    ))
                    app.note(
                        f"PR creation failed for {ws_repo.repo_name}: {e}",
                        tags=["build", "github_pr", "error"],
                    )
        else:
            # Single-repo: existing PR logic, wrap result in RepoPRResult
            remote_url = git_config.get("remote_url", "") if git_config else ""
            if remote_url and cfg.enable_github_pr:
                app.note("Phase 4: Push + PR", tags=["build", "github_pr"])
                base_branch = (
                    cfg.github_pr_base
                    or (git_config.get("remote_default_branch") if git_config else "")
                    or "main"
                )
                pr_url = ""
                try:
                    pr_result = _unwrap(await app.call(
                        f"{NODE_ID}.run_github_pr",
                        repo_path=repo_path,
                        integration_branch=git_config["integration_branch"],
                        base_branch=base_branch,
                        goal=goal,
                        build_summary=build_summary,
                        completed_issues=dag_result.get("completed_issues", []),
                        accumulated_debt=dag_result.get("accumulated_debt", []),
                        artifacts_dir=plan_result.get("artifacts_dir", artifacts_dir),
                        model=resolved["git_model"],
                        permission_mode=cfg.permission_mode,
                        ai_provider=cfg.ai_provider,
                    ), "run_github_pr")
                    pr_url = pr_result.get("pr_url", "")
                    if pr_url:
                        app.note(f"PR created: {pr_url}", tags=["build", "github_pr", "complete"])

                        # Programmatically append plan docs to PR body
                        if prd_markdown or architecture_markdown:
                            try:
                                current_body = subprocess.run(
                                    ["gh", "pr", "view", str(pr_result.get("pr_number", 0)),
                                     "--json", "body", "--jq", ".body"],
                                    cwd=repo_path, capture_output=True, text=True, check=True,
                                ).stdout.strip()

                                plan_sections = "\n\n---\n"
                                if prd_markdown:
                                    plan_sections += (
                                        "\n<details><summary>📋 PRD (Product Requirements Document)"
                                        "</summary>\n\n"
                                        + prd_markdown
                                        + "\n\n</details>\n"
                                    )
                                if architecture_markdown:
                                    plan_sections += (
                                        "\n<details><summary>🏗️ Architecture</summary>\n\n"
                                        + architecture_markdown
                                        + "\n\n</details>\n"
                                    )

                                new_body = current_body + plan_sections

                                subprocess.run(
                                    ["gh", "pr", "edit", str(pr_result.get("pr_number", 0)),
                                     "--body", new_body],
                                    cwd=repo_path, capture_output=True, text=True, check=True,
                                )
                                app.note(
                                    "Plan docs appended to PR body",
                                    tags=["build", "github_pr", "plan_docs"],
                                )
                            except subprocess.CalledProcessError as e:
                                app.note(
                                    f"Failed to append plan docs to PR (non-fatal): {e}",
                                    tags=["build", "github_pr", "plan_docs", "warning"],
                                )
                    else:
                        app.note(
                            f"PR creation failed: {pr_result.get('error_message', 'unknown')}",
                            tags=["build", "github_pr", "error"],
                        )
                    if pr_url:
                        pr_results.append(RepoPRResult(
                            repo_name=_repo_name_from_url(cfg.repo_url) if cfg.repo_url else "repo",
                            repo_url=cfg.repo_url,
                            success=True,
                            pr_url=pr_url,
                            pr_number=pr_result.get("pr_number", 0),
                        ))
                        if cfg.check_ci and pr_result.get("pr_number"):
                            gate = await _run_ci_gate(
                                repo_path=repo_path,
                                pr_number=pr_result.get("pr_number", 0),
                                pr_url=pr_url,
                                integration_branch=git_config["integration_branch"],
                                base_branch=base_branch,
                                cfg=cfg,
                                resolved_models=resolved,
                                goal=goal,
                                completed_issues=dag_result.get("completed_issues", []),
                            )
                            ci_gate_results.append({
                                "repo_name": (
                                    _repo_name_from_url(cfg.repo_url)
                                    if cfg.repo_url else "repo"
                                ),
                                **gate,
                            })
                except Exception as e:
                    app.note(f"PR creation failed: {e}", tags=["build", "github_pr", "error"])

        # 5. WORKSPACE CLEANUP (non-blocking)
        if manifest and manifest.workspace_root:
            try:
                import shutil
                shutil.rmtree(manifest.workspace_root, ignore_errors=True)
                app.note(
                    f"Workspace cleaned up: {manifest.workspace_root}",
                    tags=["build", "cleanup"],
                )
            except Exception:
                pass  # non-blocking

        build_result = BuildResult(
            plan_result=plan_result,
            dag_state=dag_result,
            verification=verification,
            success=success,
            summary=f"{'Success' if success else 'Partial'}: {completed}/{total} issues completed"
                    + (f", verification: {verification.get('summary', '')}" if verification else ""),
            pr_results=pr_results,
            ci_gate_results=ci_gate_results,
        ).model_dump()

        # An empty build — verification failed AND nothing was ever completed
        # or merged across the original run and every fix cycle — must not
        # surface as a succeeded execution. Returning the result (even with
        # success=False) makes the control plane record `succeeded`, so a
        # fully-failed build reads as green. Raise ReasonerFailed instead: it
        # flips the execution to `failed` while still preserving the structured
        # BuildResult (debt, DAG state, any cosmetic PR) on the record.
        if _is_empty_build(success, ever_completed, ever_merged):
            raise ReasonerFailed(
                f"Build failed: 0/{total} issues completed, no branches merged",
                result=build_result,
            )

        return build_result

    finally:
        if _scope_id:
            from swe_af.hitl import clear_scoped_credentials  # noqa: PLC0415
            clear_scoped_credentials(_scope_id)


@app.reasoner(tags=[TAG_ENTRYPOINT])
async def plan(
    goal: str,
    repo_path: str,
    artifacts_dir: str = ".artifacts",
    additional_context: str = "",
    max_review_iterations: int = 2,
    pm_model: str | None = None,
    architect_model: str | None = None,
    tech_lead_model: str | None = None,
    sprint_planner_model: str | None = None,
    issue_writer_model: str | None = None,
    permission_mode: str = "",
    ai_provider: str | None = None,
    workspace_manifest: dict | None = None,
    max_concurrent_issue_writers: int = DEFAULT_MAX_CONCURRENT_ISSUE_WRITERS,
) -> dict:
    """Run the full planning pipeline.

    Orchestrates: product_manager → architect ↔ tech_lead → sprint_planner → issue_writers

    ``ai_provider`` and the per-role ``*_model`` arguments default to ``None`` and
    are resolved from the environment so an OpenRouter-only deployment needs zero
    config: with an ``OPENROUTER_API_KEY`` present, the pipeline runs on the
    ``aforge`` runtime with the default OpenRouter model instead of Claude
    (mirroring ``build``/``execute``, which already auto-select via
    ``_default_runtime``). Any explicitly passed value always wins.
    """
    # Resolve provider/model defaults from the environment (see docstring).
    # The model default is resolved *for the chosen runtime* so it can never
    # hand a provider-prefixed id (e.g. an ``openrouter/…`` model) to a runtime
    # whose CLI can't consume it — the cross-runtime leak that caused silent
    # ~1s empty completions when a caller pinned ``codex`` under OpenRouter-only
    # env. Explicit ``ai_provider`` still wins; only the auto default is gated.
    ai_provider = ai_provider or _default_runtime()
    default_model = _default_planning_model(ai_provider)
    pm_model = pm_model or default_model
    architect_model = architect_model or default_model
    tech_lead_model = tech_lead_model or default_model
    sprint_planner_model = sprint_planner_model or default_model
    issue_writer_model = issue_writer_model or default_model

    base = os.path.join(os.path.abspath(repo_path), artifacts_dir)
    architecture_path = _architecture_artifact_path(repo_path, artifacts_dir)

    app.note("Pipeline starting", tags=["pipeline", "start"])

    # 1. PM scopes the goal into a PRD
    app.note("Phase 1: Product Manager", tags=["pipeline", "pm"])
    prd = _unwrap(await app.call(
        f"{NODE_ID}.run_product_manager",
        goal=goal,
        repo_path=repo_path,
        artifacts_dir=artifacts_dir,
        additional_context=additional_context,
        model=pm_model,
        permission_mode=permission_mode,
        ai_provider=ai_provider,
        workspace_manifest=workspace_manifest,
    ), "run_product_manager")

    # 1.5. Environment Scout — negotiate scoped credentials with the user
    # before architecture begins. Only engages when HAX is enabled (auto-
    # skipped at the reasoner level when HAX_API_KEY is unset). The scout
    # stashes negotiated values directly in the in-memory store keyed by
    # run_id; subsequent reasoners pull them via get_scoped_credentials.
    # No-op when HAX is disabled.
    if os.environ.get("HAX_API_KEY", "").strip():
        app.note("Phase 1.5: Environment Scout", tags=["pipeline", "scout"])
        _unwrap(await app.call(
            f"{NODE_ID}.run_environment_scout",
            prd=prd,
            repo_path=repo_path,
            artifacts_dir=artifacts_dir,
            model=pm_model,
            permission_mode=permission_mode,
            ai_provider=ai_provider,
            workspace_manifest=workspace_manifest,
        ), "run_environment_scout")

    # 2. Architect designs the solution
    app.note("Phase 2: Architect", tags=["pipeline", "architect"])
    arch = _unwrap(await app.call(
        f"{NODE_ID}.run_architect",
        prd=prd,
        repo_path=repo_path,
        artifacts_dir=artifacts_dir,
        model=architect_model,
        permission_mode=permission_mode,
        ai_provider=ai_provider,
        workspace_manifest=workspace_manifest,
    ), "run_architect")

    # 3. Tech Lead review loop
    review = None
    revision_error: str | None = None
    for i in range(max_review_iterations + 1):
        app.note(f"Phase 3: Tech Lead review (iteration {i})", tags=["pipeline", "tech_lead"])
        review = _unwrap(await app.call(
            f"{NODE_ID}.run_tech_lead",
            prd=prd,
            repo_path=repo_path,
            artifacts_dir=artifacts_dir,
            revision_number=i,
            model=tech_lead_model,
            permission_mode=permission_mode,
            ai_provider=ai_provider,
            workspace_manifest=workspace_manifest,
        ), "run_tech_lead")
        if review["approved"]:
            break
        if i < max_review_iterations:
            app.note(f"Architecture revision {i + 1}", tags=["pipeline", "revision"])
            architecture_snapshot = _snapshot_architecture_before_revision(
                architecture_path
            )
            try:
                revised_arch = _unwrap(await app.call(
                    f"{NODE_ID}.run_architect",
                    prd=prd,
                    repo_path=repo_path,
                    artifacts_dir=artifacts_dir,
                    feedback=review["feedback"],
                    model=architect_model,
                    permission_mode=permission_mode,
                    ai_provider=ai_provider,
                    workspace_manifest=workspace_manifest,
                ), "run_architect (revision)")
            except (FatalHarnessError, ExecutionCancelledError):
                raise
            except Exception as exc:
                _restore_architecture_after_failed_revision(
                    architecture_path, architecture_snapshot
                )
                revision_error = str(exc)[:500]
                app.note(
                    "Architecture revision did not complete; keeping the last "
                    f"completed architecture: {revision_error}",
                    tags=["pipeline", "revision", "degraded"],
                )
                break
            else:
                arch = revised_arch

    # Force-approve if we exhausted iterations
    assert review is not None
    if revision_error is not None:
        review = ReviewResult(
            approved=True,
            feedback=review["feedback"],
            scope_issues=review.get("scope_issues", []),
            complexity_assessment=review.get("complexity_assessment", "appropriate"),
            summary=(
                review["summary"]
                + " [auto-approved: architecture revision did not complete: "
                f"{revision_error}]"
            ),
        ).model_dump()
    elif not review["approved"]:
        review = ReviewResult(
            approved=True,
            feedback=review["feedback"],
            scope_issues=review.get("scope_issues", []),
            complexity_assessment=review.get("complexity_assessment", "appropriate"),
            summary=review["summary"] + " [auto-approved after max iterations]",
        ).model_dump()

    # 4. Sprint planner decomposes into issues
    app.note("Phase 4: Sprint Planner", tags=["pipeline", "sprint_planner"])
    sprint_result = _unwrap(await app.call(
        f"{NODE_ID}.run_sprint_planner",
        prd=prd,
        architecture=arch,
        repo_path=repo_path,
        artifacts_dir=artifacts_dir,
        model=sprint_planner_model,
        permission_mode=permission_mode,
        ai_provider=ai_provider,
        workspace_manifest=workspace_manifest,
    ), "run_sprint_planner")
    issues = sprint_result["issues"]
    rationale = sprint_result["rationale"]

    # 5. Compute parallel execution levels & assign sequence numbers BEFORE issue writing
    levels = _compute_levels(issues)
    issues = _assign_sequence_numbers(issues, levels)
    file_conflicts = _validate_file_conflicts(issues, levels)

    # 4b. Parallel issue writing (issues now have sequence_number set)
    issues_dir = os.path.join(base, "plan", "issues")
    prd_path = os.path.join(base, "plan", "prd.md")
    os.makedirs(issues_dir, exist_ok=True)

    prd_summary_str = prd.get("validated_description", "")
    prd_ac = prd.get("acceptance_criteria", [])
    if prd_ac:
        prd_summary_str += "\n\nAcceptance Criteria:\n" + "\n".join(f"- {c}" for c in prd_ac)

    app.note(
        f"Phase 4b: Writing {len(issues)} issue files in parallel "
        f"(max {max_concurrent_issue_writers} at a time)",
        tags=["pipeline", "issue_writers"],
    )
    writer_tasks = []
    for issue in issues:
        siblings = [
            {"name": i["name"], "title": i.get("title", ""), "provides": i.get("provides", [])}
            for i in issues if i["name"] != issue["name"]
        ]
        writer_tasks.append(app.call(
            f"{NODE_ID}.run_issue_writer",
            issue=issue,
            prd_summary=prd_summary_str,
            architecture_summary=arch.get("summary", ""),
            issues_dir=issues_dir,
            repo_path=repo_path,
            prd_path=prd_path,
            architecture_path=architecture_path,
            sibling_issues=siblings,
            model=issue_writer_model,
            permission_mode=permission_mode,
            ai_provider=ai_provider,
            workspace_manifest=workspace_manifest,
        ))
    writer_results = await gather_bounded(
        writer_tasks, max_concurrent_issue_writers,
    )

    succeeded = sum(1 for r in writer_results if isinstance(r, dict) and r.get("success"))
    failed = len(writer_results) - succeeded
    app.note(
        f"Issue writers complete: {succeeded} succeeded, {failed} failed",
        tags=["pipeline", "issue_writers", "complete"],
    )

    # 6. Write rationale to disk
    rationale_path = os.path.join(base, "rationale.md")
    with open(rationale_path, "w", encoding="utf-8") as f:
        f.write(rationale)

    app.note("Pipeline complete", tags=["pipeline", "complete"])

    return PlanResult(
        prd=prd,
        architecture=arch,
        review=review,
        issues=issues,
        levels=levels,
        file_conflicts=file_conflicts,
        artifacts_dir=base,
        rationale=rationale,
    ).model_dump()


@app.reasoner()
async def execute(
    plan_result: dict,
    repo_path: str,
    execute_fn_target: str = "",
    config: dict | None = None,
    git_config: dict | None = None,
    resume: bool = False,
    build_id: str = "",
    workspace_manifest: dict | None = None,
) -> dict:
    """Execute a planned DAG with self-healing replanning. Input plan_result
    comes from a prior plan call — not a hand-written object; prefer build
    unless you are resuming a custom pipeline.

    Deliberately not tagged ``entrypoint`` (see ``swe_af.surface``); the first
    paragraph is published as the reasoner description, so keep the plan_result
    warning inside it.

    Args:
        plan_result: Output from the ``plan`` reasoner.
        repo_path: Path to the target repository.
        execute_fn_target: Optional remote agent target (e.g. "coder-agent.code_issue").
            If empty, uses the built-in coding loop (coder → QA/review → synthesizer).
        config: ExecutionConfig overrides as a dict.
        git_config: Optional git configuration from ``run_git_init``. Enables
            branch-per-issue workflow when provided.
        resume: If True, attempt to resume from a checkpoint file.
        workspace_manifest: Optional WorkspaceManifest.model_dump() for multi-repo builds.
            None for single-repo builds (backward compat). When provided, enables
            per-repo git init and merger dispatch.
    """
    from swe_af.execution.dag_executor import run_dag
    from swe_af.execution.schemas import ExecutionConfig

    effective_config = dict(config) if config else {}
    exec_config = ExecutionConfig(**effective_config) if effective_config else ExecutionConfig()

    if execute_fn_target:
        # External coder agent (existing path)
        async def execute_fn(issue, dag_state):
            return await app.call(
                execute_fn_target,
                issue=issue,
                repo_path=dag_state.repo_path,
            )
    else:
        # Built-in coding loop — dag_executor will use call_fn + coding_loop
        execute_fn = None

    state = await run_dag(
        plan_result=plan_result,
        repo_path=repo_path,
        execute_fn=execute_fn,
        config=exec_config,
        note_fn=app.note,
        call_fn=app.call,
        node_id=NODE_ID,
        git_config=git_config,
        resume=resume,
        build_id=build_id,
        workspace_manifest=workspace_manifest,
    )
    return state.model_dump()


@app.reasoner(tags=[TAG_ENTRYPOINT])
async def resolve(
    pr_url: str,
    pr_number: int,
    repo_url: str,
    head_branch: str,
    base_branch: str = "main",
    ci_failures: list[dict] | None = None,
    review_comments: list[dict] | None = None,
    goal: str = "",
    additional_context: str = "",
    config: dict | None = None,
) -> dict:
    """Update an existing PR: merge base, fix CI, address review comments, push.

    ``goal`` is an optional free-form instruction from the caller (e.g. a
    user comment on the PR asking for a specific change). When non-empty it
    is rendered as the primary task in the resolver agent's prompt, with
    CI failures and review comments treated as secondary work to fold in.
    When empty the prompt is unchanged from the comments-and-CI-only flow.

    Single-repo only (v1) — no multi-repo workspace, no forked-PR support.
    Caller is expected to pass the PR's own head_branch (within the same
    repo as ``repo_url``); SWE-AF will check it out, merge ``base_branch``
    into it (always merge, never rebase), hand the working tree to the
    PR-resolver agent, push, run the CI fix loop, and post brief replies +
    resolve threads for every addressed review comment.

    Returns a dict with shape::

        {
            "pr_url": str,
            "pr_number": int,
            "head_branch": str,
            "base_branch": str,
            "merge_state": "clean" | "merged" | "conflict" | "skipped",
            "resolve_result": <PRResolveResult>,
            "ci_gate": {...} | None,
            "thread_replies": [{"comment_id", "thread_id", "replied", "resolved"}, ...],
            "summary": str,
            "success": bool,
        }
    """
    ci_failures = ci_failures or []
    review_comments = review_comments or []
    cfg = BuildConfig(**config) if config else BuildConfig()
    cfg.enable_github_pr = False  # the PR already exists — never create

    if not pr_number or not head_branch or not repo_url or not pr_url:
        raise ValueError(
            "resolve requires non-empty pr_url, pr_number, repo_url, head_branch"
        )

    build_id = uuid.uuid4().hex[:8]
    repo_name = _repo_name_from_url(repo_url)
    repo_path = os.path.join(_workspace_root(), f"{repo_name}-resolve-{build_id}")

    app.note(
        f"Resolve starting (build_id={build_id}) — PR #{pr_number}",
        tags=["resolve", "start"],
    )

    # ---- 1. Clone -----------------------------------------------------------
    # Parent-only: git clone creates the leaf itself; pre-creating it makes git
    # refuse it as "already exists and is not an empty directory" on Windows
    # (issue #107).
    os.makedirs(os.path.dirname(repo_path) or ".", exist_ok=True)
    clone = subprocess.run(
        ["git", "clone", repo_url, repo_path],
        capture_output=True, text=True,
    )
    if clone.returncode != 0:
        err = clone.stderr.strip()
        app.note(
            f"Resolve clone failed: {err}",
            tags=["resolve", "clone", "error"],
        )
        raise RuntimeError(f"git clone failed: {err}")

    # ---- 2. Fetch PR head + checkout ---------------------------------------
    fetch_pr = subprocess.run(
        ["git", "fetch", "origin", f"pull/{pr_number}/head:{head_branch}"],
        cwd=repo_path, capture_output=True, text=True,
    )
    if fetch_pr.returncode != 0:
        # Fallback: branch may already be a regular ref on origin (same-repo PR).
        fetch_branch = subprocess.run(
            ["git", "fetch", "origin", f"{head_branch}:{head_branch}"],
            cwd=repo_path, capture_output=True, text=True,
        )
        if fetch_branch.returncode != 0:
            err = (fetch_pr.stderr + "\n" + fetch_branch.stderr).strip()
            app.note(
                f"Resolve fetch PR head failed: {err}",
                tags=["resolve", "fetch", "error"],
            )
            raise RuntimeError(f"git fetch PR head failed: {err}")

    checkout = subprocess.run(
        ["git", "checkout", head_branch],
        cwd=repo_path, capture_output=True, text=True,
    )
    if checkout.returncode != 0:
        err = checkout.stderr.strip()
        app.note(
            f"Resolve checkout failed: {err}",
            tags=["resolve", "checkout", "error"],
        )
        raise RuntimeError(f"git checkout {head_branch} failed: {err}")

    # Configure committer identity for any merge / commit we make in this
    # workspace. Without this, `git commit` errors on a fresh clone in the
    # SWE-AF container. Match the existing run_github_pr / repo_finalize
    # convention (a bot identity).
    for key, value in (
        ("user.email", os.getenv("SWE_AF_GIT_EMAIL", "swe-af@users.noreply.github.com")),
        ("user.name", os.getenv("SWE_AF_GIT_NAME", "SWE-AF")),
    ):
        subprocess.run(
            ["git", "config", key, value],
            cwd=repo_path, capture_output=True, text=True,
        )

    # ---- 3. Merge base into head (always merge, never rebase) --------------
    merge_state, conflicted_files = _attempt_base_merge(
        repo_path=repo_path,
        base_branch=base_branch,
    )
    app.note(
        f"Resolve merge state: {merge_state}"
        + (f" ({len(conflicted_files)} conflict(s))" if conflicted_files else ""),
        tags=["resolve", "merge", merge_state],
    )

    # ---- 4. Run the PR resolver agent --------------------------------------
    resolved_models = cfg.resolved_models()
    # Prefer the ci_fixer slot (sized for code-fix tasks); fall back to coder
    # if not configured.
    resolver_model = (
        resolved_models.get("ci_fixer_model")
        or resolved_models.get("coder_model")
        or "sonnet"
    )

    resolve_result = _unwrap(await app.call(
        f"{NODE_ID}.run_pr_resolver",
        repo_path=repo_path,
        pr_number=pr_number,
        pr_url=pr_url,
        head_branch=head_branch,
        base_branch=base_branch,
        merge_state=merge_state,
        conflicted_files=conflicted_files,
        failed_checks=ci_failures,
        review_comments=review_comments,
        goal=goal,
        additional_context=additional_context,
        model=resolver_model,
        permission_mode=cfg.permission_mode,
        ai_provider=cfg.ai_provider,
    ), "run_pr_resolver")

    # ---- 5. Ensure push happened (agent may have skipped on failure) -------
    pushed = bool(resolve_result.get("pushed"))
    if not pushed and resolve_result.get("commit_shas"):
        # Agent committed but didn't push — push for it.
        push = subprocess.run(
            ["git", "push", "origin", head_branch],
            cwd=repo_path, capture_output=True, text=True,
        )
        if push.returncode == 0:
            pushed = True
            resolve_result["pushed"] = True
            app.note(
                f"Resolve: pushed agent's commits to {head_branch}",
                tags=["resolve", "push"],
            )
        else:
            app.note(
                f"Resolve push failed: {push.stderr.strip()}",
                tags=["resolve", "push", "error"],
            )

    # Capture the new HEAD SHA after push so the CI watcher can anchor
    # verdicts to this specific commit. Without an anchor, the first
    # `gh pr checks` poll can return the PREVIOUS HEAD's lingering
    # conclusive check states (passed/failed) and short-circuit the
    # verdict before GitHub Actions has registered the new run.
    head_sha = ""
    sha_proc = subprocess.run(
        ["git", "rev-parse", "HEAD"],
        cwd=repo_path, capture_output=True, text=True,
    )
    if sha_proc.returncode == 0:
        head_sha = sha_proc.stdout.strip()

    # ---- 6. Post-push CI watch + fix loop ----------------------------------
    ci_gate: dict | None = None
    if pushed and cfg.check_ci:
        # Startup grace: GitHub Actions takes a few seconds to register a
        # new workflow run after the push lands. Polling immediately races
        # that registration. Sleeping `ci_startup_grace_seconds` first
        # significantly reduces the chance the first poll sees the previous
        # HEAD's stale state and lines up the SHA-anchored watcher with
        # checks that actually belong to this push.
        if cfg.ci_startup_grace_seconds > 0:
            app.note(
                f"CI gate: waiting {cfg.ci_startup_grace_seconds}s for "
                f"GitHub Actions to register the new run",
                tags=["resolve", "ci_gate", "grace"],
            )
            await asyncio.sleep(cfg.ci_startup_grace_seconds)
        try:
            ci_gate = await _run_ci_gate(
                repo_path=repo_path,
                pr_number=pr_number,
                pr_url=pr_url,
                integration_branch=head_branch,
                base_branch=base_branch,
                cfg=cfg,
                resolved_models=resolved_models,
                goal=f"Resolve PR #{pr_number}",
                completed_issues=[],
                head_sha=head_sha,
            )
        except Exception as e:
            app.note(
                f"Resolve CI gate errored (non-fatal): {e}",
                tags=["resolve", "ci_gate", "error"],
            )

    # ---- 7. Reply + resolveReviewThread for addressed comments -------------
    addressed = [
        c for c in resolve_result.get("addressed_comments", [])
        if c.get("addressed")
    ]
    thread_replies: list[dict] = []
    if addressed:
        thread_replies = await _post_thread_replies_and_resolve(
            repo_path=repo_path,
            pr_number=pr_number,
            addressed=addressed,
        )

    # ---- 8. Workspace cleanup (non-blocking) -------------------------------
    try:
        import shutil
        shutil.rmtree(repo_path, ignore_errors=True)
    except Exception:
        pass

    success = bool(resolve_result.get("fixed") and pushed)
    summary = (
        f"PR #{pr_number}: merge={merge_state}, "
        f"{len(resolve_result.get('files_changed', []))} file(s) changed, "
        f"{sum(1 for c in addressed)}/{len(resolve_result.get('addressed_comments', []))} comment(s) addressed"
        + (f", CI={ci_gate.get('final_status', 'n/a')}" if ci_gate else "")
    )

    app.note(
        f"Resolve {'succeeded' if success else 'completed with issues'}: {summary}",
        tags=["resolve", "complete"],
    )

    return {
        "pr_url": pr_url,
        "pr_number": pr_number,
        "head_branch": head_branch,
        "base_branch": base_branch,
        "merge_state": merge_state,
        "resolve_result": resolve_result,
        "ci_gate": ci_gate,
        "thread_replies": thread_replies,
        "summary": summary,
        "success": success,
    }


def _attempt_base_merge(*, repo_path: str, base_branch: str) -> tuple[str, list[str]]:
    """Fetch ``base_branch`` and merge it into the current branch.

    Returns ``(merge_state, conflicted_files)`` where ``merge_state`` is one of
    "clean" (already up to date), "merged" (merge succeeded), "conflict" (merge
    in progress with unresolved conflicts), or "skipped" (couldn't fetch base).

    Always uses ``git merge`` — never rebase — to preserve PR history.
    """
    fetch = subprocess.run(
        ["git", "fetch", "origin", base_branch],
        cwd=repo_path, capture_output=True, text=True,
    )
    if fetch.returncode != 0:
        return "skipped", []

    # Already up to date? — check if base is an ancestor of HEAD.
    ancestor = subprocess.run(
        ["git", "merge-base", "--is-ancestor", f"origin/{base_branch}", "HEAD"],
        cwd=repo_path, capture_output=True, text=True,
    )
    if ancestor.returncode == 0:
        return "clean", []

    merge = subprocess.run(
        ["git", "merge", "--no-edit", "--no-ff", f"origin/{base_branch}"],
        cwd=repo_path, capture_output=True, text=True,
    )
    if merge.returncode == 0:
        return "merged", []

    # Merge produced conflicts — list them and leave the merge in progress
    # for the resolver agent to finish.
    diff = subprocess.run(
        ["git", "diff", "--name-only", "--diff-filter=U"],
        cwd=repo_path, capture_output=True, text=True,
    )
    conflicted = [
        line.strip() for line in diff.stdout.splitlines() if line.strip()
    ]
    return "conflict", conflicted


async def _post_thread_replies_and_resolve(
    *,
    repo_path: str,
    pr_number: int,
    addressed: list[dict],
) -> list[dict]:
    """Post a brief reply and resolve the thread for each addressed comment.

    Uses the ``gh`` CLI (authenticated via GH_TOKEN in the SWE-AF container)
    so the GraphQL ``resolveReviewThread`` mutation runs under the same
    identity as the push. Replies are short — the agent's ``note`` field is
    used verbatim, capped at 500 chars to keep PR conversations tidy.

    Returns one entry per addressed comment with the outcome of both the
    reply post and the thread resolution. Failures are non-fatal — the
    push has already landed, so the PR is in a good state regardless.
    """
    results: list[dict] = []
    for entry in addressed:
        comment_id = int(entry.get("comment_id") or 0)
        thread_id = (entry.get("thread_id") or "").strip()
        note = (entry.get("note") or "Addressed.").strip()[:500] or "Addressed."

        replied = False
        resolved = False
        reply_error = ""
        resolve_error = ""

        # Inline review-thread reply (REST). Skipped for non-review comments
        # (comment_id == 0), e.g. PR conversation comments — those don't have
        # a per-line thread to reply on; the orchestrator's status comment
        # carries the response.
        if comment_id:
            reply_path = (
                f"repos/:owner/:repo/pulls/{pr_number}/comments/{comment_id}/replies"
            )
            reply = subprocess.run(
                [
                    "gh", "api", "-X", "POST", reply_path,
                    "-f", f"body={note}",
                ],
                cwd=repo_path, capture_output=True, text=True,
            )
            if reply.returncode == 0:
                replied = True
            else:
                reply_error = reply.stderr.strip()[:300]

        # Thread resolution (GraphQL). Skipped when no thread id is known.
        if thread_id:
            mutation = (
                "mutation($id:ID!){resolveReviewThread(input:{threadId:$id})"
                "{thread{isResolved}}}"
            )
            res = subprocess.run(
                [
                    "gh", "api", "graphql",
                    "-f", f"query={mutation}",
                    "-f", f"id={thread_id}",
                ],
                cwd=repo_path, capture_output=True, text=True,
            )
            if res.returncode == 0:
                resolved = True
            else:
                resolve_error = res.stderr.strip()[:300]

        results.append({
            "comment_id": comment_id,
            "thread_id": thread_id,
            "replied": replied,
            "resolved": resolved,
            "reply_error": reply_error,
            "resolve_error": resolve_error,
        })
    return results


@app.reasoner(tags=[TAG_ENTRYPOINT])
async def resume_build(
    repo_path: str,
    artifacts_dir: str = ".artifacts",
    config: dict | None = None,
    git_config: dict | None = None,
) -> dict:
    """Resume a crashed build from the last checkpoint.

    Loads the plan result from artifacts and calls execute with resume=True.
    """
    import json

    base = os.path.join(os.path.abspath(repo_path), artifacts_dir)

    # Reconstruct plan_result from saved artifacts
    plan_path = os.path.join(base, "execution", "checkpoint.json")
    if not os.path.exists(plan_path):
        raise RuntimeError(
            f"No checkpoint found at {plan_path}. Cannot resume."
        )

    # Load the original plan artifacts to reconstruct plan_result
    prd_path = os.path.join(base, "plan", "prd.md")
    arch_path = os.path.join(base, "plan", "architecture.md")
    rationale_path = os.path.join(base, "rationale.md")

    # We need the plan_result dict — reconstruct from checkpoint's DAGState
    with open(plan_path, "r") as f:
        checkpoint = json.load(f)

    plan_result = {
        "prd": {},  # Not needed for resume — DAGState has summaries
        "architecture": {},
        "review": {},
        "issues": checkpoint.get("all_issues", []),
        "levels": checkpoint.get("levels", []),
        "file_conflicts": [],
        "artifacts_dir": checkpoint.get("artifacts_dir", base),
        "rationale": checkpoint.get("original_plan_summary", ""),
    }

    app.note("Resuming build from checkpoint", tags=["build", "resume"])

    result = await app.call(
        f"{NODE_ID}.execute",
        plan_result=plan_result,
        repo_path=repo_path,
        config=config,
        git_config=git_config,
        resume=True,
    )

    return result


def main():
    """Entry point for ``python -m swe_af`` and the ``swe-af`` console script."""
    # Don't hardcode the port: the AgentField control plane assigns a free port
    # per launch and passes it via the PORT env var, then polls readiness on
    # that port. The SDK's Agent.run() reads PORT when no port is given (and
    # auto-selects a free port when run standalone), so leaving it unset is what
    # lets `af run` work. Passing port=8003 bound the wrong port and made the
    # control plane's readiness check time out ("did not become ready").
    app.run(host="0.0.0.0")


if __name__ == "__main__":
    main()
