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
