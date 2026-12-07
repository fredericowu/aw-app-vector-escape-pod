#!/usr/bin/env python3
"""Announce ``escapepod.local`` on the LAN so a Vector robot can find its Escape Pod.

Vector's firmware looks its server up by the mDNS name ``escapepod.local``. A
robot that cannot resolve that name never contacts the server at all (activation
fails with "authorization failed" and no packet reaches the pod). wire-pod can
announce the name itself, but only when its mDNS packets actually reach the LAN.
That is true for a container using host networking on Linux, and false for any
container that lives behind a VM or a bridge (macOS podman/Docker Desktop,
rootless bridge networking). In those setups this helper runs on the HOST and
publishes the name for the container, whose own mDNS is switched off
(``DISABLE_MDNS=true``).

Standard library only, Python 3.8+. Works with the Python that ships on macOS.

    escapepod_announce.py ip                 # print the LAN IPv4 that would be announced
    escapepod_announce.py run                # announce in the foreground (supervised, IP-change aware)
    escapepod_announce.py status             # resolve the name + probe the robot-facing ports, exit 0 when healthy
    escapepod_announce.py doctor             # read-only host check: name, ports, login service, macOS sleep; prints fixes
    escapepod_announce.py install            # run at login: launchd (macOS) / systemd --user (Linux)
    escapepod_announce.py uninstall
    ... --name escapepod --ip 192.168.1.50 --port 8084 --dry-run

Backends: macOS ``dns-sd -P`` (built in), Linux ``avahi-publish -a`` (package
``avahi-utils``). Nothing here is specific to one network or one person: the IP
is auto-detected from the default route unless ``--ip`` / ``ESCAPEPOD_ANNOUNCE_IP``
is given.
"""
from __future__ import annotations

import argparse
import json
import os
import platform
import plistlib
import shutil
import signal
import socket
import subprocess
import sys
import time
from pathlib import Path

DEFAULT_NAME = "escapepod"
DEFAULT_PORT = 8084
POD_PORTS = (80, 443, 8084)
SERVICE_TYPE = "_app-proto._tcp"
LABEL = "com.aw.vector-escape-pod-announcer"
UNIT = "aw-vector-escape-pod-announcer.service"
INSTALL_DIR = Path.home() / ".local" / "share" / "aw-vector-escape-pod"
IP_RECHECK_SECONDS = 30


class AnnounceError(Exception):
    """A condition the user can fix; printed without a traceback."""


def is_usable_ipv4(ip):
    parts = ip.split(".")
    if len(parts) != 4 or not all(p.isdigit() and 0 <= int(p) <= 255 for p in parts):
        return False
    first, second = int(parts[0]), int(parts[1])
    if first in (0, 127) or first >= 224:
        return False
    return not (first == 169 and second == 254)


def detect_ip():
    """The IPv4 of the interface that owns the default route.

    A UDP ``connect`` selects a route without sending a packet, so this works
    offline and never touches the network.
    """
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        s.connect(("192.0.2.1", 9))  # TEST-NET-1, never routed anywhere
        ip = s.getsockname()[0]
    except OSError as exc:
        raise AnnounceError("no default route, cannot detect the LAN IP; pass --ip") from exc
    finally:
        s.close()
    if not is_usable_ipv4(ip):
        raise AnnounceError("detected address %s is not a LAN IPv4; pass --ip" % ip)
    return ip


def resolve_ip(explicit):
    ip = explicit or os.environ.get("ESCAPEPOD_ANNOUNCE_IP") or ""
    if ip:
        if not is_usable_ipv4(ip):
            raise AnnounceError("%r is not a usable IPv4 address" % ip)
        return ip
    return detect_ip()


def announce_command(system, name, ip, port):
    """argv that publishes ``<name>.local -> ip`` on this host's LAN."""
    host = "%s.local" % name
    if system == "Darwin":
        # -P publishes a proxy registration, which also registers the A record
        # for <host>. The service entry itself is only the vehicle for it.
        return ["dns-sd", "-P", name, SERVICE_TYPE, "local", str(port), host, ip]
    if system == "Linux":
        return ["avahi-publish", "-a", "-R", host, ip]
    raise AnnounceError("unsupported OS %r: run wire-pod with host networking and "
                        "DISABLE_MDNS=false instead" % system)


def backend_binary(system):
    return {"Darwin": "dns-sd", "Linux": "avahi-publish"}.get(system)


def check_backend(system):
    binary = backend_binary(system)
    if binary and not shutil.which(binary):
        hint = " (install the 'avahi-utils' package)" if system == "Linux" else ""
        raise AnnounceError("%s not found on PATH%s" % (binary, hint))


def cmd_run(args, system):
    ip_pinned = bool(args.ip or os.environ.get("ESCAPEPOD_ANNOUNCE_IP"))
    ip = resolve_ip(args.ip)
    argv = announce_command(system, args.name, ip, args.port)
    if args.dry_run:
        print(" ".join(argv))
        return 0
    check_backend(system)
    stop = []
    child = [None]

    def on_signal(signum, _frame):
        stop.append(signum)
        if child[0] and child[0].poll() is None:
            child[0].terminate()

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)
    while not stop:
        print("announcing %s.local -> %s" % (args.name, ip), flush=True)
        child[0] = subprocess.Popen(argv)
        deadline = time.monotonic() + IP_RECHECK_SECONDS
        while not stop and child[0].poll() is None:
            time.sleep(0.5)
            if ip_pinned or time.monotonic() < deadline:
                continue
            deadline = time.monotonic() + IP_RECHECK_SECONDS
            try:
                now = detect_ip()
            except AnnounceError:
                continue  # transient (wifi flap): keep the current announcement
            if now != ip:
                print("LAN IP changed %s -> %s, re-announcing" % (ip, now), flush=True)
                ip = now
                argv = announce_command(system, args.name, ip, args.port)
                child[0].terminate()
        if child[0].poll() is None:
            child[0].terminate()
        child[0].wait()
        if not stop:
            time.sleep(2)  # the backend died on its own: restart, but never spin
    return 0


def lookup(name, timeout=4.0):
    """IPv4 addresses ``<name>.local`` currently resolves to, via the OS resolver."""
    host = "%s.local" % name
    old = socket.getdefaulttimeout()
    socket.setdefaulttimeout(timeout)
    try:
        infos = socket.getaddrinfo(host, None, socket.AF_INET)
    except OSError:
        infos = []
    finally:
        socket.setdefaulttimeout(old)
    found = sorted({i[4][0] for i in infos})
    if not found and shutil.which("avahi-resolve"):
        try:
            out = subprocess.run(["avahi-resolve", "-4", "-n", host], capture_output=True,
                                 text=True, timeout=timeout + 2).stdout.split()
            found = [out[1]] if len(out) >= 2 else []
        except (OSError, subprocess.TimeoutExpired):
            found = []
    return found


def probe(ip, port, timeout=2.0):
    try:
        with socket.create_connection((ip, port), timeout=timeout):
            return True
    except OSError:
        return False


def cmd_status(args, _system):
    expected = resolve_ip(args.ip)
    resolved = lookup(args.name)
    ports = {str(p): probe(expected, p) for p in POD_PORTS}
    report = {
        "name": "%s.local" % args.name,
        "expected_ip": expected,
        "resolved_ips": resolved,
        "name_ok": expected in resolved,
        "ports": ports,
        "ports_ok": all(ports.values()),
    }
    print(json.dumps(report, indent=2))
    return 0 if report["name_ok"] and report["ports_ok"] else 1


def service_status_argv(system):
    """argv that asks the OS whether the login service is loaded (never changes it)."""
    if system == "Darwin":
        return ["launchctl", "print", "gui/%d/%s" % (os.getuid(), LABEL)]
    if system == "Linux":
        return ["systemctl", "--user", "is-enabled", UNIT]
    return None


def sleep_status_argv(system):
    return ["pmset", "-g"] if system == "Darwin" else None


def parse_pmset_sleep(text):
    """Minutes before the Mac sleeps (0 = never) from ``pmset -g`` output, else None."""
    for line in text.splitlines():
        parts = line.split()
        if len(parts) >= 2 and parts[0] == "sleep" and parts[1].isdigit():
            return int(parts[1])
    return None


def run_quiet(argv, timeout=8):
    try:
        return subprocess.run(argv, capture_output=True, text=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
        return None


def doctor_checks(args, system, runner=None):
    """Read-only host checks. Each is {id, ok, level, detail, fix}; fixes are text only."""
    runner = runner or run_quiet
    me = Path(__file__).name
    checks = []

    def add(cid, ok, detail, fix="", level=None):
        checks.append({"id": cid, "ok": ok, "level": level or ("ok" if ok else "fail"),
                       "detail": detail, "fix": "" if ok else fix})

    try:
        expected = resolve_ip(args.ip)
    except AnnounceError as exc:
        expected = None
        add("lan_ip", False, str(exc), "connect to the LAN or pass --ip <this host's IPv4>")
    if expected is None:
        for cid in ["name"] + ["port_%d" % p for p in POD_PORTS]:
            add(cid, False, "unavailable: no LAN IP", "fix lan_ip first")
    else:
        resolved = lookup(args.name)
        add("name", expected in resolved,
            "%s.local -> %s (expected %s)" % (args.name, ",".join(resolved) or "no answer", expected),
            "run '%s install' so the name is announced, and check that this host's firewall "
            "allows mDNS (UDP 5353)" % me)
        for port in POD_PORTS:
            up = probe(expected, port)
            add("port_%d" % port, up, "%s:%d %s" % (expected, port, "open" if up else "closed"),
                "start the Escape Pod container and check that port %d is published on the host"
                % port)

    argv = service_status_argv(system)
    if argv is None:
        add("login_service", False, "unsupported OS %r" % system, "see the README for this OS")
    else:
        done = runner(argv)
        loaded = done is not None and done.returncode == 0 and (
            system != "Linux" or done.stdout.strip() == "enabled")
        add("login_service", loaded,
            "announcer %s at login" % ("starts" if loaded else "is not set to start"),
            "run '%s install' (keeps the name announced after a reboot)" % me)

    argv = sleep_status_argv(system)
    if argv:
        done = runner(argv)
        minutes = parse_pmset_sleep(done.stdout) if done is not None else None
        if minutes is None:
            add("mac_sleep", False, "could not read the sleep setting from pmset",
                "run 'pmset -g' and confirm 'sleep' is 0", level="warn")
        else:
            add("mac_sleep", minutes == 0,
                "system sleep after %s" % ("never" if minutes == 0 else "%d min" % minutes),
                "keep the Mac awake so the pod answers the robot: sudo pmset -a sleep 0 "
                "(printed only, this command never applies it)")
    return checks


def cmd_doctor(args, system):
    checks = doctor_checks(args, system)
    ok = all(c["ok"] or c["level"] == "warn" for c in checks)
    print(json.dumps({"ok": ok, "name": "%s.local" % args.name, "checks": checks}, indent=2))
    for c in checks:
        if not c["ok"]:
            print("fix %s: %s" % (c["id"], c["fix"]), file=sys.stderr)
    return 0 if ok else 1


def cmd_ip(args, _system):
    print(resolve_ip(args.ip))
    return 0


def service_argv(args, script):
    argv = [sys.executable, str(script), "run", "--name", args.name, "--port", str(args.port)]
    if args.ip:
        argv += ["--ip", args.ip]
    return argv


def plist_text(argv, log):
    return plistlib.dumps(
        {
            "Label": LABEL,
            "ProgramArguments": list(argv),
            "RunAtLoad": True,
            "KeepAlive": True,
            "StandardOutPath": log,
            "StandardErrorPath": log,
        }
    ).decode("utf-8")


def systemd_quote(arg):
    """Quote one ExecStart word: `%` and `$` are expanded by systemd, so double them."""
    arg = arg.replace("\\", "\\\\").replace('"', '\\"').replace("%", "%%").replace("$", "$$")
    return '"%s"' % arg


def unit_text(argv):
    return (
        "[Unit]\nDescription=Announce escapepod.local for the Vector Escape Pod\n"
        "After=network-online.target\nWants=network-online.target\n\n"
        "[Service]\nExecStart=%s\nRestart=always\nRestartSec=5\n\n"
        "[Install]\nWantedBy=default.target\n" % " ".join(systemd_quote(a) for a in argv)
    )


def sh(argv, dry, check=True):
    print("+ " + " ".join(argv))
    if dry:
        return 0
    return subprocess.run(argv, check=check).returncode


def installed_script(src):
    return INSTALL_DIR / src.name


def cmd_install(args, system):
    src = Path(__file__).resolve()
    dst = installed_script(src)
    argv = service_argv(args, dst)
    if system == "Darwin":
        agent = Path.home() / "Library" / "LaunchAgents" / (LABEL + ".plist")
        text = plist_text(argv, str(INSTALL_DIR / "announcer.log"))
        target = "gui/%d" % os.getuid()
    elif system == "Linux":
        agent = Path.home() / ".config" / "systemd" / "user" / UNIT
        text = unit_text(argv)
        target = None
    else:
        raise AnnounceError("unsupported OS %r" % system)
    if not args.dry_run:
        check_backend(system)
        INSTALL_DIR.mkdir(parents=True, exist_ok=True)
        if src != dst.resolve():  # rerun from the installed copy: nothing to copy
            shutil.copyfile(src, dst)
        os.chmod(dst, 0o755)
        agent.parent.mkdir(parents=True, exist_ok=True)
        agent.write_text(text)
    else:
        print("would copy %s -> %s and write %s:\n%s" % (src, dst, agent, text))
    if system == "Darwin":
        sh(["launchctl", "bootout", target + "/" + LABEL], args.dry_run, check=False)
        sh(["launchctl", "bootstrap", target, str(agent)], args.dry_run)
    else:
        sh(["systemctl", "--user", "daemon-reload"], args.dry_run)
        sh(["systemctl", "--user", "enable", "--now", UNIT], args.dry_run)
        print("note: run 'loginctl enable-linger $USER' so it also starts without a login session")
    return 0


def cmd_uninstall(args, system):
    if system == "Darwin":
        agent = Path.home() / "Library" / "LaunchAgents" / (LABEL + ".plist")
        sh(["launchctl", "bootout", "gui/%d/%s" % (os.getuid(), LABEL)], args.dry_run, check=False)
    elif system == "Linux":
        agent = Path.home() / ".config" / "systemd" / "user" / UNIT
        sh(["systemctl", "--user", "disable", "--now", UNIT], args.dry_run, check=False)
    else:
        raise AnnounceError("unsupported OS %r" % system)
    if not args.dry_run:
        agent.unlink(missing_ok=True)
        shutil.rmtree(INSTALL_DIR, ignore_errors=True)
    return 0


COMMANDS = {"run": cmd_run, "status": cmd_status, "ip": cmd_ip, "doctor": cmd_doctor,
            "install": cmd_install, "uninstall": cmd_uninstall}


def build_parser():
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    p.add_argument("command", choices=sorted(COMMANDS))
    p.add_argument("--name", default=DEFAULT_NAME, help="mDNS host label (default: escapepod)")
    p.add_argument("--ip", default="", help="IPv4 to announce (default: auto-detect)")
    p.add_argument("--port", type=int, default=DEFAULT_PORT,
                   help="port advertised on the proxy service entry (default: 8084)")
    p.add_argument("--dry-run", action="store_true", help="print what would happen, change nothing")
    return p


def main(argv=None):
    args = build_parser().parse_args(argv)
    try:
        return COMMANDS[args.command](args, platform.system())
    except AnnounceError as exc:
        print("error: %s" % exc, file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
