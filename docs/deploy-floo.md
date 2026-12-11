# Deploy SWE-AF on Floo

Floo is a platform agents use to build and run production web apps: hosting, managed Postgres, auth, scheduled jobs, and storage, all managed through its MCP server and API. This guide deploys the same stack as the Railway path (SWE-AF + AgentField control plane + PostgreSQL) as Floo services, using the same Dockerfile and the same environment variables as `docker-compose.yml`.

## Services

Create three things in one Floo project:

| Floo service | Source | Notes |
|---|---|---|
| `swe-agent` | This repo (`floo.toml`, root `Dockerfile`) | Runs `python -m swe_af` on port `8003`, health check `/health` |
| `control-plane` | `agentfield/control-plane:latest` image | Listens on `8080`; set `AGENTFIELD_HTTP_ADDR=0.0.0.0:8080` and `AGENTFIELD_STORAGE_MODE=local` |
| Postgres | Floo managed Postgres | Replaces the throwaway `build-db` service from `docker-compose.yml` |

## Deploy with an agent

Connect your agent to the Floo MCP server and ask it to deploy this repo:

- Server: `https://api.getfloo.com/mcp` (Streamable HTTP)
- Auth: `Authorization: Bearer <your Floo API key>` (env var `FLOO_KEY`)
- Docs: https://getfloo.com/docs/guides/mcp

The agent creates the two services above plus the managed Postgres database, sets the environment variables below as Floo secrets, and deploys. `floo.toml` at the repo root carries the build and deploy settings for `swe-agent` (Dockerfile build, start command, `/health` health check, restart on failure), mirroring `railway.toml`.

## Environment variables

Set these on the `swe-agent` service. Exactly **one** LLM provider key is required, same as Railway:

- `OPENROUTER_API_KEY` — recommended, simplest. One key, 200+ models; auto-selects the AForge runtime.
- *Alternative:* `ANTHROPIC_API_KEY`, or `CLAUDE_CODE_OAUTH_TOKEN`, to run the `claude_code` runtime instead.

Wiring between services:

- `AGENTFIELD_SERVER` — the control plane service URL (in place of `http://control-plane:8080` from Compose)
- `AGENT_CALLBACK_URL` — the public `swe-agent` URL, so the control plane can call back
- `NODE_ID=swe-planner`
- `PORT=8003`
- `DATABASE_URL_TEST` — the Floo Postgres connection string, for DB-dependent build-time integration checks

Optional:

- `GH_TOKEN` — GitHub personal access token with `repo` scope. Needed only to clone private repos, push branches, and open pull requests.

## Trigger a build

Once deployed, trigger a build against the control plane service:

```bash
curl -X POST https://<control-plane>.<your-floo-domain>/api/v1/execute/async/swe-planner.build \
  -H "Content-Type: application/json" \
  -H "X-API-Key: this-is-a-secret" \
  -d '{"input": {"goal": "Add JWT auth", "repo_url": "https://github.com/user/my-repo"}}'
```

## Notes

- Runtime and model selection rules are identical to Docker and Railway: see the environment variable tables in [deployment notes](deployment.md). In particular, gateway-only deployments (Infron, Runcrate, Cheaper Inference) still need `HARNESS_MODEL` set to a matching model id.
- Logs for both services are available in Floo alongside the deploy history, so a failed health check on `/health` can be diagnosed without shell access to the host.
