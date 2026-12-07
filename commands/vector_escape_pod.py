"""``aw-workspace-cli vector-escape-pod`` -- this app's own CLI command.

Auto-discovered from ``<apps_root>/vector-escape-pod/commands/``.

    aw-workspace-cli vector-escape-pod doctor [--json]
    aw-workspace-cli vector-escape-pod backup [--out FILE]
    aw-workspace-cli vector-escape-pod restore FILE [--yes]

``doctor`` aggregates what the workspace can see without touching the robot:
the pod's own self-check row, the app's install state, the ``vector`` agent
row (and its ``resume_by_user`` param) and the dependency apps. The host side
(``escapepod.local``, ports, login service, Mac sleep) is NOT visible from a
workspace container; it prints the command to run on the host instead of
pretending to have checked it.

``backup`` archives the app data dir (pairing files, certificates, settings)
minus the speech models, which are re-downloaded, to a 0600 file. ``restore``
refuses while the pod container runs, and refuses archive members that would
land outside the data dir.
"""
from __future__ import annotations

import json
import os
import subprocess
import sys
import tarfile
import tempfile
import time
from pathlib import Path

COMMAND = "vector-escape-pod"
DESCRIPTION = "Escape Pod: doctor, backup and restore"

APP_ID = "vector-escape-pod"
CONTAINER = "aw-app-vector-escape-pod"
AGENT_SLUG = "vector"
DEPENDENCY_APPS = ("agents-platform-runners", "mcp-gateway")
#: Directory names below the data dir that hold re-downloadable speech models.
MODEL_DIRS = {"vosk", "whisper", "models"}
HOST_HINT = ("python3 ~/.local/share/aw-vector-escape-pod/escapepod_announce.py doctor "
             "(run it on the Mac or Linux host that runs the pod)")


def _usage() -> int:
    print(__doc__.split("\n\n", 1)[1].strip())
    return 2


# --- data dir ---------------------------------------------------------------

def data_dir() -> Path:
    home = os.environ.get("AW_WORKSPACE_HOME") or "/opt/aw-workspace/.aw-workspace"
    return Path(home) / "data" / APP_ID / "data"


def excluded(rel: Path) -> bool:
    return any(part in MODEL_DIRS for part in rel.parts)


def make_backup(src: Path, out: Path) -> int:
    """Write a gzip tar of ``src`` (minus speech models) to ``out`` with mode 0600."""
    if not src.is_dir():
        raise RuntimeError("data dir %s does not exist" % src)
    out.parent.mkdir(parents=True, exist_ok=True)
    # Build beside the destination (mkstemp creates it 0600) and replace it only
    # once the archive closed cleanly: an old backup survives a failed run.
    fd, tmp_name = tempfile.mkstemp(prefix=".%s." % out.name, dir=str(out.parent))
    tmp = Path(tmp_name)
    count, unreadable = 0, []
    try:
        with os.fdopen(fd, "wb") as raw, tarfile.open(fileobj=raw, mode="w:gz") as tar:
            for path in sorted(src.rglob("*")):
                rel = path.relative_to(src)
                if excluded(rel):
                    continue
                try:
                    tar.add(str(path), arcname=str(rel), recursive=False)
                    count += 1
                except OSError as exc:
                    unreadable.append("%s (%s)" % (rel, exc.strerror or exc))
        if unreadable:
            raise RuntimeError(
                "%d file(s) not readable from the workspace (data dir ownership), backup "
                "discarded, any previous archive kept: %s. Run the archive inside the pod "
                "container instead: docker exec %s tar -C /data -czf - . > FILE"
                % (len(unreadable), ", ".join(unreadable[:5]), CONTAINER))
        os.replace(str(tmp), str(out))
    except BaseException:
        tmp.unlink(missing_ok=True)
        raise
    return count


def safe_members(tar: tarfile.TarFile, dest: Path):
    root = dest.resolve()
    for m in tar.getmembers():
        target = (dest / m.name).resolve()
        if root != target and root not in target.parents:
            raise RuntimeError("archive member %r escapes the data dir" % m.name)
        if m.issym() or m.islnk() or m.isdev():
            raise RuntimeError("archive member %r is a link or device, refusing" % m.name)
        yield m


def restore_backup(archive: Path, dest: Path) -> int:
    if not archive.is_file():
        raise RuntimeError("%s is not a file" % archive)
    dest.mkdir(parents=True, exist_ok=True)
    with tarfile.open(str(archive), "r:gz") as tar:
        members = list(safe_members(tar, dest))
        # members were validated above; keep modes (certs and tokens stay 0600)
        kwargs = {"filter": "fully_trusted"} if hasattr(tarfile, "fully_trusted_filter") else {}
        tar.extractall(str(dest), members=members, **kwargs)
    return len(members)


def pod_state(runner=None) -> str:
    """'running', 'stopped', 'absent' or 'unknown' (inspect failed for any other reason)."""
    runner = runner or _run
    done = runner(["docker", "inspect", "-f", "{{.State.Running}}", CONTAINER])
    if done is None:
        return "unknown"
    if done.returncode == 0:
        out = done.stdout.strip()
        return {"true": "running", "false": "stopped"}.get(out, "unknown")
    if "no such" in (getattr(done, "stderr", "") or "").lower():
        return "absent"
    return "unknown"


def _run(argv, timeout=15):
    try:
        return subprocess.run(argv, capture_output=True, text=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
        return None


# --- doctor -----------------------------------------------------------------

def row(cid, ok, detail, fix="", level=None):
    return {"id": cid, "ok": ok, "level": level or ("ok" if ok else "fail"),
            "detail": detail, "fix": "" if ok else fix}


def doctor_rows(client, runner=None):
    """Rows from the workspace API. ``client(method, path)`` -> (status, body)."""
    runner = runner or _run
    rows = []

    status, apps = client("GET", "/api/apps")
    if status != 200:
        apps = []
    elif isinstance(apps, dict):
        apps = apps.get("apps", [])
    slugs = {a.get("slug") for a in apps if isinstance(a, dict)}
    rows.append(row("app_installed", APP_ID in slugs, "app %s %s" % (
        APP_ID, "installed" if APP_ID in slugs else "not installed"),
        "aw-workspace-cli marketplace install %s" % APP_ID))
    for dep in DEPENDENCY_APPS:
        rows.append(row("dep_" + dep, dep in slugs, "%s %s" % (
            dep, "installed" if dep in slugs else "not installed"),
            "aw-workspace-cli marketplace install %s" % dep))

    status, report = client("GET", "/api/apps/-/doctor")
    mine = [r for r in (report or {}).get("app_checks", []) if r.get("app") == APP_ID] \
        if status == 200 and isinstance(report, dict) else []
    if not mine:
        rows.append(row("pod_selfcheck", False,
                        "no self-check row (app stopped, not loaded, or doctor unreachable: %s)"
                        % status, "aw-workspace-cli start %s, then re-run" % APP_ID))
    for r in mine:
        detail = r.get("detail")
        pending = detail.get("pending") if isinstance(detail, dict) else None
        rows.append(row("pod_selfcheck", bool(r.get("ok")),
                        "%s: %s" % (r.get("label"), "ok" if r.get("ok") else
                                    ("%d pending" % len(pending) if pending else str(detail)[:200])),
                        "see the pending rows below" if pending else "see the self-check route"))
        for p in pending or []:
            rows.append(row("pending", False, str(p), str(p)))

    done = runner(["aw-workspace-cli", "agents-platform", "agents", "list", "--json"], timeout=60)
    agents = None
    if done is not None and done.returncode == 0:
        try:
            agents = json.loads(done.stdout)
        except ValueError:
            agents = None
    if agents is None:
        rows.append(row("agent_row", False, "could not read the agent list",
                        "run: aw-workspace-cli agents-platform agents list", level="warn"))
    else:
        agent = next((a for a in agents if a.get("slug") == AGENT_SLUG), None)
        if agent is None:
            rows.append(row("agent_row", False, "agent %r not found" % AGENT_SLUG,
                            "reinstall or update the app so it seeds the agent"))
        else:
            resume = bool((agent.get("params") or {}).get("resume_by_user"))
            rows.append(row("agent_row", resume,
                            "agent %r present, resume_by_user=%s" % (AGENT_SLUG, resume),
                            "update the app so the agent reconciles resume_by_user=true"))
    rows.append(row("host", True, "not visible from the workspace container; run on the host: "
                    + HOST_HINT, level="warn"))
    return rows


def cmd_doctor(rest, client=None, runner=None, out=print):
    as_json = "--json" in rest
    if client is None:
        from src.cli import local_client
        client = lambda m, p: local_client.request(m, p, timeout=60.0)  # noqa: E731
    try:
        rows = doctor_rows(client, runner)
    except Exception as exc:  # noqa: BLE001 -- transport errors must still produce a report
        rows = [row("workspace_api", False, "the workspace API did not answer: %s" % exc,
                    "check: aw-workspace-cli status")]
    ok = all(r["ok"] or r["level"] == "warn" for r in rows)
    if as_json:
        out(json.dumps({"ok": ok, "checks": rows}, indent=2))
    else:
        for r in rows:
            mark = "ok " if r["ok"] else ("!  " if r["level"] == "warn" else "x  ")
            out("%s %s: %s" % (mark, r["id"], r["detail"]))
            if r["fix"]:
                out("     fix: %s" % r["fix"])
    return 0 if ok else 1


# --- backup / restore -------------------------------------------------------

def cmd_backup(rest, src=None):
    out = None
    if "--out" in rest:
        idx = rest.index("--out") + 1
        if idx >= len(rest):
            return _usage()
        out = Path(rest[idx])
    out = out or Path.cwd() / ("vector-escape-pod-%s.tar.gz" % time.strftime("%Y%m%d-%H%M%S"))
    try:
        n = make_backup(src or data_dir(), out)
    except (RuntimeError, OSError) as exc:
        print("error: %s" % exc, file=sys.stderr)
        return 1
    print("backed up %d entries to %s (mode 0600; contains robot tokens and certificates, "
          "keep it private)" % (n, out))
    return 0


def cmd_restore(rest, dest=None, runner=None):
    files = [a for a in rest if not a.startswith("--")]
    if len(files) != 1:
        return _usage()
    state = pod_state(runner)
    if state not in ("stopped", "absent"):
        print("error: the pod container %s is %s; restore needs it confirmed stopped: "
              "aw-workspace-cli stop %s" % (CONTAINER, state, APP_ID), file=sys.stderr)
        return 1
    if "--yes" not in rest:
        print("error: restore overwrites files in %s; re-run with --yes" % (dest or data_dir()),
              file=sys.stderr)
        return 1
    try:
        n = restore_backup(Path(files[0]), dest or data_dir())
    except (RuntimeError, OSError, tarfile.TarError) as exc:
        print("error: %s" % exc, file=sys.stderr)
        return 1
    print("restored %d entries; start the pod: aw-workspace-cli start %s" % (n, APP_ID))
    return 0


def run(args=None) -> int:
    args = list(args or [])
    if not args or args[0] in ("-h", "--help"):
        return _usage()
    sub, rest = args[0], args[1:]
    if sub == "doctor":
        return cmd_doctor(rest)
    if sub == "backup":
        return cmd_backup(rest)
    if sub == "restore":
        return cmd_restore(rest)
    return _usage()


if __name__ == "__main__":
    sys.exit(run(sys.argv[1:]))
