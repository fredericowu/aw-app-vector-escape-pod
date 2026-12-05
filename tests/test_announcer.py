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
