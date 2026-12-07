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
    def __init__(self, rc=0, out=""):
        self.returncode, self.stdout = rc, out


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
    assert cli.cmd_restore([str(out), "--yes"], dest=src, runner=lambda a: Done(1)) == 0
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
    assert cli.cmd_restore([str(out)], dest=src, runner=lambda a: Done(1)) == 1
    assert marker.read_text() == "changed"


def test_restore_rejects_path_traversal(tmp_path):
    evil = tmp_path / "evil.tar.gz"
    payload = tmp_path / "p.txt"
    payload.write_text("x")
    with tarfile.open(evil, "w:gz") as t:
        t.add(str(payload), arcname="../escaped.txt")
    dest = tmp_path / "data"
    assert cli.cmd_restore([str(evil), "--yes"], dest=dest, runner=lambda a: Done(1)) == 1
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
