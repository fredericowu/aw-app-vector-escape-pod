import json
import os
import subprocess
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SCRIPT = ROOT / "container" / "aw-kg-apply.sh"
M = json.loads((ROOT / "aw-app.json").read_text())


def run(tmp_path, **env):
    """Run the script with a stub curl that records the POST body."""
    bindir = tmp_path / "bin"
    bindir.mkdir(exist_ok=True)
    out = tmp_path / "posted.json"
    curl = bindir / "curl"
    curl.write_text(
        '#!/usr/bin/env bash\n'
        'for a in "$@"; do case "$a" in *set_kg_api) cat > "$AW_TEST_OUT";; *get_kg_api) printf "%s" "${AW_TEST_GET:-{}}";; esac; done\n'
        'exit 0\n'
    )
    curl.chmod(0o755)
    e = dict(os.environ, PATH=f"{bindir}:{os.environ['PATH']}", AW_TEST_OUT=str(out), AW_KG_WAIT="5",
             AW_KG_MARKER=str(tmp_path / "marker"))
    for k in [k for k in e if k.startswith("AW_KG_") and k not in ("AW_KG_WAIT", "AW_KG_MARKER")]:
        del e[k]
    e.update(env)
    r = subprocess.run(["bash", str(SCRIPT)], env=e, capture_output=True, text=True, timeout=20)
    return r, out


def test_noop_unless_enabled(tmp_path):
    r, out = run(tmp_path, AW_KG_API_KEY="k")
    assert r.returncode == 0 and not out.exists()
    r, out = run(tmp_path, AW_KG_ENABLE="false", AW_KG_API_KEY="k")
    assert r.returncode == 0 and not out.exists()


def test_enabled_without_key_does_nothing(tmp_path):
    r, out = run(tmp_path, AW_KG_ENABLE="true")
    assert r.returncode == 0 and not out.exists() and "empty" in r.stderr


def test_posts_custom_provider_config_and_never_logs_the_key(tmp_path):
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY='s3"cr\\et',
                 AW_KG_ENDPOINT="https://ap.example/v1", AW_KG_MODEL="agent/vector")
    assert r.returncode == 0
    body = json.loads(out.read_text())
    assert body["enable"] is True and body["provider"] == "custom"
    assert body["key"] == 's3"cr\\et'  # survives JSON escaping
    assert body["endpoint"] == "https://ap.example/v1" and body["model"] == "agent/vector"
    assert body["robotName"] == "Vector" and body["commands_enable"] is False
    assert "s3" not in r.stdout + r.stderr


def test_manifest_contributes_a_scoped_tool_vector_agent_and_wires_env():
    agent = next(a for a in M["contributes"]["agents"]["agents"] if a["slug"] == "vector")
    assert agent["slug"] == "vector" and agent["model_slug"] == "claude-runner-sonnet"
    assert agent["disable_harness_tools"] is True and agent["agent_config_slug"] == "agent-config-vector"
    cfg = next(c for c in M["contributes"]["agents"]["agent_configs"] if c["slug"] == "agent-config-vector")
    prof = M["contributes"]["mcp"]["profiles"][cfg["mcp_servers"][0]["profile"]]
    assert {"get_current_weather", "do_behavior", "stop_behavior"} <= set(prof["tools_allow"])
    assert "wirepod_restart" not in prof["tools_allow"] and "run_command" not in prof["tools_allow"]
    prompt = (ROOT / agent["system_prompt_file"]).read_text()
    assert "one or two short sentences" in prompt.lower()
    env, props = M["runtime"]["env"], M["config_schema"]["properties"]
    for name in ("agent_answers", "agent_endpoint", "agent_api_key", "agent_model", "robot_name"):
        assert name in props
    assert env["AW_KG_API_KEY"] == "${config.agent_api_key}"
    assert props["agent_answers"]["default"] == "false"
    assert props["agent_model"]["default"] == "agent/" + agent["slug"]


def test_control_characters_in_values_still_yield_valid_json(tmp_path):
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k", AW_KG_ROBOT_NAME="Vec\ttor\x01")
    assert json.loads(out.read_text())["robotName"] == "Vec tor"


def test_turning_it_off_resets_a_previously_applied_override(tmp_path):
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k")
    assert (tmp_path / "marker").exists()
    out.unlink()
    r, out = run(tmp_path, AW_KG_ENABLE="false")
    body = json.loads(out.read_text())
    assert body["enable"] is False and body["endpoint"] == "" and body["key"] == ""
    assert not (tmp_path / "marker").exists()


def test_does_not_override_a_knowledge_graph_the_user_enabled(tmp_path):
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k",
                 AW_TEST_GET='{"enable":true,"endpoint":"https://mine.example/v1"}')
    assert not out.exists() and "not overriding" in r.stderr


def test_manifest_declares_the_agents_permission():
    assert "agents:contribute" in M["permissions"]


def test_intentgraph_defaults_true_and_is_configurable(tmp_path):
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k")
    assert json.loads(out.read_text())["intentgraph"] is True
    (tmp_path / "marker").unlink()
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k", AW_KG_INTENTGRAPH="false")
    assert json.loads(out.read_text())["intentgraph"] is False
    (tmp_path / "marker").unlink()
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k", AW_KG_INTENTGRAPH="garbage")
    assert json.loads(out.read_text())["intentgraph"] is True


def test_save_chat_defaults_true_and_is_configurable(tmp_path):
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k")
    assert json.loads(out.read_text())["save_chat"] is True
    (tmp_path / "marker").unlink()
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k", AW_KG_SAVE_CHAT="false")
    assert json.loads(out.read_text())["save_chat"] is False
    (tmp_path / "marker").unlink()
    r, out = run(tmp_path, AW_KG_ENABLE="true", AW_KG_API_KEY="k", AW_KG_SAVE_CHAT="garbage")
    assert json.loads(out.read_text())["save_chat"] is True


def test_voice_profile_can_resolve_the_configured_city_before_weather():
    prof = M["contributes"]["mcp"]["profiles"]["vector-voice"]
    assert "get_location" in prof["tools_allow"]
    prompt = (ROOT / "prompts" / "vector-system-prompt.md").read_text()
    assert "get_location" in prompt and "never guess a city" in prompt.lower()
