---
name: aw-vector-escape-pod
description: Activate and troubleshoot a Vector robot with the Vector Escape Pod app (wire-pod in a container). Covers the escapepod.local name, the host-side announcer, the ports, pairing in the browser and what each failure means.
---

# Vector Escape Pod

The app runs wire-pod (open source Escape Pod server, pinned image digest in
`aw-app.json`). The robot talks to it by the name `escapepod.local` on TCP
80/443/8084; the setup UI is on 8080 and is what the app window shows.

## Why a host-side announcer

Vector resolves `escapepod.local` over mDNS. mDNS multicast does not leave a VM
or a bridge, so a container on macOS (podman machine, Docker Desktop) or on a
bridged Linux engine cannot announce it. Run `announcer/escapepod_announce.py`
on the HOST: `install` (login service), `status` (resolves the name and probes
the four ports, exit 0 = healthy), `ip`, `run`, `uninstall`. macOS uses the
built in `dns-sd`, Linux uses `avahi-publish` (`avahi-utils`). Keep
`disable_mdns=true` in the app config when the host announces.

## Checks, in order

1. `python3 escapepod_announce.py status` on the host: `name_ok` and `ports_ok`.
2. From ANOTHER LAN device: `getent hosts escapepod.local` (or `avahi-resolve -4 -n escapepod.local`) returns the host IP; `curl -sk https://escapepod.local/` answers.
3. Only then pair the robot (double press the back button, Bluetooth in the app window, PIN from the robot's screen).

## Failure map

- "authorization failed" and no packets in the pod log: the robot cannot resolve the name (step 1/2).
- Name resolves to the wrong IP: another announcer is alive (an old Pi or a second pod). Stop it, or pin with `--ip`.
- Ports not reachable from the LAN: host firewall, or another process already holds 80/443/8084 on the host.
- Web Bluetooth button missing: use Chrome or Edge over HTTPS (the workspace window is HTTPS).

Never hardcode an IP, SSID or robot serial in the app or this skill: they are per installation.
