import importlib.util
import json
import os
import stat
import tarfile
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parent.parent
spec = importlib.util.spec_from_file_location("vep_cli", ROOT / "commands" / "vector_escape_pod.py")
cli = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cli)


class Done:
    def __init__(self, rc=0, out="", err=""):
        self.returncode, self.stdout, self.stderr = rc, out, err


def tree(root):
    (root / "chipper" / "jdocs").mkdir(parents=True)
    (root / "chipper" / "jdocs" / "botSdkInfo.json").write_text('{"robots":[{"esn":"x"}]}')
    (root / "session-certs").mkdir()
    (root / "session-certs" / "robot.cert").write_bytes(b"\x00\x01cert")
    (root / "vosk" / "models" / "en").mkdir(parents=True)
    (root / "vosk" / "models" / "en" / "am.bin").write_bytes(b"x" * 100)
    return root


def snapshot(root, skip=()):
    return {str(p.relative_to(root)): p.read_bytes() for p in sorted(root.rglob("*"))
            if p.is_file() and not any(s in p.parts for s in skip)}


def wipe(root):
    for p in sorted(root.rglob("*"), reverse=True):
        p.unlink() if p.is_file() else p.rmdir()


def test_backup_is_0600_and_leaves_models_out(tmp_path):
    src = tree(tmp_path / "data")
    out = tmp_path / "b" / "backup.tar.gz"
    cli.make_backup(src, out)
    assert stat.S_IMODE(os.stat(out).st_mode) == 0o600
    names = tarfile.open(out).getnames()
    assert "chipper/jdocs/botSdkInfo.json" in names and "session-certs/robot.cert" in names
    assert not any("vosk" in n or "am.bin" in n for n in names)


def test_backup_wipe_restore_is_byte_identical(tmp_path):
    src = tree(tmp_path / "data")
    before = snapshot(src, skip=("vosk",))
    out = tmp_path / "backup.tar.gz"
    assert cli.cmd_backup(["--out", str(out)], src=src) == 0
    wipe(src)
    assert not any(src.iterdir())
    assert cli.cmd_restore([str(out), "--yes"], dest=src, runner=lambda a: Done(1, "", "No such object")) == 0
    assert snapshot(src) == before


def test_restore_refuses_while_pod_runs(tmp_path, capsys):
    src = tree(tmp_path / "data")
    out = tmp_path / "b.tar.gz"
    cli.make_backup(src, out)
    marker = src / "chipper" / "jdocs" / "botSdkInfo.json"
    marker.write_text("changed")
    rc = cli.cmd_restore([str(out), "--yes"], dest=src, runner=lambda a: Done(0, "true\n"))
    assert rc == 1 and marker.read_text() == "changed"
    assert "running" in capsys.readouterr().err


def test_restore_needs_yes(tmp_path):
    src = tree(tmp_path / "data")
    out = tmp_path / "b.tar.gz"
    cli.make_backup(src, out)
    marker = src / "chipper" / "jdocs" / "botSdkInfo.json"
    marker.write_text("changed")
    assert cli.cmd_restore([str(out)], dest=src, runner=lambda a: Done(1, "", "No such object")) == 1
    assert marker.read_text() == "changed"


def test_restore_rejects_path_traversal(tmp_path):
    evil = tmp_path / "evil.tar.gz"
    payload = tmp_path / "p.txt"
    payload.write_text("x")
    with tarfile.open(evil, "w:gz") as t:
        t.add(str(payload), arcname="../escaped.txt")
    dest = tmp_path / "data"
    assert cli.cmd_restore([str(evil), "--yes"], dest=dest, runner=lambda a: Done(1, "", "No such object")) == 1
    assert not (tmp_path / "escaped.txt").exists()


def test_backup_unreadable_file_discards_archive(tmp_path, monkeypatch):
    src = tree(tmp_path / "data")
    real = tarfile.TarFile.add

    def flaky(self, name, *a, **k):
        if name.endswith("robot.cert"):
            raise PermissionError(13, "Permission denied")
        return real(self, name, *a, **k)
    monkeypatch.setattr(tarfile.TarFile, "add", flaky)
    out = tmp_path / "b.tar.gz"
    with pytest.raises(RuntimeError, match="docker exec"):
        cli.make_backup(src, out)
    assert not out.exists()


APPS = [{"slug": s} for s in ("vector-escape-pod", "agents-platform-runners", "mcp-gateway")]


def fake_client(selfcheck_ok=True, apps=APPS):
    def client(method, path):
        if path == "/api/apps":
            return 200, apps
        row = {"app": "vector-escape-pod", "label": "Escape Pod self-check", "ok": selfcheck_ok,
               "detail": {"ok": selfcheck_ok, "pending": [] if selfcheck_ok else
                          ["stt_service: pick a speech service"]}}
        return 200, {"app_checks": [row]}
    return client


def agents_runner(resume=True, present=True):
    agents = [{"slug": "vector", "params": {"resume_by_user": resume}}] if present else []
    return lambda argv, timeout=15: Done(0, json.dumps(agents))


def checks_of(capsys):
    return {c["id"]: c for c in json.loads(capsys.readouterr().out)["checks"]}


def test_doctor_green(capsys):
    rc = cli.cmd_doctor(["--json"], client=fake_client(), runner=agents_runner())
    report = json.loads(capsys.readouterr().out)
    assert rc == 0 and report["ok"]
    assert {c["id"] for c in report["checks"]} >= {"app_installed", "pod_selfcheck", "agent_row", "host"}


def test_doctor_red_names_pending_and_agent_problems(capsys):
    rc = cli.cmd_doctor(["--json"], client=fake_client(False), runner=agents_runner(resume=False))
    checks = checks_of(capsys)
    assert rc == 1
    assert not checks["pod_selfcheck"]["ok"] and "stt_service" in checks["pending"]["detail"]
    assert not checks["agent_row"]["ok"]


def test_doctor_missing_agent_and_missing_deps(capsys):
    rc = cli.cmd_doctor(["--json"], client=fake_client(apps=[{"slug": "vector-escape-pod"}]),
                        runner=agents_runner(present=False))
    checks = checks_of(capsys)
    assert rc == 1
    assert not checks["dep_mcp-gateway"]["ok"] and not checks["agent_row"]["ok"]


def test_doctor_does_not_claim_the_host_was_checked(capsys):
    cli.cmd_doctor(["--json"], client=fake_client(), runner=agents_runner())
    host = checks_of(capsys)["host"]
    assert host["level"] == "warn" and "escapepod_announce.py doctor" in host["detail"]


@pytest.mark.parametrize("answer", [None, Done(1, "", "Cannot connect to the Docker daemon"),
                                    Done(0, "weird\n")])
def test_restore_aborts_when_pod_state_is_unknown(tmp_path, answer):
    src = tree(tmp_path / "data")
    out = tmp_path / "b.tar.gz"
    cli.make_backup(src, out)
    marker = src / "chipper" / "jdocs" / "botSdkInfo.json"
    marker.write_text("changed")
    assert cli.cmd_restore([str(out), "--yes"], dest=src, runner=lambda a: answer) == 1
    assert marker.read_text() == "changed"


def test_restore_proceeds_when_container_is_absent_or_stopped(tmp_path):
    src = tree(tmp_path / "data")
    out = tmp_path / "b.tar.gz"
    cli.make_backup(src, out)
    for answer in (Done(1, "", "Error: No such object: aw-app-vector-escape-pod"),
                   Done(0, "false\n")):
        assert cli.cmd_restore([str(out), "--yes"], dest=src, runner=lambda a, d=answer: d) == 0


def test_failed_backup_keeps_the_previous_archive(tmp_path, monkeypatch):
    src = tree(tmp_path / "data")
    out = tmp_path / "backup.tar.gz"
    cli.make_backup(src, out)
    good = out.read_bytes()
    real = tarfile.TarFile.add

    def flaky(self, name, *a, **k):
        if name.endswith("robot.cert"):
            raise PermissionError(13, "Permission denied")
        return real(self, name, *a, **k)
    monkeypatch.setattr(tarfile.TarFile, "add", flaky)
    with pytest.raises(RuntimeError):
        cli.make_backup(src, out)
    assert out.read_bytes() == good
    assert [p.name for p in tmp_path.iterdir() if p.name.startswith(".backup")] == []


def test_backup_over_a_world_readable_file_is_still_0600(tmp_path):
    src = tree(tmp_path / "data")
    out = tmp_path / "backup.tar.gz"
    out.write_bytes(b"old")
    os.chmod(out, 0o644)
    cli.make_backup(src, out)
    assert stat.S_IMODE(os.stat(out).st_mode) == 0o600


def test_doctor_reports_an_unreachable_workspace_api(capsys):
    def down(method, path):
        raise ConnectionError("connection refused")
    rc = cli.cmd_doctor(["--json"], client=down, runner=agents_runner())
    report = json.loads(capsys.readouterr().out)
    assert rc == 1 and report["ok"] is False
    assert "connection refused" in report["checks"][0]["detail"]


def test_backup_without_an_out_value_is_a_usage_error(capsys):
    assert cli.cmd_backup(["--out"]) == 2
