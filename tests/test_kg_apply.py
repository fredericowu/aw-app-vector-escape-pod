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
        'for a in "$@"; do case "$a" in *set_kg_api) cat > "$AW_TEST_OUT";; esac; done\n'
        'exit 0\n'
    )
    curl.chmod(0o755)
    e = dict(os.environ, PATH=f"{bindir}:{os.environ['PATH']}", AW_TEST_OUT=str(out), AW_KG_WAIT="5")
    for k in [k for k in e if k.startswith("AW_KG_") and k != "AW_KG_WAIT"]:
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
    assert "cr" not in r.stdout + r.stderr


def test_manifest_contributes_a_fast_toolless_vector_agent_and_wires_env():
    (agent,) = M["contributes"]["agents"]["agents"]
    assert agent["slug"] == "vector" and agent["model_slug"] == "anthropic-haiku-4-5"
    assert "agent_config_slug" not in agent  # no tools yet
    prompt = (ROOT / agent["system_prompt_file"]).read_text()
    assert "one or two short sentences" in prompt.lower()
    env, props = M["runtime"]["env"], M["config_schema"]["properties"]
    for name in ("agent_answers", "agent_endpoint", "agent_api_key", "agent_model", "robot_name"):
        assert name in props
    assert env["AW_KG_API_KEY"] == "${config.agent_api_key}"
    assert props["agent_answers"]["default"] == "false"
    assert props["agent_model"]["default"] == "agent/" + agent["slug"]
