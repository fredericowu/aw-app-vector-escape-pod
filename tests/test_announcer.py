import json
import socket
import threading
from pathlib import Path

import escapepod_announce as ea
import pytest


def run(argv, capsys):
    rc = ea.main(argv)
    out = capsys.readouterr()
    return rc, out.out, out.err


@pytest.mark.parametrize("ip,ok", [
    ("192.168.1.50", True), ("10.0.0.7", True), ("127.0.0.1", False),
    ("169.254.3.4", False), ("0.0.0.0", False), ("224.0.0.251", False),
    ("300.1.1.1", False), ("abc", False), ("1.2.3", False),
])
def test_is_usable_ipv4(ip, ok):
    assert ea.is_usable_ipv4(ip) is ok


def test_macos_uses_dns_sd_proxy_registration():
    argv = ea.announce_command("Darwin", "escapepod", "192.168.1.50", 8084)
    assert argv == ["dns-sd", "-P", "escapepod", "_app-proto._tcp", "local", "8084",
                    "escapepod.local", "192.168.1.50"]


def test_linux_uses_avahi_address_record():
    assert ea.announce_command("Linux", "pod", "10.1.2.3", 8084) == [
        "avahi-publish", "-a", "-R", "pod.local", "10.1.2.3"]


def test_unsupported_os_is_a_clear_error():
    with pytest.raises(ea.AnnounceError, match="host networking"):
        ea.announce_command("Windows", "x", "10.0.0.1", 1)


def test_resolve_ip_precedence(monkeypatch):
    monkeypatch.setenv("ESCAPEPOD_ANNOUNCE_IP", "10.9.9.9")
    assert ea.resolve_ip("") == "10.9.9.9"
    assert ea.resolve_ip("192.168.1.50") == "192.168.1.50"
    with pytest.raises(ea.AnnounceError):
        ea.resolve_ip("not-an-ip")
    monkeypatch.delenv("ESCAPEPOD_ANNOUNCE_IP")
    monkeypatch.setattr(ea, "detect_ip", lambda: "10.0.0.2")
    assert ea.resolve_ip("") == "10.0.0.2"


def test_detect_ip_returns_usable_or_clear_error():
    try:
        assert ea.is_usable_ipv4(ea.detect_ip())
    except ea.AnnounceError as exc:  # sandbox without a default route
        assert "pass --ip" in str(exc)


def test_detect_ip_rejects_unusable(monkeypatch):
    class S:
        def connect(self, _): pass
        def getsockname(self): return ("127.0.0.1", 1)
        def close(self): pass
    monkeypatch.setattr(ea.socket, "socket", lambda *a, **k: S())
    with pytest.raises(ea.AnnounceError, match="not a LAN IPv4"):
        ea.detect_ip()


def test_detect_ip_without_route(monkeypatch):
    class S:
        def connect(self, _): raise OSError("unreachable")
        def close(self): pass
    monkeypatch.setattr(ea.socket, "socket", lambda *a, **k: S())
    with pytest.raises(ea.AnnounceError, match="no default route"):
        ea.detect_ip()


def test_run_dry_run_prints_command(capsys, monkeypatch):
    monkeypatch.setattr(ea.platform, "system", lambda: "Darwin")
    rc, out, _ = run(["run", "--ip", "192.168.1.50", "--dry-run"], capsys)
    assert rc == 0 and out.startswith("dns-sd -P escapepod _app-proto._tcp local 8084 escapepod.local 192.168.1.50")


def test_ip_command(capsys):
    rc, out, _ = run(["ip", "--ip", "192.168.1.50"], capsys)
    assert (rc, out.strip()) == (0, "192.168.1.50")


def test_bad_ip_exits_2(capsys):
    rc, _, err = run(["ip", "--ip", "999.1.1.1"], capsys)
    assert rc == 2 and "not a usable IPv4" in err


def test_missing_backend_is_reported(monkeypatch):
    monkeypatch.setattr(ea.shutil, "which", lambda _: None)
    with pytest.raises(ea.AnnounceError, match="avahi-utils"):
        ea.check_backend("Linux")
    with pytest.raises(ea.AnnounceError, match="dns-sd"):
        ea.check_backend("Darwin")
    ea.check_backend("Windows")  # no binary mapped: nothing to check


def _fake_popen(monkeypatch, launches, handlers, die_first=False, stop_after=2):
    fired = []

    class P:
        def __init__(self, argv):
            launches.append(argv)
            self.alive = True
            self.first = len(launches) == 1

        def poll(self):
            if die_first and self.first:
                return 0
            if len(launches) >= stop_after and not fired:
                fired.append(1)
                handlers[ea.signal.SIGTERM](ea.signal.SIGTERM, None)
            return None if self.alive else 0

        def terminate(self):
            self.alive = False

        def wait(self):
            return 0

    monkeypatch.setattr(ea.subprocess, "Popen", P)
    monkeypatch.setattr(ea.time, "sleep", lambda s: None)
    monkeypatch.setattr(ea.signal, "signal", lambda s, h: handlers.__setitem__(s, h))


def test_run_restarts_a_dead_backend_and_stops_on_sigterm(monkeypatch):
    monkeypatch.setattr(ea.shutil, "which", lambda _: "/bin/true")
    launches, handlers = [], {}
    _fake_popen(monkeypatch, launches, handlers, die_first=True)
    args = ea.build_parser().parse_args(["run", "--ip", "192.168.1.50"])
    assert ea.cmd_run(args, "Linux") == 0
    assert len(launches) == 2 and launches[0] == launches[1]


def test_run_reannounces_when_the_lan_ip_changes(monkeypatch):
    monkeypatch.setattr(ea, "IP_RECHECK_SECONDS", -1)
    monkeypatch.setattr(ea.shutil, "which", lambda _: "/bin/true")
    monkeypatch.delenv("ESCAPEPOD_ANNOUNCE_IP", raising=False)
    ips = iter(["10.0.0.5"] + ["10.0.0.6"] * 20)
    monkeypatch.setattr(ea, "detect_ip", lambda: next(ips))
    launches, handlers = [], {}
    _fake_popen(monkeypatch, launches, handlers, stop_after=2)
    args = ea.build_parser().parse_args(["run"])
    assert ea.cmd_run(args, "Linux") == 0
    assert launches[0][-1] == "10.0.0.5" and launches[1][-1] == "10.0.0.6"


def test_run_ignores_a_transient_detect_failure(monkeypatch):
    monkeypatch.setattr(ea, "IP_RECHECK_SECONDS", -1)
    monkeypatch.setattr(ea.shutil, "which", lambda _: "/bin/true")
    monkeypatch.delenv("ESCAPEPOD_ANNOUNCE_IP", raising=False)
    seq = iter([None, None])

    def flaky():
        if next(seq, 1) is None and not hasattr(flaky, "n"):
            flaky.n = 1
            return "10.0.0.5"
        raise ea.AnnounceError("wifi flap")

    monkeypatch.setattr(ea, "detect_ip", flaky)
    launches, handlers = [], {}
    _fake_popen(monkeypatch, launches, handlers, stop_after=1)
    args = ea.build_parser().parse_args(["run"])
    assert ea.cmd_run(args, "Linux") == 0
    assert len(launches) == 1


def test_status_reports_name_and_ports(monkeypatch, capsys):
    srv = socket.socket()
    srv.bind(("127.0.0.1", 0))
    srv.listen(5)
    port = srv.getsockname()[1]
    t = threading.Thread(target=lambda: [srv.accept() for _ in range(8)], daemon=True)
    t.start()
    monkeypatch.setattr(ea, "POD_PORTS", (port,))
    monkeypatch.setattr(ea, "lookup", lambda name: ["192.168.1.50"])
    monkeypatch.setattr(ea, "probe", lambda ip, p, timeout=2.0: True)
    rc, out, _ = run(["status", "--ip", "192.168.1.50"], capsys)
    rep = json.loads(out)
    assert rc == 0 and rep["name_ok"] and rep["ports_ok"] and rep["name"] == "escapepod.local"
    monkeypatch.setattr(ea, "lookup", lambda name: [])
    rc, out, _ = run(["status", "--ip", "192.168.1.50"], capsys)
    assert rc == 1 and json.loads(out)["name_ok"] is False
    srv.close()


def test_probe_real_socket():
    srv = socket.socket()
    srv.bind(("127.0.0.1", 0))
    srv.listen(1)
    assert ea.probe("127.0.0.1", srv.getsockname()[1]) is True
    srv.close()
    assert ea.probe("127.0.0.1", 1, timeout=0.2) is False


def test_lookup_uses_resolver_then_avahi(monkeypatch):
    monkeypatch.setattr(ea.socket, "getaddrinfo",
                        lambda *a, **k: [(2, 1, 6, "", ("192.168.1.50", 0))])
    assert ea.lookup("escapepod") == ["192.168.1.50"]

    def boom(*a, **k): raise OSError("nope")
    monkeypatch.setattr(ea.socket, "getaddrinfo", boom)
    monkeypatch.setattr(ea.shutil, "which", lambda _: None)
    assert ea.lookup("escapepod") == []
    monkeypatch.setattr(ea.shutil, "which", lambda _: "/usr/bin/avahi-resolve")

    class R:
        stdout = "escapepod.local\t192.168.1.50\n"
    monkeypatch.setattr(ea.subprocess, "run", lambda *a, **k: R())
    assert ea.lookup("escapepod") == ["192.168.1.50"]

    def timeout(*a, **k): raise ea.subprocess.TimeoutExpired("x", 1)
    monkeypatch.setattr(ea.subprocess, "run", timeout)
    assert ea.lookup("escapepod") == []


def test_plist_and_unit_contents():
    argv = ["/usr/bin/python3", "/x/escapepod_announce.py", "run", "--name", "escapepod"]
    plist = ea.plist_text(argv, "/tmp/l.log")
    assert ea.LABEL in plist and "<key>KeepAlive</key>\n\t<true/>" in plist
    assert "<string>/x/escapepod_announce.py</string>" in plist
    unit = ea.unit_text(argv)
    assert 'ExecStart="/usr/bin/python3" "/x/escapepod_announce.py" "run"' in unit and "Restart=always" in unit


def test_plist_survives_xml_special_characters():
    import plistlib
    argv = ["/usr/bin/python3", "/Users/A&B/<x>/escapepod_announce.py", "run"]
    data = plistlib.loads(ea.plist_text(argv, "/Users/A&B/announcer.log").encode())
    assert data["ProgramArguments"] == argv
    assert data["StandardOutPath"] == "/Users/A&B/announcer.log"


def test_unit_keeps_argument_boundaries_for_paths_with_spaces():
    import shlex
    argv = ["/usr/bin/python3", "/home/Vector User/50%/$x/escapepod_announce.py", "run"]
    line = [l for l in ea.unit_text(argv).splitlines() if l.startswith("ExecStart=")][0]
    words = shlex.split(line[len("ExecStart="):])
    assert words == ["/usr/bin/python3", "/home/Vector User/50%%/$$x/escapepod_announce.py", "run"]


@pytest.mark.parametrize("system", ["Darwin", "Linux"])
def test_install_and_uninstall_dry_run_touch_nothing(system, capsys, monkeypatch, tmp_path):
    monkeypatch.setattr(ea.platform, "system", lambda: system)
    monkeypatch.setattr(ea, "INSTALL_DIR", tmp_path / "inst")
    monkeypatch.setattr(ea.Path, "home", classmethod(lambda cls: tmp_path))
    for cmd in ("install", "uninstall"):
        rc, out, _ = run([cmd, "--ip", "192.168.1.50", "--dry-run"], capsys)
        assert rc == 0
        assert ("launchctl" if system == "Darwin" else "systemctl") in out
    assert list(tmp_path.iterdir()) == []


def test_install_and_uninstall_write_and_remove_files(monkeypatch, tmp_path, capsys):
    monkeypatch.setattr(ea.platform, "system", lambda: "Linux")
    monkeypatch.setattr(ea, "INSTALL_DIR", tmp_path / "inst")
    monkeypatch.setattr(ea.Path, "home", classmethod(lambda cls: tmp_path))
    monkeypatch.setattr(ea.shutil, "which", lambda _: "/usr/bin/avahi-publish")
    calls = []
    monkeypatch.setattr(ea.subprocess, "run", lambda argv, check: calls.append(argv) or
                        type("R", (), {"returncode": 0})())
    assert ea.main(["install", "--ip", "192.168.1.50"]) == 0
    unit = tmp_path / ".config/systemd/user" / ea.UNIT
    assert unit.is_file() and (tmp_path / "inst/escapepod_announce.py").is_file()
    assert '"--ip" "192.168.1.50"' in unit.read_text()
    assert ea.main(["uninstall"]) == 0
    assert not unit.exists() and not (tmp_path / "inst").exists()
    assert ["systemctl", "--user", "enable", "--now", ea.UNIT] in calls


def test_install_macos_bootstraps_launch_agent(monkeypatch, tmp_path):
    monkeypatch.setattr(ea.platform, "system", lambda: "Darwin")
    monkeypatch.setattr(ea, "INSTALL_DIR", tmp_path / "inst")
    monkeypatch.setattr(ea.Path, "home", classmethod(lambda cls: tmp_path))
    monkeypatch.setattr(ea.shutil, "which", lambda _: "/usr/bin/dns-sd")
    calls = []
    monkeypatch.setattr(ea.subprocess, "run", lambda argv, check: calls.append(argv) or
                        type("R", (), {"returncode": 0})())
    assert ea.main(["install"]) == 0
    plist = tmp_path / "Library/LaunchAgents" / (ea.LABEL + ".plist")
    assert plist.is_file()
    assert any(c[:2] == ["launchctl", "bootstrap"] for c in calls)
    assert ea.main(["uninstall"]) == 0
    assert not plist.exists()


def test_unsupported_os_install(monkeypatch, capsys):
    monkeypatch.setattr(ea.platform, "system", lambda: "Windows")
    assert ea.main(["install"]) == 2
    assert ea.main(["uninstall"]) == 2
    assert ea.main(["run", "--ip", "192.168.1.50"]) == 2


def test_service_argv_pins_ip_only_when_given():
    a = ea.build_parser().parse_args(["install"])
    assert "--ip" not in ea.service_argv(a, Path("/s.py"))
    a = ea.build_parser().parse_args(["install", "--ip", "192.168.1.50"])
    assert ea.service_argv(a, Path("/s.py"))[-2:] == ["--ip", "192.168.1.50"]


# --- doctor -----------------------------------------------------------------

class Done:
    def __init__(self, rc=0, out=""):
        self.returncode, self.stdout = rc, out


PMSET_AWAKE = " Sleep On Power Button 1\n sleep                0\n displaysleep         10\n"
PMSET_SLEEPY = " sleep                1 (sleep prevented by powerd)\n displaysleep 10\n"


def doctor_env(monkeypatch, resolved, open_ports):
    monkeypatch.setattr(ea, "resolve_ip", lambda explicit: "192.168.1.50")
    monkeypatch.setattr(ea, "lookup", lambda name: resolved)
    monkeypatch.setattr(ea, "probe", lambda ip, port, timeout=2.0: port in open_ports)


def args_for():
    return ea.build_parser().parse_args(["doctor"])


def by_id(checks):
    return {c["id"]: c for c in checks}


def test_macos_command_construction_is_read_only():
    assert ea.service_status_argv("Darwin")[:2] == ["launchctl", "print"]
    assert ea.service_status_argv("Darwin")[2].endswith("/" + ea.LABEL)
    assert ea.service_status_argv("Linux") == ["systemctl", "--user", "is-enabled", ea.UNIT]
    assert ea.sleep_status_argv("Darwin") == ["pmset", "-g"]
    assert ea.sleep_status_argv("Linux") is None
    for argv in (ea.service_status_argv("Darwin"), ea.sleep_status_argv("Darwin")):
        assert not {"bootstrap", "bootout", "-a", "disable", "enable"} & set(argv)


def test_parse_pmset_sleep():
    assert ea.parse_pmset_sleep(PMSET_AWAKE) == 0
    assert ea.parse_pmset_sleep(PMSET_SLEEPY) == 1
    assert ea.parse_pmset_sleep("nothing here") is None


def test_doctor_healthy_mac(monkeypatch):
    doctor_env(monkeypatch, ["192.168.1.50"], {80, 443, 8084})
    seen = []

    def runner(argv):
        seen.append(argv)
        return Done(0, PMSET_AWAKE if argv[0] == "pmset" else "")

    checks = ea.doctor_checks(args_for(), "Darwin", runner)
    assert all(c["ok"] for c in checks) and not any(c["fix"] for c in checks)
    assert [a[0] for a in seen] == ["launchctl", "pmset"]


def test_doctor_reports_each_problem_with_a_fix(monkeypatch):
    doctor_env(monkeypatch, [], {80})
    checks = by_id(ea.doctor_checks(
        args_for(), "Darwin",
        lambda argv: Done(113) if argv[0] == "launchctl" else Done(0, PMSET_SLEEPY)))
    for cid in ("name", "port_443", "port_8084", "login_service", "mac_sleep"):
        assert not checks[cid]["ok"] and checks[cid]["fix"], cid
    assert checks["port_80"]["ok"]
    assert "pmset -a sleep 0" in checks["mac_sleep"]["fix"]


def test_doctor_linux_has_no_sleep_row(monkeypatch):
    doctor_env(monkeypatch, ["192.168.1.50"], {80, 443, 8084})
    checks = by_id(ea.doctor_checks(args_for(), "Linux", lambda argv: Done(0, "enabled\n")))
    assert "mac_sleep" not in checks and checks["login_service"]["ok"]


def test_doctor_missing_tool_is_a_failed_row_not_a_crash(monkeypatch):
    doctor_env(monkeypatch, ["192.168.1.50"], {80, 443, 8084})
    checks = by_id(ea.doctor_checks(args_for(), "Linux", lambda argv: None))
    assert not checks["login_service"]["ok"]


def test_doctor_cli_prints_fixes_and_never_runs_them(monkeypatch, capsys):
    doctor_env(monkeypatch, [], set())
    monkeypatch.setattr(ea.platform, "system", lambda: "Darwin")
    calls = []
    monkeypatch.setattr(ea, "run_quiet", lambda argv, timeout=8: calls.append(argv) or Done(113))
    rc, out, err = run(["doctor"], capsys)
    assert rc == 1
    assert json.loads(out)["ok"] is False
    assert "fix name:" in err and "fix login_service:" in err
    assert all(a[0] in ("launchctl", "pmset") for a in calls)


@pytest.mark.parametrize("state", ["enabled-runtime", "static", "disabled", ""])
def test_doctor_linux_only_persistent_enablement_is_healthy(monkeypatch, state):
    doctor_env(monkeypatch, ["192.168.1.50"], {80, 443, 8084})
    checks = by_id(ea.doctor_checks(args_for(), "Linux", lambda argv: Done(0, state + "\n")))
    assert not checks["login_service"]["ok"]


def test_doctor_without_a_lan_ip_still_runs_host_checks(monkeypatch, capsys):
    def boom(explicit):
        raise ea.AnnounceError("no default route, cannot detect the LAN IP; pass --ip")
    monkeypatch.setattr(ea, "resolve_ip", boom)
    monkeypatch.setattr(ea.platform, "system", lambda: "Darwin")
    monkeypatch.setattr(ea, "run_quiet", lambda argv, timeout=8: Done(0, PMSET_SLEEPY))
    rc, out, err = run(["doctor"], capsys)
    report = json.loads(out)
    checks = by_id(report["checks"])
    assert rc == 1 and report["ok"] is False
    assert not checks["lan_ip"]["ok"] and not checks["name"]["ok"]
    assert "mac_sleep" in checks and "login_service" in checks


def test_install_rerun_from_the_installed_copy_does_not_copy_onto_itself(monkeypatch, tmp_path):
    install = tmp_path / "pod"
    install.mkdir()
    script = install / "escapepod_announce.py"
    script.write_text("#!/usr/bin/env python3\n")
    monkeypatch.setattr(ea, "INSTALL_DIR", install)
    monkeypatch.setattr(ea, "__file__", str(script))
    monkeypatch.setattr(ea, "check_backend", lambda system: None)
    monkeypatch.setattr(ea, "sh", lambda argv, dry, check=True: 0)
    monkeypatch.setattr(ea.Path, "home", classmethod(lambda cls: tmp_path))
    args = ea.build_parser().parse_args(["install"])
    assert ea.cmd_install(args, "Linux") == 0
