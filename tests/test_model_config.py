"""Tests for V2 runtime + flat model configuration."""

from __future__ import annotations

import contextlib
import os
import unittest
from unittest import mock

from swe_af.execution.schemas import (
    ALL_MODEL_FIELDS,
    BuildConfig,
    ExecutionConfig,
    ROLE_TO_MODEL_FIELD,
    _CHEAPERINFERENCE_AUTO_DEFAULT_MODEL,
    _INFRON_AUTO_DEFAULT_MODEL,
    _OPENROUTER_AUTO_DEFAULT_MODEL,
    _RUNCRATE_AUTO_DEFAULT_MODEL,
    _TRUSTEDROUTER_AUTO_DEFAULT_MODEL,
    _default_planning_model,
    _default_runtime,
    resolve_runtime_models,
)

# Env vars that steer provider/runtime/model selection. Tests clear them so the
# result never depends on the developer's ambient shell.
_PROVIDER_ENV_KEYS = (
    "ANTHROPIC_API_KEY",
    "OPENROUTER_API_KEY",
    "INFRON_API_KEY",
    "RUNCRATE_API_KEY",
    "CHEAPERINFERENCE_API_KEY",
    "TRUSTEDROUTER_API_KEY",
    "SWE_DEFAULT_RUNTIME",
    "SWE_DEFAULT_MODEL",
    "AI_MODEL",
    "HARNESS_MODEL",
    "SWE_MODEL_LOW",
    "SWE_MODEL_MED",
    "SWE_MODEL_HIGH",
)


@contextlib.contextmanager
def _provider_env(**overrides: str):
    """Run with the provider-selection env vars cleared, then apply overrides."""
    saved = {k: os.environ.get(k) for k in _PROVIDER_ENV_KEYS}
    for k in _PROVIDER_ENV_KEYS:
        os.environ.pop(k, None)
    os.environ.update(overrides)
    try:
        yield
    finally:
        for k in _PROVIDER_ENV_KEYS:
            os.environ.pop(k, None)
            if saved[k] is not None:
                os.environ[k] = saved[k]


class TestDefaultPlanningModel(unittest.TestCase):
    """`_default_planning_model` picks the planning-reasoner model default."""

    def test_claude_env_defaults_to_sonnet(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant"):
            self.assertEqual(_default_planning_model(), "sonnet")

    def test_no_provider_env_defaults_to_sonnet(self) -> None:
        with _provider_env():
            self.assertEqual(_default_planning_model(), "sonnet")

    def test_openrouter_only_defaults_to_openrouter_model(self) -> None:
        with _provider_env(OPENROUTER_API_KEY="sk-or"):
            self.assertEqual(_default_planning_model(), _OPENROUTER_AUTO_DEFAULT_MODEL)

    def test_swe_default_model_wins_over_openrouter_auto(self) -> None:
        with _provider_env(OPENROUTER_API_KEY="sk-or", SWE_DEFAULT_MODEL="openrouter/qwen/qwen3-max"):
            self.assertEqual(_default_planning_model(), "openrouter/qwen/qwen3-max")

    def test_ai_model_cascade_applies(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant", AI_MODEL="opus"):
            self.assertEqual(_default_planning_model(), "opus")


class TestResolveRuntimeModels(unittest.TestCase):
    def test_claude_code_defaults(self) -> None:
        resolved = resolve_runtime_models(runtime="claude_code", models=None)
        for field in ALL_MODEL_FIELDS:
            if field == "qa_synthesizer_model":
                continue
            self.assertEqual(resolved[field], "sonnet")
        self.assertEqual(resolved["qa_synthesizer_model"], "haiku")

    def test_open_code_defaults(self) -> None:
        # No provider env set → the shared open_code base default applies.
        with _provider_env():
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_aforge_defaults(self) -> None:
        resolved = resolve_runtime_models(runtime="aforge", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_models_default_applies_to_all(self) -> None:
        resolved = resolve_runtime_models(
            runtime="claude_code",
            models={"default": "opus"},
        )
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "opus")

    def test_role_override_beats_default(self) -> None:
        resolved = resolve_runtime_models(
            runtime="claude_code",
            models={"default": "sonnet", "coder": "opus"},
        )
        self.assertEqual(resolved["coder_model"], "opus")
        self.assertEqual(resolved["qa_model"], "sonnet")

    def test_invalid_runtime_raises(self) -> None:
        with self.assertRaises(ValueError):
            resolve_runtime_models(runtime="bad_runtime", models=None)

    def test_invalid_model_key_raises(self) -> None:
        with self.assertRaises(ValueError):
            resolve_runtime_models(runtime="claude_code", models={"bad": "opus"})


class TestBuildConfig(unittest.TestCase):
    def test_default_runtime_and_provider(self) -> None:
        cfg = BuildConfig()
        self.assertEqual(cfg.runtime, "claude_code")
        self.assertEqual(cfg.ai_provider, "claude")

    def test_open_code_runtime_provider(self) -> None:
        with _provider_env():
            cfg = BuildConfig(runtime="open_code")
            self.assertEqual(cfg.ai_provider, "opencode")
            resolved = cfg.resolved_models()
        self.assertEqual(resolved["coder_model"], "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_aforge_runtime_provider(self) -> None:
        cfg = BuildConfig(runtime="aforge")
        self.assertEqual(cfg.ai_provider, "aforge")
        self.assertEqual(
            cfg.resolved_models()["coder_model"],
            "openrouter/deepseek/deepseek-v4-flash-0731",
        )


class TestInfronAutoSelection(unittest.TestCase):
    """The Infron gateway mirrors the existing gateway auto-selection path:
    with only an INFRON_API_KEY present, SWE-AF picks open_code and the Infron
    default model. A gateway key already configured keeps precedence."""

    def test_infron_only_auto_selects_open_code(self) -> None:
        with _provider_env(INFRON_API_KEY="sk-inf"):
            self.assertEqual(_default_runtime(), "open_code")

    def test_anthropic_key_keeps_claude_code(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant", INFRON_API_KEY="sk-inf"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_explicit_runtime_overrides_autoselect(self) -> None:
        with _provider_env(INFRON_API_KEY="sk-inf", SWE_DEFAULT_RUNTIME="claude_code"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_auto_infron_defaults_to_deepseek(self) -> None:
        with _provider_env(INFRON_API_KEY="sk-inf"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "infron/deepseek/deepseek-v4-flash-0731")

    def test_explicit_open_code_uses_current_base_default(self) -> None:
        with _provider_env(INFRON_API_KEY="sk-inf", SWE_DEFAULT_RUNTIME="open_code"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(
                resolved[field], "openrouter/deepseek/deepseek-v4-flash-0731"
            )

    def test_harness_model_overrides_infron_auto_default(self) -> None:
        openrouter_model = "openrouter/deepseek/deepseek-v4-flash-0731"
        with _provider_env(INFRON_API_KEY="sk-inf", HARNESS_MODEL=openrouter_model):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], openrouter_model)

        infron_model = "infron/deepseek/deepseek-v4-flash-0731"
        with _provider_env(INFRON_API_KEY="sk-inf", HARNESS_MODEL=infron_model):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], infron_model)

    def test_swe_default_model_overrides_auto(self) -> None:
        with _provider_env(
            INFRON_API_KEY="sk-inf", SWE_DEFAULT_MODEL="infron/moonshotai/kimi-k2.6"
        ):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "infron/moonshotai/kimi-k2.6")

    def test_planning_model_uses_infron_default(self) -> None:
        with _provider_env(INFRON_API_KEY="sk-inf"):
            self.assertEqual(_default_planning_model(), _INFRON_AUTO_DEFAULT_MODEL)

    def test_build_config_auto_infron_end_to_end(self) -> None:
        with _provider_env(INFRON_API_KEY="sk-inf"):
            cfg = BuildConfig()
            self.assertEqual(cfg.runtime, "open_code")
            resolved = cfg.resolved_models()
        self.assertEqual(
            resolved["coder_model"], "infron/deepseek/deepseek-v4-flash-0731"
        )

    def test_model_ids_unchanged_after_prefix_swap(self) -> None:
        """The model id itself does not change across gateways, so the defaults
        differ only by prefix. Guards against the constants drifting apart."""
        self.assertEqual(
            _INFRON_AUTO_DEFAULT_MODEL.split("/", 1)[1],
            _OPENROUTER_AUTO_DEFAULT_MODEL.split("/", 1)[1],
        )


class TestRuncrateAutoSelection(unittest.TestCase):
    """The Runcrate gateway follows the same auto-selection path as Infron:
    with only a RUNCRATE_API_KEY present, SWE-AF picks open_code and the
    Runcrate default model. A gateway key already configured keeps precedence."""

    def test_runcrate_only_auto_selects_open_code(self) -> None:
        with _provider_env(RUNCRATE_API_KEY="rc-test"):
            self.assertEqual(_default_runtime(), "open_code")

    def test_anthropic_key_keeps_claude_code(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant", RUNCRATE_API_KEY="rc-test"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_explicit_runtime_overrides_autoselect(self) -> None:
        with _provider_env(RUNCRATE_API_KEY="rc-test", SWE_DEFAULT_RUNTIME="claude_code"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_auto_runcrate_defaults_to_deepseek(self) -> None:
        with _provider_env(RUNCRATE_API_KEY="rc-test"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "runcrate/deepseek-ai/DeepSeek-V4.1-Flash")

    def test_explicit_open_code_uses_current_base_default(self) -> None:
        with _provider_env(RUNCRATE_API_KEY="rc-test", SWE_DEFAULT_RUNTIME="open_code"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], _OPENROUTER_AUTO_DEFAULT_MODEL)

    def test_harness_model_overrides_runcrate_auto_default(self) -> None:
        runcrate_model = "runcrate/zai-org/GLM-5.3"
        with _provider_env(RUNCRATE_API_KEY="rc-test", HARNESS_MODEL=runcrate_model):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], runcrate_model)

    def test_swe_default_model_overrides_auto(self) -> None:
        with _provider_env(
            RUNCRATE_API_KEY="rc-test", SWE_DEFAULT_MODEL="runcrate/moonshotai/Kimi-K3"
        ):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "runcrate/moonshotai/Kimi-K3")

    def test_planning_model_uses_runcrate_default(self) -> None:
        with _provider_env(RUNCRATE_API_KEY="rc-test"):
            self.assertEqual(_default_planning_model(), _RUNCRATE_AUTO_DEFAULT_MODEL)

    def test_build_config_auto_runcrate_end_to_end(self) -> None:
        with _provider_env(RUNCRATE_API_KEY="rc-test"):
            cfg = BuildConfig()
            self.assertEqual(cfg.runtime, "open_code")
            resolved = cfg.resolved_models()
        self.assertEqual(resolved["coder_model"], _RUNCRATE_AUTO_DEFAULT_MODEL)

    def test_existing_gateway_keys_keep_precedence(self) -> None:
        # Adding a Runcrate key alongside an existing gateway key must not
        # reroute anything.
        with _provider_env(OPENROUTER_API_KEY="sk-or", RUNCRATE_API_KEY="rc-test"):
            self.assertEqual(_default_runtime(), "aforge")
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], _OPENROUTER_AUTO_DEFAULT_MODEL)
        with _provider_env(INFRON_API_KEY="sk-inf", RUNCRATE_API_KEY="rc-test"):
            self.assertEqual(_default_runtime(), "open_code")
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], _INFRON_AUTO_DEFAULT_MODEL)


class TestCheaperInferenceAutoSelection(unittest.TestCase):
    """The Cheaper Inference gateway mirrors the existing gateway auto-selection
    path: with only a CHEAPERINFERENCE_API_KEY present, SWE-AF picks open_code
    and the Cheaper Inference default model. A gateway key already configured
    keeps precedence. Cheaper Inference serves bare ids, so the default is the
    provider prefix plus a bare id."""

    def test_cheaperinference_only_auto_selects_open_code(self) -> None:
        with _provider_env(CHEAPERINFERENCE_API_KEY="ci_live_x"):
            self.assertEqual(_default_runtime(), "open_code")

    def test_anthropic_key_keeps_claude_code(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant", CHEAPERINFERENCE_API_KEY="ci_live_x"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_explicit_runtime_overrides_autoselect(self) -> None:
        with _provider_env(CHEAPERINFERENCE_API_KEY="ci_live_x", SWE_DEFAULT_RUNTIME="claude_code"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_auto_cheaperinference_defaults_to_gpt_mini(self) -> None:
        with _provider_env(CHEAPERINFERENCE_API_KEY="ci_live_x"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "cheaperinference/gpt-5.4-mini")

    def test_existing_gateway_key_keeps_precedence(self) -> None:
        # An Infron or OpenRouter key already honored wins over a newly added
        # Cheaper Inference key.
        with _provider_env(INFRON_API_KEY="sk-inf", CHEAPERINFERENCE_API_KEY="ci_live_x"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], _INFRON_AUTO_DEFAULT_MODEL)

    def test_runcrate_key_keeps_precedence_over_cheaperinference(self) -> None:
        # Runcrate landed first, so a Runcrate key already honored must win
        # over a newly added Cheaper Inference key, for the runtime and models.
        with _provider_env(RUNCRATE_API_KEY="rc-test", CHEAPERINFERENCE_API_KEY="ci_live_x"):
            self.assertEqual(_default_runtime(), "open_code")
            resolved = resolve_runtime_models(runtime="open_code", models=None)
            planning = _default_planning_model()
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], _RUNCRATE_AUTO_DEFAULT_MODEL)
        self.assertEqual(planning, _RUNCRATE_AUTO_DEFAULT_MODEL)

    def test_harness_model_overrides_cheaperinference_auto_default(self) -> None:
        pinned = "cheaperinference/gpt-5.4"
        with _provider_env(CHEAPERINFERENCE_API_KEY="ci_live_x", HARNESS_MODEL=pinned):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], pinned)

    def test_swe_default_model_overrides_auto(self) -> None:
        with _provider_env(
            CHEAPERINFERENCE_API_KEY="ci_live_x", SWE_DEFAULT_MODEL="cheaperinference/gpt-5.4"
        ):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "cheaperinference/gpt-5.4")

    def test_planning_model_uses_cheaperinference_default(self) -> None:
        with _provider_env(CHEAPERINFERENCE_API_KEY="ci_live_x"):
            self.assertEqual(_default_planning_model(), _CHEAPERINFERENCE_AUTO_DEFAULT_MODEL)

    def test_build_config_auto_cheaperinference_end_to_end(self) -> None:
        with _provider_env(CHEAPERINFERENCE_API_KEY="ci_live_x"):
            cfg = BuildConfig()
            self.assertEqual(cfg.runtime, "open_code")
            resolved = cfg.resolved_models()
        self.assertEqual(resolved["coder_model"], "cheaperinference/gpt-5.4-mini")


class TestTrustedRouterAutoSelection(unittest.TestCase):
    """The TrustedRouter gateway follows the same auto-selection path as Infron:
    with only a TRUSTEDROUTER_API_KEY present, SWE-AF picks open_code and the
    TrustedRouter default model. A gateway key already configured keeps
    precedence."""

    def test_trustedrouter_only_auto_selects_open_code(self) -> None:
        with _provider_env(TRUSTEDROUTER_API_KEY="tr-test"):
            self.assertEqual(_default_runtime(), "open_code")

    def test_anthropic_key_keeps_claude_code(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant", TRUSTEDROUTER_API_KEY="tr-test"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_explicit_runtime_overrides_autoselect(self) -> None:
        with _provider_env(TRUSTEDROUTER_API_KEY="tr-test", SWE_DEFAULT_RUNTIME="claude_code"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_auto_trustedrouter_defaults_to_deepseek(self) -> None:
        with _provider_env(TRUSTEDROUTER_API_KEY="tr-test"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(
                resolved[field], "trustedrouter/deepseek/deepseek-v4-flash-0731"
            )

    def test_existing_gateway_keys_keep_precedence(self) -> None:
        # Adding a TrustedRouter key alongside an existing gateway key must not
        # reroute anything.
        for key, runtime, model in (
            ("OPENROUTER_API_KEY", "aforge", _OPENROUTER_AUTO_DEFAULT_MODEL),
            ("INFRON_API_KEY", "open_code", _INFRON_AUTO_DEFAULT_MODEL),
            ("RUNCRATE_API_KEY", "open_code", _RUNCRATE_AUTO_DEFAULT_MODEL),
            ("CHEAPERINFERENCE_API_KEY", "open_code", _CHEAPERINFERENCE_AUTO_DEFAULT_MODEL),
        ):
            with self.subTest(key=key), _provider_env(
                **{key: "test-key"}, TRUSTEDROUTER_API_KEY="tr-test"
            ):
                self.assertEqual(_default_runtime(), runtime)
                resolved = resolve_runtime_models(runtime="open_code", models=None)
                self.assertEqual(_default_planning_model(), model)
                for field in ALL_MODEL_FIELDS:
                    self.assertEqual(resolved[field], model)

    def test_harness_model_overrides_trustedrouter_auto_default(self) -> None:
        pinned = "trustedrouter/z-ai/glm-5.3"
        with _provider_env(TRUSTEDROUTER_API_KEY="tr-test", HARNESS_MODEL=pinned):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], pinned)

    def test_swe_default_model_overrides_auto(self) -> None:
        pinned = "trustedrouter/moonshotai/kimi-k3"
        with _provider_env(TRUSTEDROUTER_API_KEY="tr-test", SWE_DEFAULT_MODEL=pinned):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], pinned)

    def test_build_config_auto_trustedrouter_end_to_end(self) -> None:
        with _provider_env(TRUSTEDROUTER_API_KEY="tr-test"):
            cfg = BuildConfig()
            self.assertEqual(cfg.runtime, "open_code")
            resolved = cfg.resolved_models()
        self.assertEqual(resolved["coder_model"], _TRUSTEDROUTER_AUTO_DEFAULT_MODEL)


class TestOpenRouterAutoSelection(unittest.TestCase):
    """When an OpenRouter key is present (no explicit runtime), SWE-AF
    auto-selects the aforge runtime and defaults to DeepSeek — including when
    an Anthropic key is also set."""

    def test_openrouter_auto_selects_aforge(self) -> None:
        with _provider_env(OPENROUTER_API_KEY="sk-or-x"):
            self.assertEqual(_default_runtime(), "aforge")

    def test_anthropic_key_keeps_claude_code(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_openrouter_wins_when_both_keys_are_present(self) -> None:
        with _provider_env(ANTHROPIC_API_KEY="sk-ant", OPENROUTER_API_KEY="sk-or"):
            self.assertEqual(_default_runtime(), "aforge")

    def test_no_keys_default_claude_code(self) -> None:
        with _provider_env():
            self.assertEqual(_default_runtime(), "claude_code")

    def test_explicit_runtime_overrides_autoselect(self) -> None:
        # Explicit SWE_DEFAULT_RUNTIME wins over key-based auto-selection.
        with _provider_env(OPENROUTER_API_KEY="sk-or", SWE_DEFAULT_RUNTIME="claude_code"):
            self.assertEqual(_default_runtime(), "claude_code")

    def test_auto_openrouter_defaults_to_deepseek(self) -> None:
        with _provider_env(OPENROUTER_API_KEY="sk-or"):
            resolved = resolve_runtime_models(runtime="aforge", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_explicit_open_code_same_default(self) -> None:
        # A deployer who explicitly sets open_code resolves to the SAME model
        # as the auto-selected OpenRouter path — opting in explicitly must
        # never silently swap the model.
        with _provider_env(OPENROUTER_API_KEY="sk-or", SWE_DEFAULT_RUNTIME="open_code"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_swe_default_model_overrides_auto_deepseek(self) -> None:
        with _provider_env(OPENROUTER_API_KEY="sk-or", SWE_DEFAULT_MODEL="openrouter/qwen/qwen-3"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], "openrouter/qwen/qwen-3")

    def test_build_config_auto_openrouter_end_to_end(self) -> None:
        with _provider_env(OPENROUTER_API_KEY="sk-or"):
            cfg = BuildConfig()
            self.assertEqual(cfg.runtime, "aforge")
            resolved = cfg.resolved_models()
        self.assertEqual(resolved["coder_model"], "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_infron_key_does_not_disturb_existing_gateway(self) -> None:
        # Adding an Infron key alongside an existing one must not reroute
        # anything.
        with _provider_env(OPENROUTER_API_KEY="sk-or", INFRON_API_KEY="sk-inf"):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
        for field in ALL_MODEL_FIELDS:
            self.assertEqual(resolved[field], _OPENROUTER_AUTO_DEFAULT_MODEL)

    def test_to_execution_config_dict_roundtrips(self) -> None:
        cfg = BuildConfig(runtime="open_code", models={"coder": "deepseek/deepseek-chat"})
        d = cfg.to_execution_config_dict()
        self.assertEqual(d["runtime"], "open_code")
        self.assertEqual(d["models"]["coder"], "deepseek/deepseek-chat")
        exec_cfg = ExecutionConfig(**d)
        self.assertEqual(exec_cfg.coder_model, "deepseek/deepseek-chat")
        self.assertEqual(exec_cfg.qa_model, "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_legacy_top_level_keys_rejected(self) -> None:
        with self.assertRaises(ValueError) as ctx:
            BuildConfig(**{"ai_provider": "claude"})
        self.assertIn("ai_provider", str(ctx.exception))
        self.assertIn("runtime", str(ctx.exception))

        with self.assertRaises(ValueError) as ctx:
            BuildConfig(**{"coder_model": "opus"})
        self.assertIn("coder_model", str(ctx.exception))
        self.assertIn("models.coder", str(ctx.exception))

        with self.assertRaises(ValueError) as ctx:
            BuildConfig(**{"preset": "fast"})
        self.assertIn("preset", str(ctx.exception))
        self.assertIn("runtime + models", str(ctx.exception))

        with self.assertRaises(ValueError) as ctx:
            BuildConfig(**{"model": "opus"})
        self.assertIn("model", str(ctx.exception))
        self.assertIn("models.default", str(ctx.exception))

    def test_legacy_model_group_rejected(self) -> None:
        with self.assertRaises(ValueError) as ctx:
            BuildConfig(models={"planning": "opus"})
        self.assertIn("planning", str(ctx.exception))
        self.assertIn("models.pm", str(ctx.exception))


class TestDefaultRuntimeFromEnv(unittest.TestCase):
    """`SWE_DEFAULT_RUNTIME` lets the deployer pick runtime without callers
    threading a config through. Callers that DO pass `runtime=...` win."""

    def test_env_open_code_overrides_default(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_DEFAULT_RUNTIME": "open_code"}):
            self.assertEqual(BuildConfig().runtime, "open_code")
            self.assertEqual(ExecutionConfig().runtime, "open_code")

    def test_env_claude_code_overrides_default(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_DEFAULT_RUNTIME": "claude_code"}):
            self.assertEqual(BuildConfig().runtime, "claude_code")
            self.assertEqual(ExecutionConfig().runtime, "claude_code")

    def test_explicit_runtime_beats_env(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_DEFAULT_RUNTIME": "open_code"}):
            self.assertEqual(BuildConfig(runtime="claude_code").runtime, "claude_code")
            self.assertEqual(ExecutionConfig(runtime="claude_code").runtime, "claude_code")

    def test_invalid_env_falls_back_to_claude_code(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_DEFAULT_RUNTIME": "bogus_runtime"}):
            self.assertEqual(BuildConfig().runtime, "claude_code")

    def test_unset_env_uses_claude_code(self) -> None:
        env = {k: v for k, v in os.environ.items() if k != "SWE_DEFAULT_RUNTIME"}
        with mock.patch.dict(os.environ, env, clear=True):
            self.assertEqual(BuildConfig().runtime, "claude_code")

    def test_empty_env_uses_claude_code(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_DEFAULT_RUNTIME": ""}):
            self.assertEqual(BuildConfig().runtime, "claude_code")


class TestCodexRuntimeConfig(unittest.TestCase):
    def test_codex_runtime_provider_and_defaults(self) -> None:
        # API-key auth: the -codex models are available, so that's the default.
        with mock.patch.dict(os.environ, {"SWE_CODEX_AUTH_MODE": "api_key"}):
            cfg = BuildConfig(runtime="codex")
            self.assertEqual(cfg.ai_provider, "codex")
            resolved = cfg.resolved_models()
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(resolved[field], "gpt-5.3-codex")

    def test_codex_execution_config_provider_and_defaults(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_CODEX_AUTH_MODE": "api_key"}):
            cfg = ExecutionConfig(runtime="codex")
            self.assertEqual(cfg.ai_provider, "codex")
            self.assertEqual(cfg.coder_model, "gpt-5.3-codex")
            self.assertEqual(cfg.verifier_model, "gpt-5.3-codex")

    def test_codex_chatgpt_auth_uses_non_codex_model(self) -> None:
        # ChatGPT-account auth: the -codex models 400, so the default must be a
        # ChatGPT-compatible model (#82 Gap 3 root cause).
        with mock.patch.dict(
            os.environ, {"SWE_CODEX_AUTH_MODE": "chatgpt", "OPENAI_API_KEY": ""}
        ):
            resolved = BuildConfig(runtime="codex").resolved_models()
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(resolved[field], "gpt-5.5")
            self.assertEqual(ExecutionConfig(runtime="codex").coder_model, "gpt-5.5")

    def test_codex_auto_auth_follows_openai_api_key_presence(self) -> None:
        # auto: API key present -> -codex; absent -> ChatGPT-compatible.
        with mock.patch.dict(
            os.environ, {"SWE_CODEX_AUTH_MODE": "auto", "OPENAI_API_KEY": "sk-test"}
        ):
            self.assertEqual(
                ExecutionConfig(runtime="codex").coder_model, "gpt-5.3-codex"
            )
        with mock.patch.dict(
            os.environ, {"SWE_CODEX_AUTH_MODE": "auto", "OPENAI_API_KEY": ""}
        ):
            self.assertEqual(ExecutionConfig(runtime="codex").coder_model, "gpt-5.5")

    def test_env_codex_runtime_overrides_default(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_DEFAULT_RUNTIME": "codex"}):
            self.assertEqual(BuildConfig().runtime, "codex")
            self.assertEqual(ExecutionConfig().runtime, "codex")
            self.assertEqual(BuildConfig().ai_provider, "codex")

    def test_codex_models_default_and_role_override(self) -> None:
        cfg = ExecutionConfig(
            runtime="codex",
            models={"default": "gpt-5.3-codex", "coder": "gpt-5.3-codex-spark"},
        )
        self.assertEqual(cfg.coder_model, "gpt-5.3-codex-spark")
        self.assertEqual(cfg.qa_model, "gpt-5.3-codex")


class TestDefaultModelFromEnv(unittest.TestCase):
    """`SWE_DEFAULT_MODEL` lets the deployer pin a single model id without
    code changes or threading config through every caller. Caller-supplied
    models still win at higher precedence layers."""

    def test_env_overrides_runtime_base_default(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"SWE_DEFAULT_MODEL": "openrouter/minimax/minimax-m2.6"},
        ):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(
                    resolved[field], "openrouter/minimax/minimax-m2.6"
                )

    def test_env_overrides_claude_code_runtime_too(self) -> None:
        with mock.patch.dict(os.environ, {"SWE_DEFAULT_MODEL": "opus"}):
            resolved = resolve_runtime_models(runtime="claude_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(resolved[field], "opus")

    def test_caller_models_default_beats_env(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"SWE_DEFAULT_MODEL": "openrouter/minimax/minimax-m2.6"},
        ):
            resolved = resolve_runtime_models(
                runtime="open_code",
                models={"default": "openrouter/qwen/qwen-3-coder"},
            )
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(
                    resolved[field], "openrouter/qwen/qwen-3-coder"
                )

    def test_caller_per_role_beats_env(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"SWE_DEFAULT_MODEL": "openrouter/minimax/minimax-m2.6"},
        ):
            resolved = resolve_runtime_models(
                runtime="open_code",
                models={"coder": "openrouter/deepseek/deepseek-v3"},
            )
            self.assertEqual(
                resolved["coder_model"], "openrouter/deepseek/deepseek-v3"
            )
            # Other roles still pick up the env default
            self.assertEqual(
                resolved["pm_model"], "openrouter/minimax/minimax-m2.6"
            )

    def test_empty_env_value_treated_as_unset(self) -> None:
        # All three cascade vars empty/whitespace → falls through to runtime base
        with mock.patch.dict(
            os.environ,
            {"SWE_DEFAULT_MODEL": "   ", "AI_MODEL": "", "HARNESS_MODEL": "   "},
        ):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(
                    resolved[field], "openrouter/deepseek/deepseek-v4-flash-0731"
                )

    def test_unset_env_uses_runtime_base(self) -> None:
        cascade_vars = {"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}
        env = {k: v for k, v in os.environ.items() if k not in cascade_vars}
        with mock.patch.dict(os.environ, env, clear=True):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(
                    resolved[field], "openrouter/deepseek/deepseek-v4-flash-0731"
                )

    def test_ai_model_env_used_when_swe_default_unset(self) -> None:
        # AI_MODEL is the env var the rest of the stack (pr-af, github-buddy)
        # uses — SWE-AF must respect it too without requiring a SWE-specific
        # var, otherwise the deployer has to set the same model in two places.
        cascade_vars = {"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}
        env = {k: v for k, v in os.environ.items() if k not in cascade_vars}
        env["AI_MODEL"] = "openrouter/moonshotai/kimi-k2.6"
        with mock.patch.dict(os.environ, env, clear=True):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(
                    resolved[field], "openrouter/moonshotai/kimi-k2.6"
                )

    def test_harness_model_env_used_when_others_unset(self) -> None:
        cascade_vars = {"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}
        env = {k: v for k, v in os.environ.items() if k not in cascade_vars}
        env["HARNESS_MODEL"] = "openrouter/moonshotai/kimi-k2.6"
        with mock.patch.dict(os.environ, env, clear=True):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(
                    resolved[field], "openrouter/moonshotai/kimi-k2.6"
                )

    def test_harness_model_ignored_on_claude_code(self) -> None:
        # HARNESS_MODEL is OpenCode-scoped: the Docker image bakes a default
        # value for OpenCode's small_model interpolation, so honoring it on
        # claude_code would silently push an openrouter/… id into the Claude
        # CLI on every Docker deployment.
        cascade_vars = {"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}
        env = {k: v for k, v in os.environ.items() if k not in cascade_vars}
        env["HARNESS_MODEL"] = "openrouter/deepseek/deepseek-v4-flash-0731"
        with mock.patch.dict(os.environ, env, clear=True):
            resolved = resolve_runtime_models(runtime="claude_code", models=None)
            self.assertEqual(resolved["pm_model"], "sonnet")
            self.assertEqual(resolved["qa_synthesizer_model"], "haiku")

    def test_harness_model_ignored_on_codex(self) -> None:
        # Same scoping for codex: it resolves its auth-mode default instead of
        # the baked OpenCode fallback (pre-fix this failed the PM in ~13s).
        cascade_vars = {"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}
        env = {k: v for k, v in os.environ.items() if k not in cascade_vars}
        env["HARNESS_MODEL"] = "openrouter/deepseek/deepseek-v4-flash-0731"
        env["SWE_CODEX_AUTH_MODE"] = "api_key"
        with mock.patch.dict(os.environ, env, clear=True):
            resolved = resolve_runtime_models(runtime="codex", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(resolved[field], "gpt-5.3-codex")

    def test_swe_default_model_still_applies_on_claude_code(self) -> None:
        # Only HARNESS_MODEL is runtime-scoped — the deployer-intent vars
        # (SWE_DEFAULT_MODEL, AI_MODEL) keep steering every runtime.
        cascade_vars = {"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}
        env = {k: v for k, v in os.environ.items() if k not in cascade_vars}
        env["AI_MODEL"] = "claude-opus-5"
        with mock.patch.dict(os.environ, env, clear=True):
            resolved = resolve_runtime_models(runtime="claude_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(resolved[field], "claude-opus-5")

    def test_swe_default_model_beats_ai_model_in_cascade(self) -> None:
        # When both are set, the SWE-specific name wins so deployers can
        # override the global AI_MODEL just for this service.
        cascade_vars = {"SWE_DEFAULT_MODEL", "AI_MODEL", "HARNESS_MODEL"}
        env = {k: v for k, v in os.environ.items() if k not in cascade_vars}
        env["SWE_DEFAULT_MODEL"] = "openrouter/qwen/qwen-3-coder"
        env["AI_MODEL"] = "openrouter/moonshotai/kimi-k2.6"
        with mock.patch.dict(os.environ, env, clear=True):
            resolved = resolve_runtime_models(runtime="open_code", models=None)
            for field in ALL_MODEL_FIELDS:
                self.assertEqual(
                    resolved[field], "openrouter/qwen/qwen-3-coder"
                )

    def test_env_flows_through_build_config(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"SWE_DEFAULT_MODEL": "openrouter/minimax/minimax-m2.6"},
        ):
            cfg = BuildConfig(runtime="open_code")
            resolved = cfg.resolved_models()
            self.assertEqual(
                resolved["coder_model"], "openrouter/minimax/minimax-m2.6"
            )

    def test_env_flows_through_execution_config(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"SWE_DEFAULT_MODEL": "openrouter/minimax/minimax-m2.6"},
        ):
            cfg = ExecutionConfig(runtime="open_code")
            self.assertEqual(
                cfg.coder_model, "openrouter/minimax/minimax-m2.6"
            )
            self.assertEqual(
                cfg.qa_synthesizer_model, "openrouter/minimax/minimax-m2.6"
            )


class TestExecutionConfig(unittest.TestCase):
    def test_default_resolution(self) -> None:
        cfg = ExecutionConfig()
        self.assertEqual(cfg.runtime, "claude_code")
        self.assertEqual(cfg.ai_provider, "claude")
        self.assertEqual(cfg.coder_model, "sonnet")
        self.assertEqual(cfg.qa_synthesizer_model, "haiku")

    def test_open_code_resolution(self) -> None:
        cfg = ExecutionConfig(runtime="open_code")
        self.assertEqual(cfg.ai_provider, "opencode")
        self.assertEqual(cfg.coder_model, "openrouter/deepseek/deepseek-v4-flash-0731")
        self.assertEqual(cfg.qa_synthesizer_model, "openrouter/deepseek/deepseek-v4-flash-0731")

    def test_models_override(self) -> None:
        cfg = ExecutionConfig(runtime="claude_code", models={"default": "sonnet", "qa": "opus"})
        self.assertEqual(cfg.qa_model, "opus")
        self.assertEqual(cfg.coder_model, "sonnet")

    def test_all_role_keys_resolve(self) -> None:
        models = {role: f"model-{role}" for role in ROLE_TO_MODEL_FIELD}
        cfg = ExecutionConfig(runtime="open_code", models=models)
        for role, field in ROLE_TO_MODEL_FIELD.items():
            self.assertEqual(getattr(cfg, field), f"model-{role}")

    def test_legacy_keys_rejected(self) -> None:
        with self.assertRaises(ValueError) as ctx:
            ExecutionConfig(**{"ai_provider": "claude"})
        self.assertIn("ai_provider", str(ctx.exception))
        self.assertIn("runtime", str(ctx.exception))

        with self.assertRaises(ValueError) as ctx:
            ExecutionConfig(**{"replan_model": "sonnet"})
        self.assertIn("replan_model", str(ctx.exception))
        self.assertIn("models.replan", str(ctx.exception))

        with self.assertRaises(ValueError) as ctx:
            ExecutionConfig(models={"coding": "opus"})
        self.assertIn("coding", str(ctx.exception))
        self.assertIn("models.coder", str(ctx.exception))

    def test_ci_fixer_role_resolves(self) -> None:
        """ci_fixer is a real role with its own model field, defaulting to the
        runtime base. It can be overridden per-role like any other."""
        cfg = ExecutionConfig(runtime="claude_code")
        self.assertEqual(cfg.ci_fixer_model, "sonnet")

        cfg = ExecutionConfig(runtime="open_code")
        self.assertEqual(cfg.ci_fixer_model, "openrouter/deepseek/deepseek-v4-flash-0731")

        cfg = ExecutionConfig(
            runtime="claude_code", models={"ci_fixer": "opus"}
        )
        self.assertEqual(cfg.ci_fixer_model, "opus")
        # other roles untouched
        self.assertEqual(cfg.coder_model, "sonnet")


class TestCIGateConfig(unittest.TestCase):
    """check_ci defaults to True and its caps round-trip from BuildConfig
    into ExecutionConfig so the post-PR gate sees consistent settings."""

    def test_check_ci_defaults_true(self) -> None:
        self.assertTrue(BuildConfig().check_ci)
        self.assertTrue(ExecutionConfig().check_ci)

    def test_ci_gate_caps_have_sensible_defaults(self) -> None:
        cfg = BuildConfig()
        self.assertEqual(cfg.max_ci_fix_cycles, 2)
        self.assertEqual(cfg.ci_wait_seconds, 1500)
        self.assertEqual(cfg.ci_poll_seconds, 30)

    def test_ci_gate_caps_round_trip(self) -> None:
        cfg = BuildConfig(
            check_ci=False,
            max_ci_fix_cycles=5,
            ci_wait_seconds=600,
            ci_poll_seconds=15,
        )
        d = cfg.to_execution_config_dict()
        self.assertEqual(d["check_ci"], False)
        self.assertEqual(d["max_ci_fix_cycles"], 5)
        self.assertEqual(d["ci_wait_seconds"], 600)
        self.assertEqual(d["ci_poll_seconds"], 15)

        exec_cfg = ExecutionConfig(**d)
        self.assertFalse(exec_cfg.check_ci)
        self.assertEqual(exec_cfg.max_ci_fix_cycles, 5)
        self.assertEqual(exec_cfg.ci_wait_seconds, 600)
        self.assertEqual(exec_cfg.ci_poll_seconds, 15)


class TestRuntimeProviderMapping(unittest.TestCase):
    def test_runtime_to_harness_adapter_maps_all_supported_runtimes(self) -> None:
        from swe_af.runtime.providers import runtime_to_harness_adapter

        self.assertEqual(runtime_to_harness_adapter("claude_code"), "claude-code")
        self.assertEqual(runtime_to_harness_adapter("claude"), "claude-code")
        self.assertEqual(runtime_to_harness_adapter("claude-code"), "claude-code")
        self.assertEqual(runtime_to_harness_adapter("open_code"), "opencode")
        self.assertEqual(runtime_to_harness_adapter("opencode"), "opencode")
        self.assertEqual(runtime_to_harness_adapter("codex"), "codex")
        self.assertEqual(runtime_to_harness_adapter("command_code"), "command-code")
        self.assertEqual(runtime_to_harness_adapter("cmd"), "command-code")

    def test_runtime_to_harness_provider_maps_all_supported_runtimes(self) -> None:
        from swe_af.runtime.providers import runtime_to_harness_provider

        self.assertEqual(runtime_to_harness_provider("claude_code"), "claude")
        self.assertEqual(runtime_to_harness_provider("open_code"), "opencode")
        self.assertEqual(runtime_to_harness_provider("codex"), "codex")
        self.assertEqual(runtime_to_harness_provider("command_code"), "command_code")

    def test_unknown_runtime_provider_raises(self) -> None:
        from swe_af.runtime.providers import normalize_runtime_provider

        with self.assertRaises(ValueError):
            normalize_runtime_provider("bad_runtime")


class TestCommandCodeConfig(unittest.TestCase):
    """command_code is accepted by every config schema, resolves to the
    command-code provider, and bakes in no model ids."""

    def test_build_config_accepts_command_code_with_empty_model_defaults(self) -> None:
        with _provider_env():
            cfg = BuildConfig(runtime="command_code")

            self.assertEqual(cfg.ai_provider, "command_code")
            self.assertEqual(set(cfg.resolved_models().values()), {""})

    def test_callers_can_pin_any_model_verbatim(self) -> None:
        with _provider_env():
            cfg = BuildConfig(
                runtime="command_code", models={"default": "some/future-model-x"}
            )

            self.assertEqual(
                set(cfg.resolved_models().values()), {"some/future-model-x"}
            )

    def test_execution_fast_and_issue_configs_accept_command_code(self) -> None:
        from swe_af.fast.schemas import FastBuildConfig
        from swe_af.issue.schemas import IssueBuildConfig

        with _provider_env():
            self.assertEqual(
                ExecutionConfig(runtime="command_code").ai_provider, "command_code"
            )
            self.assertEqual(
                FastBuildConfig(runtime="command_code").runtime, "command_code"
            )
            self.assertEqual(
                IssueBuildConfig(runtime="command_code").runtime, "command_code"
            )


class TestDockerfileHarnessModelDefault(unittest.TestCase):
    """Guard: the HARNESS_MODEL the images bake must be the OpenRouter auto
    default the code and README promise. Docker layer caching plus the env
    cascade means a drifted value silently becomes what every OpenRouter-only
    deployment actually runs (that is exactly how kimi-k2.6 shipped)."""

    def _dockerfile_value(self, relpath: str) -> str:
        root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
        with open(os.path.join(root, relpath), encoding="utf-8") as fp:
            for line in fp:
                if line.startswith("ENV HARNESS_MODEL="):
                    return line.strip().split("=", 1)[1]
        raise AssertionError(f"no ENV HARNESS_MODEL line in {relpath}")

    def test_python_image_matches_auto_default(self) -> None:
        self.assertEqual(
            self._dockerfile_value("Dockerfile"), _OPENROUTER_AUTO_DEFAULT_MODEL
        )

    def test_go_image_matches_auto_default(self) -> None:
        self.assertEqual(
            self._dockerfile_value(os.path.join("go", "Dockerfile")),
            _OPENROUTER_AUTO_DEFAULT_MODEL,
        )


if __name__ == "__main__":
    unittest.main()
