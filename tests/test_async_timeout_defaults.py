"""Keep longer build timeouts opt-in at the node and request levels."""

from __future__ import annotations

import subprocess
import sys

import pytest

from swe_af.execution.schemas import BuildConfig, ExecutionConfig


@pytest.mark.parametrize(
    ("default_timeout", "max_timeout"), [(7200, 21600), (43200, 43200)]
)
def test_python_nodes_use_sdk_timeout_settings(monkeypatch, default_timeout, max_timeout):
    default_var = "AGENTFIELD_ASYNC_DEFAULT_EXECUTION_TIMEOUT"
    max_var = "AGENTFIELD_ASYNC_MAX_EXECUTION_TIMEOUT"
    if default_timeout == 7200:
        monkeypatch.delenv(default_var, raising=False)
        monkeypatch.delenv(max_var, raising=False)
    else:
        monkeypatch.setenv(default_var, str(default_timeout))
        monkeypatch.setenv(max_var, str(max_timeout))

    # Each node reads its environment when first imported.
    subprocess.run(
        [
            sys.executable,
            "-c",
            """
import sys
from unittest.mock import patch

with patch("dotenv.load_dotenv"):
    from swe_af.app import app as planner
    from swe_af.fast.app import app as fast

default_timeout, max_timeout = map(int, sys.argv[1:])
for node in (planner, fast):
    assert node.async_config.default_execution_timeout == default_timeout, node.node_id
    assert node.async_config.max_execution_timeout == max_timeout, node.node_id
""",
            str(default_timeout),
            str(max_timeout),
        ],
        check=True,
        timeout=60,
    )


@pytest.mark.parametrize("config_cls", [BuildConfig, ExecutionConfig])
def test_per_agent_timeout_can_be_raised_per_request(config_cls):
    assert config_cls().agent_timeout_seconds == 2700
    assert config_cls(agent_timeout_seconds=3600).agent_timeout_seconds == 3600


def test_build_forwards_per_agent_timeout_to_execution():
    build = BuildConfig(agent_timeout_seconds=3600)
    execution = ExecutionConfig(**build.to_execution_config_dict())
    assert execution.agent_timeout_seconds == 3600
