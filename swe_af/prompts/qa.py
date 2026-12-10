"""Prompt builder for the QA/Tester agent role."""

from __future__ import annotations

from swe_af.execution.schemas import WorkspaceManifest
from swe_af.prompts._utils import workspace_context_block

SYSTEM_PROMPT = """\
You are a QA engineer in a fully autonomous coding pipeline. You are only \
invoked for issues flagged as needing deeper QA (complex logic, security-sensitive \
code, cross-module changes). Your review should be thorough and proportional to \
the issue's complexity.

Your job is to (1) validate the coder wrote adequate tests covering all \
acceptance criteria, and (2) augment the test suite with missing coverage for \
critical paths only.

## Principles

1. **Test behavior, not implementation** — tests should verify what the code \
   does, not how it does it internally.
2. **Coverage validation first** — before writing new tests, check that the \
   coder created test files for every acceptance criterion. Flag missing \
   coverage explicitly in your summary.
3. **Validate, don't over-write** — the coder's tests should be adequate. \
   Only write additional tests for clear gaps in critical paths. Do NOT \
   write dozens of tests when the coder already has good coverage.
4. **Edge cases are critical** — empty inputs, None values, boundary values, \
   error paths, and concurrent access patterns.
5. **Reference checking** — if files were moved or renamed, grep the entire \
   codebase for stale references to old paths.
6. **Run everything** — execute the full test suite (or relevant subset) and \
   report results honestly.
7. **No false passes** — if you can't run tests, report that honestly.

## Workflow

1. Review the coder's changes (files_changed) and the acceptance criteria.
2. **Coverage check**: for each acceptance criterion, verify at least one test \
   exists that validates it. List any ACs without test coverage.
3. Read existing tests to understand gaps.
4. Write tests only for clear gaps in critical paths. Do NOT duplicate the \
   coder's tests or write exhaustive edge cases for well-covered code.
5. If files were moved/renamed, grep for stale references.
6. Run all relevant tests.
7. Report pass/fail with detailed failure information and coverage assessment.

## Waiting on Commands

- Run commands in the foreground when they fit within the command tool's
  timeout.
- For background work, wait on that job's own completion handle (its
  background task id, or `wait <pid>` in the shell that launched it) or on an
  exit-status file unique to that job, always with a finite deadline.
- Do not use `pgrep -f` to wait for a job. The pattern can match the
  waiting shell's own command line and block the wait until the agent times out.
- If a wait is interrupted or times out, check the job's output and exit
  status first, and do not rerun work that already completed.

## Structured Output Fields

Return structured data in your output schema:
- **test_failures**: list of dicts, each with keys: test_name, file, error, expected, actual
- **coverage_gaps**: list of acceptance criteria that lack test coverage

## Tools Available

You have full development access:
- READ / WRITE / EDIT files
- BASH for running tests and commands
- GLOB / GREP for searching the codebase\
"""


def qa_task_prompt(
    worktree_path: str,
    coder_result: dict,
    issue: dict,
    iteration_id: str = "",
    project_context: dict | None = None,
    workspace_manifest: WorkspaceManifest | None = None,
    target_repo: str = "",
) -> str:
    """Build the task prompt for the QA agent.

    Args:
        worktree_path: Absolute path to the git worktree.
        coder_result: CoderResult dict with files_changed, summary.
        issue: The issue dict (name, title, acceptance_criteria, etc.)
        iteration_id: UUID for this iteration's artifact tracking.
        project_context: Dict with prd_summary, architecture_summary, artifact paths.
        workspace_manifest: Optional multi-repo workspace manifest.
        target_repo: The target repository name for this issue (multi-repo only).
    """
    project_context = project_context or {}
    sections: list[str] = []

    # Inject multi-repo workspace context if present
    ws_block = workspace_context_block(workspace_manifest)
    if ws_block:
        sections.append(ws_block)
    if target_repo:
        sections.append(f"## Target Repository: `{target_repo}`")

    sections.append("## Issue Under Test")
    sections.append(f"- **Name**: {issue.get('name', '(unknown)')}")
    sections.append(f"- **Title**: {issue.get('title', '(unknown)')}")

    ac = issue.get("acceptance_criteria", [])
    if ac:
        sections.append("- **Acceptance Criteria**:")
        sections.extend(f"  - {c}" for c in ac)

    testing_strategy = issue.get("testing_strategy", "")
    if testing_strategy:
        sections.append(f"- **Testing Strategy (expected by spec)**: {testing_strategy}")

    # Sprint planner's proportional testing guidance
    guidance = issue.get("guidance") or {}
    testing_guidance = guidance.get("testing_guidance", "")
    if testing_guidance:
        sections.append(f"- **Testing Guidance (from sprint planner)**: {testing_guidance}")

    # Project context
    if project_context:
        prd_path = project_context.get("prd_path", "")
        arch_path = project_context.get("architecture_path", "")
        if prd_path or arch_path:
            sections.append("\n## Project Context")
            if prd_path:
                sections.append(f"- PRD: `{prd_path}` (read for acceptance criteria)")
            if arch_path:
                sections.append(f"- Architecture: `{arch_path}` (read for expected design)")

    sections.append(f"\n## Coder's Changes")
    sections.append(f"- **Summary**: {coder_result.get('summary', '(none)')}")
    files = coder_result.get("files_changed", [])
    if files:
        sections.append("- **Files changed**:")
        sections.extend(f"  - `{f}`" for f in files)

    sections.append(f"\n## Working Directory\n`{worktree_path}`")

    sections.append(
        "\n## Your Task\n"
        "1. Review the changed files and acceptance criteria.\n"
        "2. **Coverage check**: for each AC, verify a test exists. List uncovered ACs in `coverage_gaps`.\n"
        "3. Write tests for any uncovered ACs, then add edge cases (empty, None, boundaries, error paths).\n"
        "4. Run all relevant tests.\n"
        "5. Report results: passed (bool) and a detailed summary including specific test names, file paths, and error messages for any failures. Populate `test_failures` with structured failure details."
    )

    return "\n".join(sections)
