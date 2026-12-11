# Deployment Guide

This guide covers deploying SWE-AF on a new server, including prerequisites, known issues, and quick-start instructions.

## Prerequisites

### Software

| Requirement | Minimum Version | Notes |
|---|---|---|
| Docker | 20.10+ | With BuildKit support |
| Docker Compose | 2.0+ | V2 plugin (`docker compose`, not `docker-compose`) |
| Git | 2.30+ | For cloning the repository |

### Environment Variables

Copy `.env.example` to `.env` and configure at least one authentication method:

```bash
cp .env.example .env
```

**Required — authentication for the selected runtime.** `.env.example` ships
with provider keys commented out. Without an explicit runtime, a nonblank
`OPENROUTER_API_KEY` selects `aforge`, even with Anthropic credentials present.
On upgrade this changes existing OpenRouter deployments from OpenCode to
AForge, and mixed OpenRouter/Anthropic deployments from Claude to AForge,
including their default model and billing provider. Set
`SWE_DEFAULT_RUNTIME=open_code` or `SWE_DEFAULT_RUNTIME=claude_code` to retain
the previous runtime. Request `config.runtime` takes precedence over that setting.
Explicit model settings still win; use a model supported by the chosen runtime.

`resume_build` also resolves the runtime from its supplied config or the current
environment; checkpoints do not freeze the original runtime. When resuming a
pre-upgrade build, pass its previous `config.runtime` or set the deployment
override before resuming. Existing explicit runtime configs remain valid.

Railway uses this same Python Dockerfile (`railway.toml`) and the same selection
rules. Set runtime/model overrides in service variables. For host/package
installs, make the AForge executable available before accepting the new default,
or retain the previous runtime explicitly.

| Variable | Purpose |
|---|---|
| `OPENROUTER_API_KEY` | OpenRouter key. Auto-selects `aforge` when no runtime is specified, defaulting every role to `openrouter/deepseek/deepseek-v4-flash-0731`, even alongside an Anthropic key |
| `INFRON_API_KEY` | Infron gateway key. Alone, auto-selects `open_code` on the main path; fast mode needs an explicit `open_code` runtime. In Docker set `HARNESS_MODEL` to an `infron/...` model too |
| `RUNCRATE_API_KEY` | Runcrate key (open-weight models). Alone, auto-selects `open_code` on the main path with `runcrate/deepseek-ai/DeepSeek-V4.1-Flash`; fast mode needs an explicit `open_code` runtime. In Docker set `HARNESS_MODEL` to a `runcrate/...` model too |
| `CHEAPERINFERENCE_API_KEY` | Cheaper Inference key (OpenAI-compatible gateway, bare model ids). Alone, auto-selects `open_code` on the main path with `cheaperinference/gpt-5.4-mini`; fast mode needs an explicit `open_code` runtime. In Docker set `HARNESS_MODEL` to a `cheaperinference/...` model too |
| `ANTHROPIC_API_KEY` | Anthropic API key for Claude models (`claude_code` runtime) |
| `CLAUDE_CODE_OAUTH_TOKEN` | Claude Code subscription token (uses Pro/Max credits) |
| `OPENAI_API_KEY` | OpenAI API key |
| `GOOGLE_API_KEY` | Google Gemini API key |
| `MINIMAX_API_KEY` | MiniMax API key for direct OpenAI- and Anthropic-compatible `open_code` providers |

**For direct MiniMax with the Claude runtime:**

| Variable | Purpose |
|---|---|
| `ANTHROPIC_AUTH_TOKEN` | MiniMax API key used by Claude Code |
| `ANTHROPIC_BASE_URL` | `https://api.minimax.io/anthropic` (global) or `https://api.minimaxi.com/anthropic` (China) |

Unset `ANTHROPIC_API_KEY` and `CLAUDE_CODE_OAUTH_TOKEN` in a deployment that points `ANTHROPIC_BASE_URL` at MiniMax — an Anthropic credential left in the environment can be sent to the non-Anthropic endpoint.

**For Codex CLI runtime:**

| Variable | Purpose |
|---|---|
| `SWE_CODEX_AUTH_MODE` | `auto`, `chatgpt`, or `api_key`; defaults to `auto` in Docker |
| `OPENAI_API_KEY` | Required only when `SWE_CODEX_AUTH_MODE=api_key` |

**Optional:**

| Variable | Purpose | Default |
|---|---|---|
| `GH_TOKEN` | GitHub PAT with `repo` scope — needed only to clone private repos, push branches, and open PRs. Builds on local or public repos work without it | *(none)* |
| `AGENTFIELD_SERVER` | Control plane URL | `http://control-plane:8080` (Docker) |
| `NODE_ID` | Agent node identifier | `swe-planner` |
| `PORT` | Agent listen port | `8003` |
| `SWE_DEFAULT_RUNTIME` | Default runtime: `aforge`, `claude_code`, `open_code`, `codex`, or `command_code` (Python only, explicit opt-in) | auto — `aforge` with OpenRouter, main-path `open_code` with only Infron, Runcrate or Cheaper Inference, else `claude_code`; request runtime wins |
| `SWE_DEFAULT_MODEL` | Default model ID for every role | runtime-specific |

The image registers `MiniMax-M3.1-Flash` first and `MiniMax-M3` second under the direct OpenAI-compatible providers `minimax-global-openai` and `minimax-cn-openai`, and under the Anthropic-compatible OpenCode provider `minimax-anthropic`. Set `ANTHROPIC_BASE_URL` to either regional `/anthropic` URL shown above; the provider configuration appends `/v1`. Use the regional OpenAI base URLs `https://api.minimax.io/v1` and `https://api.minimaxi.com/v1`; keep the external Anthropic base URL exactly as shown without appending `/v1`.

`ANTHROPIC_BASE_URL` is process-wide, so one deployment cannot route Claude and MiniMax Anthropic-compatible traffic to different endpoints.

### Package Versions

| Package | Minimum Version | Notes |
|---|---|---|
| `agentfield` | 0.1.130+ | Python SDK with the AForge provider and environment/timeout support |
| `claude-agent-sdk` | 0.1.20 (pinned) | Claude runtime |
| AForge CLI | v0.1.0 | Included and checksum-verified in Docker; host/package installs need `aforge` on `PATH` or `AFORGE_BIN` |
| opencode CLI | 1.4+ | Only if using `open_code` runtime (see Known Issues) |
| Codex CLI | latest | Installed in the Docker image; required on host only to run `codex login` for ChatGPT subscription auth |

## Quick Start

### Full Stack (control plane + agent)

```bash
git clone https://github.com/Agent-Field/SWE-AF
cd SWE-AF
cp .env.example .env   # configure authentication and any runtime override
docker compose up -d
```

This starts:
- **control-plane** on `:8080` — AgentField orchestration server
- **swe-agent** on `:8003` — SWE-AF full pipeline (`swe-planner` node)
- **swe-fast** on `:8004` — SWE-AF fast mode (`swe-fast` node)

To use Codex with a ChatGPT subscription, run `codex login` on the host before starting Docker and leave `OPENAI_API_KEY` unset for this process. The compose files mount `~/.codex` into both agent containers. To use OpenAI API billing instead, set `SWE_CODEX_AUTH_MODE=api_key` and `OPENAI_API_KEY`.

Both Python and Go images use official Node 22/npm, with `node` and its `nodejs` alias in `/usr/local/bin`. npm's global configuration now lives at `/usr/local/etc/npmrc`, replacing Debian npm's `/etc/npmrc`; migrate custom config mounts/files there or set `NPM_CONFIG_GLOBALCONFIG=/etc/npmrc` to retain the old location. The global install prefix remains `/usr/local`. Scripts that hardcode `/usr/bin/node` should use `/usr/local/bin/node` or `/usr/bin/env node`.

To use Command Code on the Python node, install Node 22+ and `npm install -g command-code@1.88.5` on the host, run `command-code login`, and select `runtime: "command_code"`. Start with `docker compose -f docker-compose.yml -f docker-compose.commandcode.yml up -d` to share the host login with both Python agent services. For a host control plane, use `docker compose -f docker-compose.local.yml -f docker-compose.commandcode.local.yml up -d`. The Go node does not support `command_code`.

The overlays require an existing `~/.commandcode/auth.json` and mount only that file read-only. Normal Compose startup exposes no Command Code host files. The container can write its own configuration and sessions under `/root/.commandcode`; host settings, MCP servers, skills, file history, and transcripts are not imported. For BYOK, supply a dedicated `providers.json` at `/root/.commandcode/providers.json` using a read-only file mount or container configuration, with the provider's required environment variables. Credentials that need refreshing must be refreshed on the host; recreate containers if the host replaces the auth file.

Command Code runs with `--trust` and defaults to `--yolo`, allowing writes and shell commands. Set `permission_mode: "plan"` for read-only planning. This runtime does not enforce the SDK's per-call `tools` allowlist; permissions are governed by the CLI's permission mode.

Use a dedicated login with only the access needed for these builds. An agent with shell access can read the mounted auth file and subprocess environment. CLI events, final text, and error diagnostics are returned to callers and may be saved in build logs, so tool output containing credentials can reach those outputs. A read-only mount protects the host file from modification; it does not hide its contents from the agent. Avoid mounting your entire host `~/.commandcode` directory.

### Agent Only (connect to existing control plane)

If you already have an AgentField control plane running:

```bash
git clone https://github.com/Agent-Field/SWE-AF
cd SWE-AF
cp .env.example .env   # uncomment exactly ONE provider key

# Set AGENTFIELD_SERVER in .env to your control plane URL
docker compose -f docker-compose.local.yml up -d
```

### Verify Deployment

```bash
# Check agent health
curl http://localhost:8003/health

# Check control plane (full stack only)
curl http://localhost:8080/api/v1/health
```

## Known Issues and Fixes

### `/workspaces` read-only filesystem error

**Symptom:**
```
[Errno 30] Read-only file system: '/workspaces'
```

**Root cause:** The `/workspaces` directory was not pre-created in the Docker image. When Docker mounts a named volume, it creates the directory as root with restrictive permissions.

**Fix:** This is fixed in the current Dockerfile. If you're using an older image, rebuild:
```bash
docker compose build --no-cache
```

The fix adds `RUN mkdir -p /workspaces && chmod 777 /workspaces` to the Dockerfile before the volume mount point.

**Ref:** [#46](https://github.com/Agent-Field/SWE-AF/issues/46)

### `Product manager failed to produce a valid PRD` with `open_code` runtime

**Symptom:** Builds using the `open_code` runtime fail at the Product Manager step with a generic error. The agent completes in a few seconds (too fast for real work).

**Root cause:** opencode CLI v1.4+ changed its CLI interface:
- `-p` (prompt) flag was removed — prompt is now a positional arg to the `run` subcommand
- `-c` now means `--continue` (resume session), not project directory

**Fix:** Upgrade the `agentfield` Python SDK to a version that includes the opencode v1.4+ compatibility fix:
```bash
pip install --upgrade agentfield
```

**Ref:** [#45](https://github.com/Agent-Field/SWE-AF/issues/45)

### Fatal API errors silently retry

**Symptom:** Build with exhausted credits or invalid API key retries multiple times before failing with a misleading error (e.g., "Product manager failed to produce a valid PRD").

**Root cause:** Non-retryable API errors (credit exhaustion, invalid key) were not distinguished from transient errors, causing all retry layers to fire.

**Fix:** This is fixed in the current version. Upgrade to get `FatalHarnessError` detection that immediately aborts on:
- Credit balance too low
- Invalid API key
- Authentication failed
- Account disabled
- Quota exceeded

**Ref:** [#49](https://github.com/Agent-Field/SWE-AF/issues/49)

### Parallel builds cross-contamination

**Symptom:** Running two builds simultaneously for the same repository causes agents to receive input from the wrong build.

**Root cause:** Both builds cloned to the same workspace path (`/workspaces/<repo-name>`), sharing git state and artifacts.

**Fix:** This is fixed in the current version. Each build now gets an isolated workspace: `/workspaces/<repo-name>-<build_id>`.

**Ref:** [#43](https://github.com/Agent-Field/SWE-AF/issues/43)

## Scaling

### Long-running builds

A single `swe-planner.plan` or `swe-planner.execute` reasoner call runs an
entire build phase. `swe-fast.build` runs the whole fast pipeline in one call.
The Python nodes use the AgentField SDK's 2-hour default reasoner timeout and
6-hour ceiling. If a build is still making progress when it hits that timeout,
set both variables in the node's environment and restart the node. For Docker
Compose, set them in `.env` and recreate the affected services. This example
sets a 12-hour budget:

```dotenv
AGENTFIELD_ASYNC_MAX_EXECUTION_TIMEOUT=43200
AGENTFIELD_ASYNC_DEFAULT_EXECUTION_TIMEOUT=43200
```

These settings apply to the entire Python node. Keep the ceiling at least as
high as the default and choose a budget that fits the deployment's runtime and
spending limits.

The per-agent timeout is independent. Planner `build` and `execute` requests
default to 45 minutes per agent on both Python and Go. If a build needs 60
minutes for a single coder or QA call, include this in its request:

```json
{"config": {"agent_timeout_seconds": 3600}}
```

### Multiple concurrent builds

Each build automatically gets an isolated workspace. To run multiple builds concurrently:

```bash
# Scale the agent service
docker compose up --scale swe-agent=3 -d
```

### Resource considerations

Each build clones the target repository and runs multiple LLM calls. Plan for:
- **Disk:** ~500MB per concurrent build (repo clone + artifacts)
- **Memory:** ~512MB per agent container
- **Network:** LLM API calls are the bottleneck, not compute

## Troubleshooting

| Symptom | Check |
|---|---|
| Agent not registering with control plane | Verify `AGENTFIELD_SERVER` is reachable from the container |
| Builds timing out | Check API key validity and credit balance |
| `Reasoner 'execute' timed out after …s of active time` on a build that was still progressing | See [Long-running builds](#long-running-builds) for configuring the Python node's reasoner budget |
| `git clone` failures | Verify `GH_TOKEN` has `repo` scope for private repositories |
| Health check failing | Check container logs: `docker compose logs swe-agent` |
