// Package config ports the SWE-AF configuration models (BuildConfig,
// ExecutionConfig, FastBuildConfig) together with their V2 validators and the
// runtime/model resolution logic, from swe_af/execution/schemas.py and
// swe_af/fast/schemas.py (design §4.7, §6).
//
// Environment variables are read via os.Getenv at call time (not cached at
// package init) so that tests using t.Setenv and deployers changing env after
// import see the current value — matching the Python functions which read
// os.getenv on every call.
package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/Agent-Field/SWE-AF/go/internal/runtimex"
)

// ---------------------------------------------------------------------------
// Role → model field mapping (ROLE_TO_MODEL_FIELD, ordered)
// ---------------------------------------------------------------------------

// roleModelPair preserves the exact insertion order of Python's
// ROLE_TO_MODEL_FIELD dict so derived orderings (ALL_MODEL_FIELDS, legacy hint
// lists, resolution iteration) are byte-identical.
type roleModelPair struct {
	Role  string
	Field string
}

// roleModelPairs ports ROLE_TO_MODEL_FIELD (17 roles) preserving order.
var roleModelPairs = []roleModelPair{
	{"pm", "pm_model"},
	{"architect", "architect_model"},
	{"tech_lead", "tech_lead_model"},
	{"sprint_planner", "sprint_planner_model"},
	{"coder", "coder_model"},
	{"qa", "qa_model"},
	{"code_reviewer", "code_reviewer_model"},
	{"qa_synthesizer", "qa_synthesizer_model"},
	{"replan", "replan_model"},
	{"retry_advisor", "retry_advisor_model"},
	{"issue_writer", "issue_writer_model"},
	{"issue_advisor", "issue_advisor_model"},
	{"verifier", "verifier_model"},
	{"git", "git_model"},
	{"merger", "merger_model"},
	{"integration_tester", "integration_tester_model"},
	{"ci_fixer", "ci_fixer_model"},
}

// RoleToModelField maps a role key to its internal *_model field name.
var RoleToModelField = func() map[string]string {
	m := make(map[string]string, len(roleModelPairs))
	for _, p := range roleModelPairs {
		m[p.Role] = p.Field
	}
	return m
}()

// modelFieldToRole is the inverse of RoleToModelField.
var modelFieldToRole = func() map[string]string {
	m := make(map[string]string, len(roleModelPairs))
	for _, p := range roleModelPairs {
		m[p.Field] = p.Role
	}
	return m
}()

// AllModelFields is the ordered list of internal *_model field names
// (ports ALL_MODEL_FIELDS).
var AllModelFields = func() []string {
	fields := make([]string, len(roleModelPairs))
	for i, p := range roleModelPairs {
		fields[i] = p.Field
	}
	return fields
}()

// allowedModelKeys ports _ALLOWED_MODEL_KEYS = MODEL_ROLE_KEYS | {"default"}.
var allowedModelKeys = func() map[string]struct{} {
	m := make(map[string]struct{}, len(roleModelPairs)+1)
	for _, p := range roleModelPairs {
		m[p.Role] = struct{}{}
	}
	m["default"] = struct{}{}
	return m
}()

// modelTiers ports MODEL_TIERS (ordered).
var modelTiers = []string{"low", "med", "high"}

// RoleToTier ports ROLE_TO_TIER: capability tier per role. "high" =
// planning-heavy reasoning, "med" = coding/review/QA work, "low" = mechanical
// transformation. Each tier can be pointed at a model via its env var (see
// tierModelEnvVars).
var RoleToTier = map[string]string{
	"pm":                 "high",
	"architect":          "high",
	"tech_lead":          "high",
	"replan":             "high",
	"sprint_planner":     "med",
	"coder":              "med",
	"qa":                 "med",
	"code_reviewer":      "med",
	"retry_advisor":      "med",
	"issue_writer":       "med",
	"issue_advisor":      "med",
	"verifier":           "med",
	"merger":             "med",
	"integration_tester": "med",
	"ci_fixer":           "med",
	"qa_synthesizer":     "low",
	"git":                "low",
}

// tierModelEnvVars ports TIER_MODEL_ENV_VARS (tier → env var).
var tierModelEnvVars = map[string]string{
	"low":  "SWE_MODEL_LOW",
	"med":  "SWE_MODEL_MED",
	"high": "SWE_MODEL_HIGH",
}

// ---------------------------------------------------------------------------
// Model default strings
// ---------------------------------------------------------------------------

const (
	// Codex model defaults are auth-mode dependent (see codexDefaultModel).
	codexAPIKeyModel  = "gpt-5.3-codex" // OpenAI API-key auth (api_key mode)
	codexChatGPTModel = "gpt-5.5"       // ChatGPT-account auth (-codex blocked)

	// Default model for the OpenRouter-backed runtimes (aforge, open_code) —
	// both the auto-selected OpenRouter path (see openRouterOnlyEnv) and an
	// explicit SWE_DEFAULT_RUNTIME resolve here, so opting in explicitly
	// never silently swaps the model.
	openRouterAutoDefaultModel = "openrouter/deepseek/deepseek-v4-flash-0731"

	// Default model for the auto-selected Infron path (see infronOnlyEnv).
	// Infron is OpenAI-compatible and serves the standard <provider>/<model>
	// ids, so this is the existing gateway default with the prefix swapped.
	infronAutoDefaultModel = "infron/deepseek/deepseek-v4-flash-0731"

	// Default model for the auto-selected Runcrate path (see runcrateOnlyEnv).
	// Runcrate is OpenAI-compatible and serves open-weight models under their
	// Hugging Face <organization>/<model> ids, behind the runcrate/ prefix.
	runcrateAutoDefaultModel = "runcrate/deepseek-ai/DeepSeek-V4.1-Flash"

	// Default model for the auto-selected Cheaper Inference path (see
	// cheaperInferenceOnlyEnv). Cheaper Inference is OpenAI-compatible and
	// serves bare model ids, so the auto default is the provider prefix plus a
	// bare id.
	cheaperInferenceAutoDefaultModel = "cheaperinference/gpt-5.4-mini"

	// Default model for the auto-selected TrustedRouter path (see
	// trustedRouterOnlyEnv). TrustedRouter is OpenAI-compatible and serves the
	// standard <provider>/<model> ids, so this is the existing gateway default
	// with the prefix swapped.
	trustedRouterAutoDefaultModel = "trustedrouter/deepseek/deepseek-v4-flash-0731"
)

// runtimeBaseModels ports _RUNTIME_BASE_MODELS[runtime] as a fresh copy for the
// given runtime, or nil if the runtime is unknown. claude_code is all "sonnet"
// except qa_synthesizer_model="haiku"; aforge and open_code are all
// openRouterAutoDefaultModel (v4-flash-0731); codex is all the API-key model
// (adjusted for auth mode by ResolveRuntimeModels).
func runtimeBaseModels(runtime string) map[string]string {
	base := make(map[string]string, len(AllModelFields))
	switch runtime {
	case "aforge":
		for _, field := range AllModelFields {
			base[field] = openRouterAutoDefaultModel
		}
	case "claude_code":
		for _, field := range AllModelFields {
			base[field] = "sonnet"
		}
		base["qa_synthesizer_model"] = "haiku"
	case "open_code":
		for _, field := range AllModelFields {
			base[field] = openRouterAutoDefaultModel
		}
	case "codex":
		for _, field := range AllModelFields {
			base[field] = codexAPIKeyModel
		}
	default:
		return nil
	}
	return base
}

// ---------------------------------------------------------------------------
// Environment-driven resolution (read os.Getenv at call time)
// ---------------------------------------------------------------------------

func envStripped(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}

// openRouterOnlyEnv ports _openrouter_only_env: whether the deployer implicitly
// chose the OpenRouter runtime (no explicit SWE_DEFAULT_RUNTIME, but an
// OpenRouter key present). An Anthropic key alongside it no longer vetoes the
// choice — OpenRouter wins, and SWE_DEFAULT_RUNTIME=claude_code is the opt-out.
func openRouterOnlyEnv() bool {
	if envStripped("SWE_DEFAULT_RUNTIME") != "" {
		return false
	}
	return envStripped("OPENROUTER_API_KEY") != ""
}

// infronOnlyEnv ports _infron_only_env: whether the deployer implicitly chose
// the Infron gateway (no explicit SWE_DEFAULT_RUNTIME, no Anthropic key, no
// other gateway key, but an Infron key present). A gateway key that was already
// honored before Infron existed keeps precedence, so adding an Infron key never
// silently reroutes an existing deployment.
func infronOnlyEnv() bool {
	if envStripped("SWE_DEFAULT_RUNTIME") != "" {
		return false
	}
	if envStripped("ANTHROPIC_API_KEY") != "" {
		return false
	}
	if envStripped("OPENROUTER_API_KEY") != "" {
		return false
	}
	return envStripped("INFRON_API_KEY") != ""
}

// runcrateOnlyEnv ports _runcrate_only_env: whether the deployer implicitly
// chose the Runcrate gateway (no explicit SWE_DEFAULT_RUNTIME, no Anthropic key,
// no other gateway key, but a Runcrate key present). A gateway key that was
// already honored before Runcrate existed keeps precedence, so adding a
// Runcrate key never silently reroutes an existing deployment.
func runcrateOnlyEnv() bool {
	if envStripped("SWE_DEFAULT_RUNTIME") != "" {
		return false
	}
	if envStripped("ANTHROPIC_API_KEY") != "" {
		return false
	}
	if envStripped("OPENROUTER_API_KEY") != "" {
		return false
	}
	if envStripped("INFRON_API_KEY") != "" {
		return false
	}
	return envStripped("RUNCRATE_API_KEY") != ""
}

// cheaperInferenceOnlyEnv ports _cheaperinference_only_env: whether the deployer
// implicitly chose the Cheaper Inference gateway (no explicit
// SWE_DEFAULT_RUNTIME, no Anthropic key, no other gateway key, but a Cheaper
// Inference key present). A gateway key that was already honored before Cheaper
// Inference existed keeps precedence, so adding a Cheaper Inference key never
// silently reroutes an existing deployment.
func cheaperInferenceOnlyEnv() bool {
	if envStripped("SWE_DEFAULT_RUNTIME") != "" {
		return false
	}
	if envStripped("ANTHROPIC_API_KEY") != "" {
		return false
	}
	if envStripped("OPENROUTER_API_KEY") != "" {
		return false
	}
	if envStripped("INFRON_API_KEY") != "" {
		return false
	}
	if envStripped("RUNCRATE_API_KEY") != "" {
		return false
	}
	return envStripped("CHEAPERINFERENCE_API_KEY") != ""
}

// trustedRouterOnlyEnv ports _trustedrouter_only_env: whether the deployer
// implicitly chose the TrustedRouter gateway (no explicit SWE_DEFAULT_RUNTIME,
// no Anthropic key, no other gateway key, but a TrustedRouter key present). A
// gateway key that was already honored before TrustedRouter existed keeps
// precedence, so adding a TrustedRouter key never silently reroutes an existing
// deployment.
func trustedRouterOnlyEnv() bool {
	if envStripped("SWE_DEFAULT_RUNTIME") != "" {
		return false
	}
	if envStripped("ANTHROPIC_API_KEY") != "" {
		return false
	}
	if envStripped("OPENROUTER_API_KEY") != "" {
		return false
	}
	if envStripped("INFRON_API_KEY") != "" {
		return false
	}
	if envStripped("RUNCRATE_API_KEY") != "" {
		return false
	}
	if envStripped("CHEAPERINFERENCE_API_KEY") != "" {
		return false
	}
	return envStripped("TRUSTEDROUTER_API_KEY") != ""
}

// DefaultRuntime ports _default_runtime, honoring SWE_DEFAULT_RUNTIME.
// When unset, auto-selects aforge with an OpenRouter key, open_code with only
// an Infron, Runcrate, Cheaper Inference or TrustedRouter key, otherwise claude_code.
// An invalid env value falls back to claude_code.
//
// The aforge default requires an AgentField Go SDK whose harness.BuildProvider
// knows the "aforge" provider (agentfield#905). go.mod pins sdk/go v0.1.130,
// which carries it — see go/README.md § Docker.
func DefaultRuntime() string {
	value := envStripped("SWE_DEFAULT_RUNTIME")
	if value == "" {
		if openRouterOnlyEnv() {
			return "aforge"
		}
		if infronOnlyEnv() {
			return "open_code"
		}
		if runcrateOnlyEnv() {
			return "open_code"
		}
		if cheaperInferenceOnlyEnv() {
			return "open_code"
		}
		if trustedRouterOnlyEnv() {
			return "open_code"
		}
		return "claude_code"
	}
	for _, rv := range runtimex.RuntimeValues {
		if value == rv {
			return value
		}
	}
	return "claude_code"
}

// codexUsesChatGPTAuth ports _codex_uses_chatgpt_auth. api_key → false,
// chatgpt → true, auto (default) → true iff OPENAI_API_KEY is unset/empty.
func codexUsesChatGPTAuth() bool {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("SWE_CODEX_AUTH_MODE")))
	if mode == "" {
		mode = "auto"
	}
	if mode == "api_key" {
		return false
	}
	if mode == "chatgpt" {
		return true
	}
	// auto
	return envStripped("OPENAI_API_KEY") == ""
}

// codexDefaultModel ports _codex_default_model: the base codex model for the
// active auth mode.
func codexDefaultModel() string {
	if codexUsesChatGPTAuth() {
		return codexChatGPTModel
	}
	return codexAPIKeyModel
}

// defaultModelEnvVars ports _DEFAULT_MODEL_ENV_VARS (cascade order).
var defaultModelEnvVars = []string{"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}

// defaultModelFromEnv ports _default_model_from_env: first non-empty (stripped)
// of SWE_DEFAULT_MODEL → AI_MODEL → HARNESS_MODEL, else "" (meaning None).
//
// HARNESS_MODEL is an OpenCode-ecosystem variable — it also feeds OpenCode's
// small_model via config interpolation, and the Docker image bakes a default
// value precisely so that interpolation always has one — so it is consulted
// only for the open_code runtime. Letting it steer claude_code / codex pushed
// the image's baked openrouter/… id into CLIs that cannot consume it.
func defaultModelFromEnv(runtime string) string {
	for _, v := range defaultModelEnvVars {
		if v == "HARNESS_MODEL" && runtime != "open_code" {
			continue
		}
		if value := envStripped(v); value != "" {
			return value
		}
	}
	return ""
}

// tierModelsFromEnv ports _tier_models_from_env: tier → model id for each
// SWE_MODEL_<TIER> env var that is set. Lets the deployer point each role
// class at a different model without enumerating every role (see RoleToTier).
// Only tiers whose env var is non-empty (stripped) appear in the result; unset
// tiers fall through to the lower precedence layers in ResolveRuntimeModels.
func tierModelsFromEnv() map[string]string {
	tiers := make(map[string]string, len(tierModelEnvVars))
	for tier, v := range tierModelEnvVars {
		if value := envStripped(v); value != "" {
			tiers[tier] = value
		}
	}
	return tiers
}

// DefaultPlanningModel resolves the high-tier PM model for the selected runtime.
// Omitting the runtime uses deployment auto-selection, matching Python's
// _default_planning_model. Explicit runtime overrides must select that runtime's
// model family as well as its harness provider.
func DefaultPlanningModel(runtime ...string) string {
	model, err := DefaultRoleModel("pm", runtime...)
	if err != nil {
		// Invalid providers are rejected by the harness adapter mapping.
		return "sonnet"
	}
	return model
}

// DefaultRoleModel resolves the configured call-time default for one role.
// It uses the same runtime base, environment cascade, and tier precedence as
// ResolveRuntimeModels, without introducing a separate direct-call policy.
// An explicit runtime takes precedence over deployment auto-selection.
func DefaultRoleModel(role string, runtime ...string) (string, error) {
	field, ok := RoleToModelField[role]
	if !ok {
		return "", fmt.Errorf("unknown role %s", pyRepr(role))
	}
	selected := DefaultRuntime()
	if len(runtime) > 0 && runtime[0] != "" {
		selected = runtime[0]
	}
	selected, err := runtimex.NormalizeRuntimeProvider(selected)
	if err != nil {
		return "", err
	}
	resolved, err := ResolveRuntimeModels(selected, nil, []string{field})
	if err != nil {
		return "", err
	}
	return resolved[field], nil
}

// ---------------------------------------------------------------------------
// Flat-model validation + resolution
// ---------------------------------------------------------------------------

// validateFlatModels ports _validate_flat_models: nil → empty; unknown keys →
// verbatim "Unknown model keys" error.
func validateFlatModels(models map[string]string) (map[string]string, error) {
	if models == nil {
		return map[string]string{}, nil
	}
	var unknown []string
	for k := range models {
		if _, ok := allowedModelKeys[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sortStrings(unknown)
		reprs := make([]string, len(unknown))
		for i, k := range unknown {
			reprs[i] = pyRepr(k)
		}
		valid := sortedAllowedModelKeys()
		return nil, fmt.Errorf(
			"Unknown model keys: %s. Valid keys: %s",
			strings.Join(reprs, ", "),
			strings.Join(valid, ", "),
		)
	}
	return models, nil
}

// sortedAllowedModelKeys returns the allowed model keys sorted alphabetically
// (for error messages) — ports ', '.join(sorted(_ALLOWED_MODEL_KEYS)).
func sortedAllowedModelKeys() []string {
	keys := make([]string, 0, len(allowedModelKeys))
	for k := range allowedModelKeys {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

// ResolveRuntimeModels ports resolve_runtime_models. Resolution order (lowest →
// highest precedence): runtime base defaults → env cascade → tier env vars
// (SWE_MODEL_LOW / SWE_MODEL_MED / SWE_MODEL_HIGH, each applying to the roles
// in its tier, see RoleToTier) → models["default"] → models["<role>"].
// fieldNames nil defaults to AllModelFields.
func ResolveRuntimeModels(runtime string, models map[string]string, fieldNames []string) (map[string]string, error) {
	if fieldNames == nil {
		fieldNames = AllModelFields
	}

	base := runtimeBaseModels(runtime)
	if base == nil {
		return nil, fmt.Errorf(
			"Unsupported runtime %s. Valid runtimes: %s",
			pyRepr(runtime),
			strings.Join(runtimeValuesSlice(), ", "),
		)
	}

	flatModels, err := validateFlatModels(models)
	if err != nil {
		return nil, err
	}

	if runtime == "codex" {
		codexModel := codexDefaultModel()
		for field := range base {
			base[field] = codexModel
		}
	} else if runtime == "open_code" && openRouterOnlyEnv() {
		for field := range base {
			base[field] = openRouterAutoDefaultModel
		}
	} else if runtime == "open_code" && infronOnlyEnv() {
		for field := range base {
			base[field] = infronAutoDefaultModel
		}
	} else if runtime == "open_code" && runcrateOnlyEnv() {
		for field := range base {
			base[field] = runcrateAutoDefaultModel
		}
	} else if runtime == "open_code" && cheaperInferenceOnlyEnv() {
		for field := range base {
			base[field] = cheaperInferenceAutoDefaultModel
		}
	} else if runtime == "open_code" && trustedRouterOnlyEnv() {
		for field := range base {
			base[field] = trustedRouterAutoDefaultModel
		}
	}

	resolved := make(map[string]string, len(fieldNames))
	for _, field := range fieldNames {
		resolved[field] = base[field]
	}

	if envDefault := defaultModelFromEnv(runtime); envDefault != "" {
		for _, field := range fieldNames {
			resolved[field] = envDefault
		}
	}

	if tierModels := tierModelsFromEnv(); len(tierModels) > 0 {
		for _, field := range fieldNames {
			tier := RoleToTier[modelFieldToRole[field]]
			if model, ok := tierModels[tier]; ok {
				resolved[field] = model
			}
		}
	}

	if defaultModel, ok := flatModels["default"]; ok && defaultModel != "" {
		for _, field := range fieldNames {
			resolved[field] = defaultModel
		}
	}

	for role, modelName := range flatModels {
		if role == "default" {
			continue
		}
		field := RoleToModelField[role]
		if _, present := resolved[field]; present {
			resolved[field] = modelName
		}
	}

	return resolved, nil
}

// runtimeValuesSlice returns RUNTIME_VALUES as a slice in canonical order.
func runtimeValuesSlice() []string {
	return runtimex.RuntimeValues[:]
}

// runtimeToProvider ports _runtime_to_provider = runtime_to_harness_provider.
func runtimeToProvider(runtime string) string {
	provider, err := runtimex.RuntimeToHarnessProvider(runtime)
	if err != nil {
		return ""
	}
	return provider
}
