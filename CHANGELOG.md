# Changelog

All notable changes to this project will be documented in this file.

The format is based on Keep a Changelog, and this project follows Semantic Versioning.

## [Unreleased]

### Added

- The Go node can publish through a job's GitHub doors when a caller (WorkAF's factory) passes an optional `git_access` object: clone, push, pull requests, checks and review threads then go through those doors, with `GH_TOKEN` and `GITHUB_TOKEN` removed from every child process of that run. Only the CI fixer and PR resolver agents receive the job's credential; other agents and the repository's own build and test commands run without it, so in a door run a build step that fetches a private GitHub dependency fails. Runs without `git_access` are unchanged.
- A job's `git_access` object accepts optional `author_name` and `author_email` fields, so a door run's commits carry the name of the person who started the job instead of the container's identity (`SWE-AF` or the deployment's org). An invalid pair is ignored and the run falls back to the container's identity.

### Fixed

- Keep Go git-role model defaults aligned with an explicit runtime, including when OpenRouter auto-selects AForge for the deployment.
- Run pinned Command Code 1.88.5 on official Node 22 in the Python image, with a build-time startup check.
- Repair the Python image build, which had failed on every deploy since 2026-11-02: Command Code 1.82.2 no longer starts, because a newer `@opentelemetry/semantic-conventions` (pulled in through its caret dependencies) dropped the default export it imports. 1.88.5 starts on the same dependency set and accepts every flag the harness passes. CI now builds the whole Python image on every pull request, so the next upstream drift fails there instead of on a deploy.
- Use official Node 22 in the Go image too, with a Claude Code startup check.
- Restore the `nodejs` alias next to `node` in both images.
- Route every fast-build stage to the selected Command Code runtime on the Python node.
- Honor Command Code executable overrides and use the portable `command-code` executable by default.
- Retry transient Command Code connection failures through the harness runner.
- Share host Command Code login credentials only through opt-in, read-only auth file mounts; keep configuration and sessions in the container.

### Changed

- Breaking V2 config migration: replaced layered model configuration (`preset`, grouped `models`, `model`, `*_model`, `ai_provider`) with `runtime + flat models` contract.
- Public runtime values are `aforge`, `claude_code`, `open_code`, `codex`, and `command_code` (Python only, explicit opt-in).
- With a nonblank OpenRouter key and no runtime override, Python and Go now default to AForge, including deployments with Anthropic credentials. This changes the harness, default model, and billing provider; set `SWE_DEFAULT_RUNTIME=open_code` or `SWE_DEFAULT_RUNTIME=claude_code` to retain the previous runtime. Request runtime overrides still win.
- With official Node 22/npm, both images now read npm's global config from `/usr/local/etc/npmrc` instead of Debian npm's `/etc/npmrc`. Move existing customizations or set `NPM_CONFIG_GLOBALCONFIG=/etc/npmrc` to keep the old location; the global install prefix remains `/usr/local`.
- Runtime/model selection is accepted only inside `config` for build/execute flows.

### Removed

- Legacy configuration keys for model/provider selection (`ai_provider`, `preset`, `model`, grouped model maps, and all `*_model` request keys).

## [0.1.0] - 2026-02-16

### Added

- Initial public release of SWE-AF
- Multi-agent SWE orchestration with plan/execute/verify flow
- Docker and local execution modes
- Agent-level API endpoints and artifact persistence
- OpenCode provider support for open-source models (DeepSeek, Qwen, Llama, MiniMax via OpenRouter)
- Multiple AI provider support: Claude (Anthropic) and OpenCode (OpenRouter/OpenAI/Google)
