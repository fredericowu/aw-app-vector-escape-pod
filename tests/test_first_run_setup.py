import os
import socket
import subprocess
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SCRIPT = ROOT / "container" / "aw-first-run-setup.sh"

UNSET = '{"STT":{"provider":"vosk","language":"en-US"},"server":{"epconfig":false,"port":""},"pastinitialsetup":false}'
DONE = '{"STT":{"provider":"vosk","language":"en-US"},"server":{"epconfig":true,"port":"443"},"pastinitialsetup":true}'
IP_MODE = '{"STT":{"provider":"vosk","language":"en-US"},"server":{"epconfig":false,"port":"8443"},"pastinitialsetup":true}'
HALF = '{"STT":{"provider":"vosk","language":"en-US"},"server":{"epconfig":false,"port":""},"pastinitialsetup":true}'

# A curl stand-in that answers wire-pod's endpoints from files in $AW_TEST_DIR and records every call.
CURL = r"""#!/usr/bin/env bash
d="$AW_TEST_DIR"; url=""; body=""
for a in "$@"; do case "$a" in http*) url="$a";; esac; done
case "$url" in
  *is_api_v3) exit 0 ;;
  *get_config) cat "$d/config" ;;
  *set_stt_info) cat > "$d/set_body"; echo set >> "$d/calls"; printf '%s' "${AW_TEST_SET:-Language switched successfully.}" ;;
  *get_download_status) echo dl >> "$d/calls"; n=$(wc -l < "$d/dl_count" 2>/dev/null || echo 0); echo x >> "$d/dl_count"
      sed -n "$((n+1))p" "$d/dl" ;;
  *use_ep) echo use_ep >> "$d/calls"; printf '%s' "${AW_TEST_EP:-done}" ;;
esac
exit 0
"""


def run(tmp_path, config, dl="", model=True, **env):
    models = tmp_path / "models"
    if model:
        (models / "en-US" / "model" / "am").mkdir(parents=True, exist_ok=True)
    bindir = tmp_path / "bin"
    bindir.mkdir(exist_ok=True)
    curl = bindir / "curl"
    curl.write_text(CURL)
    curl.chmod(0o755)
    (tmp_path / "config").write_text(config)
    (tmp_path / "dl").write_text(dl)
    e = {k: v for k, v in os.environ.items() if not k.startswith(("AW_SETUP_", "WIREPOD_"))}
    e.update(PATH=f"{bindir}:{os.environ['PATH']}", AW_TEST_DIR=str(tmp_path), AW_SETUP_WAIT="5", AW_SETUP_DL_WAIT="6",
             AW_SETUP_MODEL_DIR=str(models), AW_SETUP_PORTS="", AW_SETUP_LISTEN_WAIT="2")
    e.update(env)
    r = subprocess.run(["bash", str(SCRIPT)], env=e, capture_output=True, text=True, timeout=30)
    calls = (tmp_path / "calls").read_text().split() if (tmp_path / "calls").exists() else []
    return r, calls


def test_fresh_pod_gets_language_then_escape_pod_mode(tmp_path):
    r, calls = run(tmp_path, UNSET, AW_SETUP_LANGUAGE="pt-BR")
    assert r.returncode == 0 and calls == ["set", "use_ep"]
    assert (tmp_path / "set_body").read_text() == '{"language":"pt-BR"}'
    assert "pod set up" in r.stdout


def test_language_falls_back_to_the_pod_env_then_en_us_and_rejects_junk(tmp_path):
    r, _ = run(tmp_path, UNSET, WIREPOD_STT_LANGUAGE="de-DE")
    assert (tmp_path / "set_body").read_text() == '{"language":"de-DE"}'
    (tmp_path / "calls").unlink()
    r, _ = run(tmp_path, UNSET, AW_SETUP_LANGUAGE='x"}; rm')
    assert (tmp_path / "set_body").read_text() == '{"language":"en-US"}'


def test_model_download_is_waited_for_before_escape_pod_mode(tmp_path):
    r, calls = run(tmp_path, UNSET, dl="not downloading\nUnpacking model...\nsuccess\n", AW_TEST_SET="downloading language model...")
    assert calls == ["set", "dl", "dl", "dl", "use_ep"]


def test_failed_download_stops_without_escape_pod_mode(tmp_path):
    r, calls = run(tmp_path, UNSET, dl="error: boom\n", AW_TEST_SET="downloading language model...")
    assert r.returncode == 0 and "use_ep" not in calls and "web UI" in r.stderr


def test_set_up_pods_are_never_touched(tmp_path):
    for cfg in (DONE, IP_MODE):
        (tmp_path / "calls").unlink(missing_ok=True)
        r, calls = run(tmp_path, cfg)
        assert r.returncode == 0 and calls == []


def test_interrupted_setup_is_finished_without_resetting_the_language(tmp_path):
    r, calls = run(tmp_path, HALF)
    assert calls == ["use_ep"]


def test_refused_language_step_leaves_the_wizard_to_the_operator(tmp_path):
    r, calls = run(tmp_path, UNSET, AW_TEST_SET="service must be vosk or whisper")
    assert r.returncode == 0 and calls == ["set"] and "web UI" in r.stderr


def test_disabled_and_unreadable_config_do_nothing(tmp_path):
    r, calls = run(tmp_path, UNSET, AW_SETUP_ENABLE="false")
    assert calls == []
    r, calls = run(tmp_path, "")
    assert calls == [] and "skipping" in r.stderr


def test_incomplete_vosk_model_blocks_escape_pod_mode(tmp_path):
    # wire-pod reports "success" even when the archive was empty/invalid; trust the disk, not the status
    r, calls = run(tmp_path, UNSET, model=False, dl="success\n", AW_TEST_SET="downloading language model...")
    assert r.returncode == 0 and "use_ep" not in calls and "missing or incomplete" in r.stderr
    assert "pod set up" not in r.stdout


def test_success_is_only_logged_once_the_robot_ports_listen(tmp_path):
    srv = socket.socket()
    srv.bind(("127.0.0.1", 0))
    srv.listen(1)
    port = srv.getsockname()[1]
    try:
        r, calls = run(tmp_path, UNSET, AW_SETUP_PORTS=str(port))
        assert calls == ["set", "use_ep"] and f"listening on {port}" in r.stdout
    finally:
        srv.close()
    (tmp_path / "calls").unlink()
    r, calls = run(tmp_path, UNSET, AW_SETUP_PORTS=str(port))  # the socket is closed now
    assert calls == ["set", "use_ep"] and "pod set up" not in r.stdout
    assert f"nothing is listening on: {port}" in r.stderr
