// Package node is the wiring wave (T6.2): it constructs the shared *agent.Agent
// from the environment and registers every reasoner by its exact Python name so
// the Go node is byte-compatible with the Python swe-planner / swe-fast nodes.
//
// node.go owns agent construction (env -> agent.Config, mirroring app.py:51-59 /
// fast/app.py:24-31) and the cross-cutting seam wiring the orchestrators need:
// the pause-surface provider (orch.SetPauserProvider) backed by the *agent.Agent
// (which pauses via agent.Pause — webhook-resumed), and the hax REST client
// resolved from the environment. register.go owns the per-reasoner registration.
package node

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Field/agentfield/sdk/go/agent"
	"github.com/Agent-Field/agentfield/sdk/go/ai"

	"github.com/Agent-Field/SWE-AF/go/internal/envelope"
	"github.com/Agent-Field/SWE-AF/go/internal/furrow"
	"github.com/Agent-Field/SWE-AF/go/internal/hitl"
	"github.com/Agent-Field/SWE-AF/go/internal/orch"
	"github.com/Agent-Field/SWE-AF/go/internal/workspace"
)

// Node bundles the constructed agent with the resolved environment config and
// the collaborators the registration wave threads into every reasoner's Deps.
type Node struct {
	// App is the SDK agent. It satisfies every role/orch/fast dependency
	// interface directly (Harness, AI, Note, Call), so the Deps built in
	// register.go point their fields at it.
	App *agent.Agent

	// NodeID is the resolved node id (NODE_ID env, or the per-binary default).
	NodeID string

	// AgentFieldServer is the control-plane base URL (AGENTFIELD_SERVER).
	AgentFieldServer string

	// Token is the control-plane bearer token (AGENTFIELD_API_KEY). Mirrors the
	// Go SDK's own client, which sends AGENTFIELD_API_KEY as Authorization:
	// Bearer (agent.go:593), so the approval client below authenticates the same
	// way the agent does.
	Token string

	// Furrow is the node-wide workspace mirror and registry. It is nil when the
	// helper binary is unavailable, which is a normal feature-discovery result.
	Furrow furrow.Attacher

	// hax is the hax REST client, nil when HAX_API_KEY is unset (HITL disabled,
	// mirroring build_hax_client_from_env() returning None).
	hax *hitl.HaxClient

	// registered records every reasoner name passed through regHandler — the
	// single registration path — so the parity test can assert the exact
	// surface. RegisterReasoner is a pure insert keyed by name, so this slice
	// equals the agent's reasoner set (the test also guards against duplicates).
	registered []string

	// meta records the resolved discovery metadata of every reasoner passed
	// through regHandler, keyed by name. The SDK keeps its own reasoner map
	// unexported, so this is the only way the surface tests can assert what a
	// caller actually sees on the control plane.
	meta map[string]ReasonerMeta
}

// ReasonerMeta is the discovery-facing metadata a reasoner registers with: the
// tags and the description `af ls` and GET /api/v1/discovery/capabilities show
// a caller deciding which reasoner to invoke.
type ReasonerMeta struct {
	Tags        []string
	Description string
	InputSchema json.RawMessage
}

// RegisteredNames returns a copy of the reasoner names registered on this node,
// in registration order. Used by the parity test to assert the surface exactly
// matches the Python node.
func (n *Node) RegisteredNames() []string {
	return append([]string(nil), n.registered...)
}

// RegisteredMeta returns a copy of the registration metadata keyed by reasoner
// name. Used by the surface tests to assert the entrypoint tagging and the
// internal-stage markers a discovering caller routes on.
func (n *Node) RegisteredMeta() map[string]ReasonerMeta {
	out := make(map[string]ReasonerMeta, len(n.meta))
	for name, m := range n.meta {
		m.Tags = append([]string(nil), m.Tags...)
		m.InputSchema = append(json.RawMessage(nil), m.InputSchema...)
		out[name] = m
	}
	return out
}

// BuildAgent constructs the SWE-AF agent from the environment exactly as the
// Python entry points do (app.py:51-59 / fast/app.py:24-31):
//
//   - NODE_ID           default defaultNodeID ("swe-planner" / "swe-fast")
//   - AGENTFIELD_SERVER default "http://localhost:8080"
//   - AGENTFIELD_API_KEY -> Config.Token (bearer)
//   - PORT              default defaultPort ("8005" / "8006") -> ListenAddress
//   - AGENT_CALLBACK_URL -> Config.PublicURL — the base URL the node registers
//     with the control plane. The Python SDK reads the same env var
//     (agent_server.py:758) before defaulting to localhost; without it a
//     containerized node registers http://localhost:<port> and the CP cannot
//     route execute calls back to it (found by the T7.2 functional tests).
//     Unset -> the SDK's localhost default, matching Python.
//   - Version           "1.0.0"
//   - description       the per-node description string
//
// It also wires the orchestrator pause seam (orch.SetPauserProvider) so the
// plan-approval gate can pause via the control plane. Register the reasoners
// with RegisterPlanner / RegisterFast.
func BuildAgent(defaultNodeID, defaultPort, description string) (*Node, error) {
	nodeID := envOr("NODE_ID", defaultNodeID)
	server := envOr("AGENTFIELD_SERVER", "http://localhost:8080")
	token := os.Getenv("AGENTFIELD_API_KEY")
	port := envOr("PORT", defaultPort)

	cfg := agent.Config{
		NodeID:        nodeID,
		Version:       "1.0.0",
		AgentFieldURL: server,
		Token:         token,
		ListenAddress: ":" + port,
		// PublicURL: the callback base URL the CP uses to reach this node.
		// AGENT_CALLBACK_URL mirrors the Python SDK's env var of the same name
		// (agent_server.py:758); when unset the SDK defaults to
		// http://localhost:<port>, which is correct only outside containers.
		PublicURL: os.Getenv("AGENT_CALLBACK_URL"),
		// The Go SDK sends no node-level description in its registration payload
		// (unlike the Python Agent(description=...)); AppDescription is the CLI
		// help string, the closest home for the Python description. It does not
		// enable CLI mode (no reasoner sets WithCLI), so Run still serves.
		CLIConfig: &agent.CLIConfig{AppDescription: description},
	}

	// Enable the direct-LLM path (run_qa_synthesizer, the Go equivalent of
	// Python's router.ai) when the environment supplies a usable AI config. An
	// absent or invalid key leaves AIConfig nil so the agent still constructs and
	// the synthesizer falls back deterministically — without this the LLM branch
	// was unreachable (agent.AI returns "AI not configured").
	cfg.AIConfig = resolveAIConfig()

	app, err := agent.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("create agent %q: %w", nodeID, err)
	}

	n := &Node{
		App:              app,
		NodeID:           nodeID,
		AgentFieldServer: server,
		Token:            token,
		hax:              hitl.BuildHaxClientFromEnv(),
	}
	n.Furrow = buildFurrowManager()

	// Wire the orchestrator pause seam once: the plan-approval gate pauses the
	// execution through this provider. The *agent.Agent satisfies hitl.Pauser
	// via its Pause method (webhook-resumed — no polling); the request-scoped
	// ApprovalRequest is ignored, as a single process-wide agent serves every
	// execution.
	orch.SetPauserProvider(func(orch.ApprovalRequest) hitl.Pauser {
		return n.App
	})

	return n, nil
}

func buildFurrowManager() furrow.Attacher {
	bin, err := furrow.ResolveBin()
	if err != nil {
		log.Printf("DEBUG furrow unavailable: %v", err)
		return nil
	}
	storeRoot, remotesRoot := furrowRoots()
	if err := os.Setenv("FURROW_DATA_DIR", storeRoot); err != nil {
		log.Printf("DEBUG furrow unavailable: set FURROW_DATA_DIR: %v", err)
		return nil
	}
	m := furrow.New(furrow.Options{
		Bin:         bin,
		StoreRoot:   storeRoot,
		RemotesRoot: remotesRoot,
		PublicAddr:  os.Getenv(furrow.EnvPublicAddr),
	})
	if !m.Enabled() {
		return nil
	}
	// furrowd is a best-effort sidecar. Its supervisor is silent unless the
	// manager, public-address, and binary gates are all open.
	supervisor := furrow.NewSupervisor(m)
	m.SetTransportHealth(supervisor.Healthy)
	supervisor.Start(context.Background())
	maxAge := time.Duration(envInt64("SWE_FURROW_TTL_HOURS", 72)) * time.Hour
	maxBytes := envInt64("SWE_FURROW_MAX_GB", 20) * 1024 * 1024 * 1024
	go sweepFurrow(m, maxAge, maxBytes)
	return m
}

func furrowRoots() (string, string) {
	storeDefault := filepath.Join(workspace.Root(), ".furrow-store")
	remotesDefault := filepath.Join(workspace.Root(), ".furrow-remotes")
	if home := os.Getenv("AGENTFIELD_HOME"); home != "" {
		storeDefault = filepath.Join(home, "furrow", "store")
		remotesDefault = filepath.Join(home, "furrow", "remotes")
	}
	return envOr("SWE_FURROW_DATA_DIR", storeDefault), envOr("SWE_FURROW_REMOTES_ROOT", remotesDefault)
}

func sweepFurrow(m *furrow.Manager, maxAge time.Duration, maxBytes int64) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		removed, err := m.Sweep(maxAge, maxBytes)
		if err != nil {
			log.Printf("furrow sweep: %v", err)
			continue
		}
		if removed > 0 {
			log.Printf("furrow sweep removed %d workspace(s)", removed)
		}
	}
}

func envInt64(key string, def int64) int64 {
	value, err := strconv.ParseInt(os.Getenv(key), 10, 64)
	if err != nil || value < 0 {
		return def
	}
	return value
}

// newCallFn returns the app.Call + envelope-unwrap closure injected into the
// coding loop, the DAG executor and the fast pipeline. It is structurally
// identical to coding.CallFn and fast.CallFn (both func(ctx, target, kwargs)
// (map[string]any, error)), so a single closure satisfies both. The unwrap
// label is the reasoner segment after the final dot — matching orch.NewCallFn.
func newCallFn(app *agent.Agent) func(context.Context, string, map[string]any) (map[string]any, error) {
	return func(ctx context.Context, target string, kwargs map[string]any) (map[string]any, error) {
		raw, err := app.Call(ctx, target, kwargs)
		if err != nil {
			return nil, err
		}
		label := target
		if i := strings.LastIndex(target, "."); i >= 0 {
			label = target[i+1:]
		}
		return envelope.UnwrapCallResult(raw, label)
	}
}

// resolveAIConfig returns ai.DefaultConfig() when it validates (an OPENAI_API_KEY
// or OPENROUTER_API_KEY is set), else nil. Returning nil — rather than a broken
// config — keeps node startup working with no key: the QA-synthesizer LLM branch
// is simply disabled and its deterministic fallback runs instead.
func resolveAIConfig() *ai.Config {
	if c := ai.DefaultConfig(); c.Validate() == nil {
		return c
	}
	return nil
}

// envOr returns the value of key, or def when the env var is unset or empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
