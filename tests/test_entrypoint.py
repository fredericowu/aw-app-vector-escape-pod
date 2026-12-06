import os
import socket
import subprocess
import time
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent.parent / "container" / "aw-entrypoint.sh"


def run(app, data, cmd, interval="0.2"):
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data),
               AW_MIRROR_INTERVAL=interval)
    return subprocess.run(["bash", str(SCRIPT)] + cmd, env=env, capture_output=True, text=True,
                          timeout=20)


def layout(tmp_path):
    app, data = tmp_path / "app", tmp_path / "data"
    (app / "chipper").mkdir(parents=True)
    return app, data


def test_seeds_valid_empty_json_when_config_missing_or_empty(tmp_path):
    app, data = layout(tmp_path)
    assert run(app, data, ["true"]).returncode == 0
    cfg = data / "chipper" / "apiConfig.json"
    assert cfg.read_text().strip() == "{}"
    cfg.write_text("")
    run(app, data, ["true"])
    assert cfg.read_text().strip() == "{}"


def test_keeps_an_existing_config_untouched(tmp_path):
    app, data = layout(tmp_path)
    (data / "chipper").mkdir(parents=True)
    (data / "chipper" / "apiConfig.json").write_text('{"STT":{"language":"pt-BR"}}')
    run(app, data, ["true"])
    assert "pt-BR" in (data / "chipper" / "apiConfig.json").read_text()


def test_mirrors_a_regular_file_that_replaced_the_symlink(tmp_path):
    """wire-pod's rename-based write turns the symlink into a regular file; it must reach /data."""
    app, data = layout(tmp_path)
    (data / "chipper").mkdir(parents=True)
    (data / "chipper" / "apiConfig.json").write_text("{}")
    live = app / "chipper" / "apiConfig.json"
    live.write_text('{"pastinitialsetup":true}')  # a regular file, not a link
    run(app, data, ["true"])
    assert "pastinitialsetup" in (data / "chipper" / "apiConfig.json").read_text()


def test_watcher_mirrors_writes_made_while_the_pod_runs_and_exits_with_it(tmp_path):
    app, data = layout(tmp_path)
    live = app / "chipper" / "apiConfig.json"
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data), AW_MIRROR_INTERVAL="0.2")
    proc = subprocess.Popen(["bash", str(SCRIPT), "sleep", "3"], env=env)
    time.sleep(0.6)
    live.write_text('{"late":true}')
    time.sleep(1.2)
    assert "late" in (data / "chipper" / "apiConfig.json").read_text()
    assert proc.wait(timeout=10) == 0


def test_passes_arguments_through(tmp_path):
    app, data = layout(tmp_path)
    out = run(app, data, ["echo", "hello"])
    assert out.stdout.strip() == "hello"


def test_symlinked_config_is_not_copied_over_itself(tmp_path):
    app, data = layout(tmp_path)
    (data / "chipper").mkdir(parents=True)
    target = data / "chipper" / "apiConfig.json"
    target.write_text('{"keep":1}')
    (app / "chipper" / "apiConfig.json").symlink_to(target)
    assert run(app, data, ["true"]).returncode == 0
    assert target.read_text() == '{"keep":1}'


def test_final_mirror_catches_a_write_made_just_before_the_pod_exits(tmp_path):
    """The pod writes a regular file and exits before any poll: it must still reach /data."""
    app, data = layout(tmp_path)
    live = app / "chipper" / "apiConfig.json"
    out = run(app, data, ["bash", "-c", "printf '{\"setup\":true}' > %s" % live], interval="60")
    assert out.returncode == 0
    assert "setup" in (data / "chipper" / "apiConfig.json").read_text()


def test_exit_status_of_the_pod_is_propagated(tmp_path):
    app, data = layout(tmp_path)
    assert run(app, data, ["bash", "-c", "exit 7"]).returncode == 7


def test_sigterm_is_forwarded_and_triggers_a_final_mirror(tmp_path):
    app, data = layout(tmp_path)
    live = app / "chipper" / "apiConfig.json"
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data), AW_MIRROR_INTERVAL="60")
    cmd = "printf '{\"late\":1}' > %s; exec sleep 30" % live
    proc = subprocess.Popen(["bash", str(SCRIPT), "bash", "-c", cmd], env=env)
    time.sleep(1.0)
    proc.terminate()
    proc.wait(timeout=10)
    assert "late" in (data / "chipper" / "apiConfig.json").read_text()


def test_installs_vic_cloud_into_the_volume_without_overwriting(tmp_path, monkeypatch):
    app, data = layout(tmp_path)
    src = tmp_path / "vic-cloud"
    src.write_bytes(b"\x7fELFv1")
    monkeypatch.setenv("AW_VIC_CLOUD", str(src))
    run(app, data, ["true"])
    dest = data / "vector-cloud" / "build" / "vic-cloud"
    assert dest.read_bytes() == b"\x7fELFv1" and os.access(dest, os.X_OK)
    dest.write_bytes(b"\x7fELFcustom")
    run(app, data, ["true"])
    assert dest.read_bytes() == b"\x7fELFcustom"


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def run_env(app, data, cmd, **extra):
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data), AW_MIRROR_INTERVAL="0.2")
    env.update(extra)
    return subprocess.run(["bash", str(SCRIPT)] + cmd, env=env, capture_output=True, text=True, timeout=20)


def fake_proxy(tmp_path, bind=True):
    """A stand-in helper: logs its env and (optionally) really listens, like the real one."""
    bin_ = tmp_path / "robotproxy"
    bin_.write_text(
        '#!/usr/bin/env python3\nimport os, socket, time\n'
        'open("%s/proxy.log", "a").write(os.environ["ROBOTPROXY_ROBOT_IP"] + " " + os.environ["ROBOTPROXY_LISTEN"] + "\\n")\n'
        'if %s:\n    h, p = os.environ["ROBOTPROXY_LISTEN"].split(":")\n'
        '    s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)\n'
        '    s.bind((h, int(p))); s.listen(5)\ntime.sleep(30)\n' % (tmp_path, bind))
    bin_.chmod(0o755)
    return bin_


def test_robot_ip_points_the_pods_https_client_at_the_redirecting_proxy(tmp_path):
    app, data = layout(tmp_path)
    r = run_env(app, data, ["sh", "-c", "echo $HTTPS_PROXY $NO_PROXY"], WIREPOD_ROBOT_IP="192.168.1.50",
                AW_ROBOTPROXY=str(fake_proxy(tmp_path)), AW_ROBOTPROXY_PORT=str(free_port()))
    assert r.returncode == 0
    assert "http://127.0.0.1:" in r.stdout and "localhost,127.0.0.1" in r.stdout
    assert "192.168.1.50 127.0.0.1:" in (tmp_path / "proxy.log").read_text()


def test_no_robot_ip_leaves_the_pod_network_untouched(tmp_path):
    app, data = layout(tmp_path)
    r = run_env(app, data, ["sh", "-c", "echo [$HTTPS_PROXY]"], AW_ROBOTPROXY=str(fake_proxy(tmp_path)),
                HTTPS_PROXY="")
    assert "[]" in r.stdout
    assert not (tmp_path / "proxy.log").exists()


def test_a_malformed_robot_ip_is_ignored_not_trusted(tmp_path):
    app, data = layout(tmp_path)
    r = run_env(app, data, ["sh", "-c", "echo [$HTTPS_PROXY]"], WIREPOD_ROBOT_IP="999.0.0.1",
                AW_ROBOTPROXY=str(fake_proxy(tmp_path)), HTTPS_PROXY="")
    assert "[]" in r.stdout and "ignoring" in r.stderr
    assert not (tmp_path / "proxy.log").exists()


def test_proxy_that_never_listens_is_not_exported_and_the_failure_is_reported(tmp_path):
    app, data = layout(tmp_path)
    r = run_env(app, data, ["sh", "-c", "echo [$HTTPS_PROXY]"], WIREPOD_ROBOT_IP="192.168.1.50",
                AW_ROBOTPROXY=str(fake_proxy(tmp_path, bind=False)), AW_ROBOTPROXY_PORT=str(free_port()),
                HTTPS_PROXY="http://egress.example:3128")
    assert "[http://egress.example:3128]" in r.stdout
    assert "NOT active" in r.stderr and "redirected" not in r.stdout


def fake_mcp(tmp_path):
    """Stand-in for vectormcp: records the env it started with (proves it predates the proxy export)."""
    bin_ = tmp_path / "vectormcp"
    bin_.write_text('#!/bin/sh\necho "port=$VECTORMCP_PORT proxy=[$HTTPS_PROXY]" >> %s/mcp.log\nexec sleep 30\n' % tmp_path)
    bin_.chmod(0o755)
    return bin_


def test_mcp_sidecar_is_started_without_the_robot_proxy_in_its_env(tmp_path):
    app, data = layout(tmp_path)
    r = run_env(app, data, ["sleep", "1"], WIREPOD_ROBOT_IP="192.168.1.50", AW_VECTORMCP=str(fake_mcp(tmp_path)),
                AW_ROBOTPROXY=str(fake_proxy(tmp_path)), AW_ROBOTPROXY_PORT=str(free_port()), HTTPS_PROXY="")
    assert r.returncode == 0
    assert "port=8765 proxy=[]" in (tmp_path / "mcp.log").read_text()


def test_a_missing_sidecar_binary_does_not_stop_the_pod(tmp_path):
    app, data = layout(tmp_path)
    r = run_env(app, data, ["true"], AW_VECTORMCP=str(tmp_path / "nope"))
    assert r.returncode == 0


def test_restart_flag_relaunches_the_pod_in_place_and_the_sidecar_survives(tmp_path):
    app, data = layout(tmp_path)
    flag = data / "vectormcp" / "restart-wirepod"
    # the "pod": log a start, drop the flag on the first run (as the wirepod_restart tool does), then idle
    pod = tmp_path / "pod.sh"
    pod.write_text('#!/bin/sh\necho start >> %s/pod.log\n[ "$(wc -l < %s/pod.log)" = 1 ] && touch %s\nsleep 8\n' % (tmp_path, tmp_path, flag))
    pod.chmod(0o755)
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data), AW_MIRROR_INTERVAL="0.2",
               AW_VECTORMCP=str(fake_mcp(tmp_path)))
    proc = subprocess.Popen(["bash", str(SCRIPT), str(pod)], env=env)
    try:
        for _ in range(60):
            log = tmp_path / "pod.log"
            if log.exists() and len(log.read_text().split()) >= 2:
                break
            time.sleep(0.25)
        assert len((tmp_path / "pod.log").read_text().split()) == 2, "pod was not relaunched"
        assert not flag.exists(), "flag must be consumed"
        assert proc.poll() is None, "the container (entrypoint) must keep running"
        assert (tmp_path / "mcp.log").read_text().count("port=") == 1, "sidecar must not restart with the pod"
    finally:
        proc.terminate()
        proc.wait(timeout=15)


def test_stopping_the_container_wins_over_a_pending_restart(tmp_path):
    app, data = layout(tmp_path)
    flag = data / "vectormcp" / "restart-wirepod"
    pod = tmp_path / "pod.sh"
    pod.write_text('#!/bin/sh\necho start >> %s/pod.log\nexec sleep 30\n' % tmp_path)
    pod.chmod(0o755)
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data), AW_MIRROR_INTERVAL="60")
    proc = subprocess.Popen(["bash", str(SCRIPT), str(pod)], env=env)
    time.sleep(1.0)
    flag.write_text("1")
    proc.terminate()
    proc.wait(timeout=15)
    assert (tmp_path / "pod.log").read_text().split() == ["start"], "a stop must not relaunch the pod"


def stt_env(tmp_path, **extra):
    app, data = layout(tmp_path)
    vosk, whisper = tmp_path / "chipper-vosk", tmp_path / "chipper-whisper"
    vosk.write_text("#!/bin/sh\n"); whisper.write_text("#!/bin/sh\n")
    vosk.chmod(0o755); whisper.chmod(0o755)
    (app / "chipper" / "chipper").write_text("stock")
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data), AW_MIRROR_INTERVAL="0.2",
               AW_CHIPPER_VOSK=str(vosk), AW_CHIPPER_WHISPER=str(whisper))
    env.pop("OPENAI_KEY", None)
    env.pop("WIREPOD_STT_SERVICE", None)
    env.update(extra)
    r = subprocess.run(["bash", str(SCRIPT), "sh", "-c", 'echo "svc=$WIREPOD_STT_SERVICE"'], env=env,
                       capture_output=True, text=True, timeout=20)
    return r, app / "chipper" / "chipper", vosk, whisper


def test_whisper_with_a_key_links_the_whisper_binary_and_never_logs_the_key(tmp_path):
    r, live, _, whisper = stt_env(tmp_path, WIREPOD_STT_SERVICE="whisper", OPENAI_KEY="sk-secret-123")
    assert r.returncode == 0 and "svc=whisper" in r.stdout
    assert live.is_symlink() and live.resolve() == whisper.resolve()
    assert "sk-secret-123" not in r.stdout + r.stderr


def test_whisper_without_a_key_logs_an_error_and_falls_back_to_vosk(tmp_path):
    r, live, vosk, _ = stt_env(tmp_path, WIREPOD_STT_SERVICE="whisper", OPENAI_KEY="")
    assert r.returncode == 0 and "svc=vosk" in r.stdout
    assert "ERROR" in r.stderr and "openai_api_key is empty" in r.stderr
    assert live.resolve() == vosk.resolve()


def test_whisper_without_the_binary_falls_back_to_vosk(tmp_path):
    app, data = layout(tmp_path)
    (app / "chipper" / "chipper").write_text("stock")
    env = dict(os.environ, AW_APP_ROOT=str(app), WIREPOD_DATA_DIR=str(data), WIREPOD_STT_SERVICE="whisper",
               OPENAI_KEY="k", AW_CHIPPER_WHISPER=str(tmp_path / "missing"), AW_CHIPPER_VOSK=str(tmp_path / "nope"))
    r = subprocess.run(["bash", str(SCRIPT), "sh", "-c", 'echo "svc=$WIREPOD_STT_SERVICE"'], env=env,
                       capture_output=True, text=True, timeout=20)
    assert "svc=vosk" in r.stdout and "is missing" in r.stderr
    assert (app / "chipper" / "chipper").read_text() == "stock"


def test_switching_back_to_vosk_restores_the_vosk_binary(tmp_path):
    r, live, vosk, whisper = stt_env(tmp_path, WIREPOD_STT_SERVICE="whisper", OPENAI_KEY="k")
    assert live.resolve() == whisper.resolve()
    env = dict(os.environ, AW_APP_ROOT=str(live.parent.parent), WIREPOD_DATA_DIR=str(tmp_path / "data"),
               WIREPOD_STT_SERVICE="vosk", AW_CHIPPER_VOSK=str(vosk), AW_CHIPPER_WHISPER=str(whisper))
    subprocess.run(["bash", str(SCRIPT), "true"], env=env, capture_output=True, text=True, timeout=20)
    assert live.resolve() == vosk.resolve()


def test_tts_openai_with_the_vosk_build_warns_that_it_is_inert(tmp_path):
    r, _, _, _ = stt_env(tmp_path, WIREPOD_STT_SERVICE="vosk", AW_TTS_SERVICE="auto", OPENAI_KEY="sk-secret-123")
    assert r.returncode == 0 and "WARNING tts_service=auto needs stt_service=whisper" in r.stderr
    assert "sk-secret-123" not in r.stdout + r.stderr


def test_tts_vector_or_unset_is_silent_on_the_vosk_build(tmp_path):
    for tts in ("vector", ""):
        sub = tmp_path / ("run-" + (tts or "unset"))
        sub.mkdir()
        r, _, _, _ = stt_env(sub, WIREPOD_STT_SERVICE="vosk", AW_TTS_SERVICE=tts)
        assert "tts_service" not in r.stderr
