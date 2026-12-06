# aw-app-vector-escape-pod

Run your own **Escape Pod** for an Anki/DDL **Vector** robot as an aw-workspace app. The pod is
[wire-pod](https://github.com/kercre123/wire-pod), from its official multi-arch image (amd64 and
arm64). `container/Dockerfile` pins that image **by digest** and adds one wrapper script
(`aw-entrypoint.sh`) that fixes two upstream behaviours which break a persistent install: an empty
`apiConfig.json` that makes a first run impossible to complete, and config rewrites that replace
the symlink into `/data`, so setup was forgotten on every container recreation. wire-pod itself is
untouched. No Raspberry Pi, no cloud account, nothing specific to one person or one network.

You get:

- the wire-pod container, with its state (robot certificates, speech model, settings) kept in the
  app's data dir so updates and redeploys never forget your robots;
- a **window** that opens wire-pod's own UI, where you pair and activate a robot from the browser
  over Bluetooth (Web Bluetooth, Chrome or Edge);
- a **Server Settings** window straight to wire-pod's speech, LLM and weather settings, plus a
  **Workspace menu** entry that opens the main UI. Pairing and activation live in the main window
  (its *Bot Setup* flow); wire-pod's per-robot pages need a robot selected first, so they are
  reached from there rather than opened cold. Both windows are wire-pod behind the workspace's
  HTTPS proxy, so Web Bluetooth works;
- `vic-cloud` baked into the image (pinned commit, sha256-verified at build) so wire-pod's SSH setup
  for OSKR robots works; the entrypoint installs it into the data volume if absent;
- a second window with the three setup steps and a "start the container" button;
- `announcer/escapepod_announce.py`, a small cross-platform helper that makes `escapepod.local`
  resolve to the machine hosting the pod, which is the one thing a container cannot always do for
  itself.

## Why there is an announcer

A Vector finds its server by the mDNS name **`escapepod.local`**. If the robot cannot resolve it, it
never contacts the pod: activation fails with *authorization failed* and not one packet reaches the
server. wire-pod can announce the name itself, but mDNS is multicast and **does not leave a VM or a
bridge network**:

| Where the pod runs | Pod's own mDNS reaches the LAN? | What to do |
|---|---|---|
| Linux, container with host networking | yes | set the app's *Disable the pod's own mDNS* to `false`, no announcer needed |
| Linux, bridged/rootless container | no | run the announcer on the host |
| macOS (podman machine, Docker Desktop) | no, the container lives in a VM | run the announcer on the Mac |

The announcer runs **on the host that owns the LAN address**, not in the workspace. It uses what the
OS already has: `dns-sd` on macOS, `avahi-publish` (`avahi-utils`) on Linux. It needs only Python 3.8+
from the standard library, auto-detects the host's LAN IPv4 from the default route, re-announces if
that IP changes, and restarts itself if the backend dies.

```
curl -fsSL https://raw.githubusercontent.com/fredericowu/aw-app-vector-escape-pod/master/announcer/escapepod_announce.py -o escapepod_announce.py
python3 escapepod_announce.py ip          # the address it will announce
python3 escapepod_announce.py install     # start at login (launchd on macOS, systemd --user on Linux)
python3 escapepod_announce.py status      # resolves the name and probes the robot-facing ports 80/443/8084
python3 escapepod_announce.py uninstall
```

Options: `--ip <addr>` (or `ESCAPEPOD_ANNOUNCE_IP`) pins the address instead of auto-detecting,
`--name` changes the label (do not, the robot expects `escapepod`), `--dry-run` shows what would
happen. On Linux also run `loginctl enable-linger $USER` so it starts without a login session.

## Activating a Vector

1. Install the app, open **Vector Escape Pod**. First run only: the wizard asks for a speech
   language (downloads a model, one time) and the connection type (leave **Escape Pod**). The
   robot-facing listeners on 443 and 8084 start only when the wizard finishes, so complete it
   before anything else. It is remembered across updates and redeploys.
2. Announce the name from the host (above) and confirm `status` prints `name_ok: true` and
   `ports_ok: true`. From a **different** device on the LAN, `getent hosts escapepod.local` or
   `avahi-resolve -4 -n escapepod.local` must return the host's IP.
3. Put the robot on its charger and **double-press its back button** until the key icon appears.
4. In the wire-pod UI open *Bot Setup*, connect over Bluetooth, enter the PIN shown on the robot's
   screen and its Wi-Fi, and activate. The robot then shows as connected.
5. Say "Hey Vector, what time is it?"

## Host requirements

- **Ports 80, 443, 8084 free on the host** (published as is) and reachable from the LAN. 443 is not
  optional: the robot connects to `escapepod.local:443`. 8080 is the setup UI, reached through the
  workspace proxy.
- **Rootless podman cannot publish ports below 1024.** On a Linux host, or on the macOS podman
  machine VM, run once: `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=80` (persist it in
  `/etc/sysctl.d/`). Docker and rootful podman are not affected. Without it the container fails to
  start with `rootlessport cannot expose privileged port 80`.
- Only one Escape Pod should announce `escapepod.local` at a time. If you run an old pod elsewhere
  (for example on a Raspberry Pi), stop its announcement before switching, or pin the new one with
  `--ip` and check `status`.

## Configuration

| Setting | Default | Meaning |
|---|---|---|
| `stt_language` | `en-US` | wire-pod `STT_LANGUAGE` |
| `disable_mdns` | `true` | `false` only for a host-networked Linux container |
| `timezone` | `UTC` | pod timezone |
| `robot_ip` | empty | your Vector's real LAN IPv4; set it when the pod runs behind a VM or bridge (see below) |

## The robot shows up as the pod's own address (macOS, rootless podman)

Behind a VM or bridge every inbound connection reaches the pod with the **pod's own address** as its
source, and that cannot be preserved (the port forward rewrites it before the pod sees it). wire-pod
records the robot at that source address, so its SDK calls (`/api-sdk/volume`, control, ...) dial the
pod itself and fail with `unknown service Anki.Vector.external_interface.ExternalInterface`.

Set **Robot LAN address** (`robot_ip`) to the robot's real IPv4 (reserve it in your router). The
entrypoint then starts `robotproxy`, a ~100 line static helper, and points wire-pod's HTTPS client at
it; dials on 443 to the pod's own address, its gateway or an address wire-pod has stored for a robot (including a stale former pod address) are redirected to the robot, every other
connection passes through. Pairing, certificates and wire-pod's stored robot data are untouched, and
the pod log shows each redirect (`robotproxy: 10.x.x.x:443 -> <robot ip>:443`). Limits: one robot per
pod, and wire-pod's own file still lists the NAT address (that is what the proxy compensates for).

## Host-side pieces (announcer)

The platform has no contribution type for a host service (launchd/systemd), so the announcer cannot
install itself. Closest option: the app ships it in `announcer/` and its skill carries the exact
one-liner to install or update it on the host through `aw-workspace-cli remote-hosts exec-wait`.
Nothing else is needed on the host: the UI window rides the workspace proxy, and the robot talks to the
published 80/443/8084.

## Troubleshooting

| Symptom | Cause |
|---|---|
| *authorization failed*, nothing in the pod log | the robot cannot resolve `escapepod.local`: run `status`, test from another device |
| name resolves to the wrong IP | a second announcer (old pod, second host) is alive |
| 443 or 8084 refuse connections | first-run language setup not finished, or another process holds the port |
| container will not start, `rootlessport ... privileged port` | the sysctl above |
| `unknown service ... ExternalInterface` on `/api-sdk/*` | set `robot_ip` (section above) |
| no Bluetooth button | use Chrome or Edge over HTTPS (the workspace window is HTTPS) |

## Development

```
python3 tests/validate_manifest.py aw-app.json     # needs ../aw-marketplace or --schema
pytest tests -q --cov=announcer
```

Tests cover the manifest (digest pin, published ports, persistent volumes, nothing
installation-specific committed) and the announcer (IP detection, per-OS commands, supervision,
IP-change re-announce, install/uninstall, status). They cannot prove a robot activates: that needs
a real Vector, a real LAN and the PIN on its screen.

Releases follow the other `aw-app-*` repos: merge to `master`, `release.yml` bumps the version and
opens the catalog sync PR in `aw-marketplace`.
