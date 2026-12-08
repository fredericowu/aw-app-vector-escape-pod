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

## Agent tools (MCP)

The app contributes an MCP server, key `vector`, so any agent in the workspace can drive the robot. Tools reach
the agent as `aw__vector__<tool>` through the workspace's MCP gateway. It is a small Go sidecar
(`container/vectormcp`) inside the pod container, on **unpublished** port 8765 (reachable by name on the
workspace network only, like the other app MCP servers; it has no auth of its own, so never publish it).

- Robot actions (speech, motion, camera, sensors) go **direct over gRPC** to the robot with `vector-go-sdk`
  pinned to the version wire-pod itself uses. Credentials are wire-pod's own files in the data volume
  (`chipper/jdocs/botSdkInfo.json`), read-only. Each action acquires behavior control, acts and releases it.
- Everything wire-pod owns (intents, config, logs, bot records) goes through wire-pod's HTTP API on `127.0.0.1:8080`.
  Settings writes go straight to the robot's own `/v1/update_settings` (wire-pod's own writer has no proxy support,
  so behind NAT it dials the pod itself) and are always followed by `/api-sdk/get_sdk_settings`, which resyncs
  wire-pod's jdoc cache (wire-pod is the jdocs server, so a write that skips this can be reverted).
- With no robot paired every robot tool answers `no robot paired with this pod`.

Not offered: Bluetooth pairing/activation (browser Web Bluetooth only), factory reset/wipe (not in the SDK),
host announcer status (a container cannot see the host's launchd; `pod_health` reports last robot contact),
SSH-only data such as uptime and reboot, distance units (wire-pod does not expose them).

| Group | Tool | What it does |
|---|---|---|
| Status and host | `pod_health` | wire-pod up?, listeners 80/443/8084/8080, robotproxy, robot_ip config, last robot contact |
|  | `list_robots` | Paired robots: serial, name, recorded and effective IP |
|  | `robot_connection_test` | TCP 443 + direct gRPC + wire-pod conn test; names the NAT failure |
|  | `get_status` | Online, firmware, battery, charger, picked up, cliff, touch, head/lift, pose |
|  | `get_battery` | Level, volts, charging, on charger |
|  | `subscribe_events` | Wake this agent session on charger, pick-up, cliff and battery events |
|  | `unsubscribe_events` | End a subscription and revoke its wake grant |
|  | `list_event_subscriptions` | Subscriptions, delivery state, local low-battery fallback |
|  | `vector_presence` | Up/down, last seen, offline duration, battery at last sighting, candidate IP, last N transitions |
|  | `get_sensors` | Touch, proximity, cliff/held flags, accel, gyro, wheel speeds |
|  | `get_lifetime_stats` | Lifetime statistics jdoc |
| Settings | `get_location` | Configured city resolved to latitude/longitude for weather (Open-Meteo geocoding) |
|  | `get_settings` | Whole RobotSettings jdoc (via wire-pod, refreshes its cache) |
|  | `set_settings` | Partial update: volume, eye color/hue, locale, location, time zone, 24h clock, Fahrenheit, wake button |
|  | `set_volume` | Master volume 0-5 |
|  | `mute` | Volume 0, remembers the previous level |
|  | `unmute` | Restore the remembered level |
|  | `set_eye_color` | Preset 0-6 or a color name |
|  | `set_location` | Default weather location |
|  | `set_timezone` | IANA time zone |
| Speech and audio | `say_text` | Speak text (split above 600 chars), takes behavior control |
|  | `play_audio` | Play a base64 WAV (resampled to 8 kHz mono) |
|  | `say_with_voice` | Speak text in an Edge TTS neural voice (e.g. `pt-PT-RaquelNeural`), optional rate/pitch; synthesized in the pod, played via the `play_audio` path, settings untouched |
|  | `list_voices` | Edge TTS voices, filter by locale prefix or name/gender |
|  | `list_animations` | Animation names, with filter |
|  | `play_animation` | Play a named animation |
|  | `play_animation_trigger` | Play an animation by trigger name |
| Motion and behavior | `drive_wheels` | Wheel speeds (cap 150 mm/s) for a mandatory duration, auto-stop |
|  | `drive_straight` | Straight line, cap 1000 mm |
|  | `turn_in_place` | Turn by degrees |
|  | `set_head_angle` | -22..45 degrees |
|  | `set_lift_height` | 32..92 mm |
|  | `go_to_charger` | Dock on the charger: checks the charger is in view (`force=true` skips), 180 s deadline (`timeout_s` 30..240), confirms the platform |
|  | `step_and_look` | Small step and/or turn, then a photo; battery-guarded, head angle re-sent before every look |
|  | `leave_charger` | Drive off the charger |
|  | `stop` | Zero motors and release control |
|  | `trigger_intent` | Fire a wire-pod/Vector cloud intent by name |
|  | `trigger_wake_word` | Fake the button press (dev/OSKR robots only) |
|  | `list_behaviors` | What Vector can do on request (tricks, games, cube actions, charger, explore) with risk and prerequisites |
|  | `do_behavior` | Run one named behavior (backflip, dance, fist_bump, blackjack, wheelie, roll_cube, pickup_cube...); motion/driving ones need confirm=true and are refused when picked up or at a cliff; `list_behaviors` reports per-robot `availability` for animation-based ones |
|  | `stop_behavior` | Stop a running game/trick/explore: zero motors, take and release control |
|  | `cube_control` | Connect, disconnect or flash the lights of Vector's cube |
| Perception | `take_photo` | Live camera frame as an image (also saved under /images) |
|  | `list_photos` | Photos stored on the robot |
|  | `get_photo` | One stored photo as an image |
|  | `camera_burst` | 5 frames by default (max 10) as images plus saved paths and the battery; does not move the robot |
|  | `delete_photo` | Delete a photo (confirm=true) |
|  | `list_faces` | Learned faces |
|  | `rename_face` | Rename a face |
|  | `delete_face` | Forget a face (confirm=true) |
|  | `enroll_face` | Learn the next face seen |
|  | `set_mirror_mode` | Camera on the face on/off |
| wire-pod admin | `wirepod_get_config` | Whole config, keys masked |
|  | `wirepod_get_weather` / `wirepod_set_weather` | Weather provider and key (key never echoed) |
|  | `wirepod_get_knowledge_graph` / `wirepod_set_knowledge_graph` | LLM / knowledge-graph endpoint config (key masked) |
|  | `wirepod_get_stt` / `wirepod_set_stt` | Speech language; reports model download status |
|  | `wirepod_list_intents` / `wirepod_add_intent` / `wirepod_edit_intent` | Custom intents CRUD |
|  | `wirepod_remove_intent` | Delete an intent (confirm=true) |
|  | `wirepod_logs` | Tail the log (debug flag) |
|  | `wirepod_version` | Installed vs latest (needs internet) |
|  | `wirepod_clear_chats` | Clear remembered LLM chats |
|  | `wirepod_set_bot_name` | Display name for a robot |
|  | `wirepod_disconnect_robot` | Drop wire-pod's live connection (pairing untouched) |
| Destructive (typed confirmation, never a boolean) | `wirepod_restart` | Restart wire-pod in place. confirm = `RESTART WIREPOD` |
|  | `wirepod_delete_bot` | Unpair AND remove the session cert. confirm = the robot serial |
|  | `wirepod_regenerate_certs` | Breaks every paired robot. confirm = `REGENERATE CERTS` |

Weather and LLM keys are passed as tool arguments by the calling agent (the pod cannot read the workspace secret
store); they are masked in tool output and never logged, but they do appear in the caller's transcript.
Examples use `192.168.1.50`; nothing installation-specific is committed.

### Event subscriptions and the low-battery fallback

`subscribe_events` registers a per-session wake grant on Agents Platform (`POST /v1/session-wake-grants`, key from
`events_api_key`, else `agent_api_key`) and the pod then watches the robot over one long-lived connection, only while
a subscription exists. Detected edges (debounced, hysteresis, cooldown) go to a persisted outbox
(`<state>/events.json`) and are delivered with a stable event id, so a restart or retry never wakes twice.
Rejected or expired deliveries show in `list_event_subscriptions` and the self-check.

Local fallback (owner decision D1): robot low and off the charger for 2 minutes -> the pod speaks a prompt (max 3,
10 min apart); if no agent was woken by that low episode it also ends agent-started behaviour and calls
`DriveOnCharger` (max 3 tries, 5 min apart), never while picked up or at a cliff. The result is in the self-check.
`VECTORMCP_LOW_FALLBACK=off` disables the whole fallback, `VECTORMCP_AUTODOCK=off` only the driving.

### Presence log and offline alert

Vector can drop off wifi for hours and not rejoin until rebooted. The pod cannot fix the robot's wifi client, but it
makes the drop visible. Every 30 s it probes each paired robot with a bare TCP connect to the SDK port (a fresh
`robot_state` frame from the event monitor counts as up too); it never opens gRPC control and never moves or speaks
to the robot. A robot needs two failed probes in a row to count as down. Transitions (up, down, how long an outage
lasted, battery at the last sighting) are logged to `<state>/presence.json`, capped to the last 200, next to
`events.json`. `vector_presence {limit?, serial?}` returns the current state, last seen, offline duration, battery at
last sighting, a candidate IP and the last N transitions. The self-check warns while a robot is down.

Alerts ride the event subscriptions: `subscribe_events {events:["robot_offline","robot_online"]}`.
`robot_offline` is raised once when a robot has been down longer than `offline_alert_min` (default 5 minutes,
config key `offline_alert_min`, env `VECTORMCP_OFFLINE_ALERT_MIN`) and at most once per hour (`VECTORMCP_OFFLINE_REALERT_MIN`)
while he stays down; the hourly gap also spans outages, so a flapping robot cannot spam. `robot_online` follows a
recovery only when an offline alert was raised for that outage. Before alerting, the pod scans the /24 of `robot_ip`
(private IPv4 only) for a host whose port 443 certificate names the robot's serial and puts it in the alert as
`candidate_ip`; it never rewrites the config, the operator decides. Behind a VM or bridge the pod cannot see the LAN,
so no candidate appears. `VECTORMCP_PRESENCE=off` disables the monitor.

### Battery block and low-battery guard

Every robot-facing tool result (any tool that takes `serial`, except `get_battery`, `get_status` and `stop`,
which report or must not wait on it) carries a compact `battery` block so the calling LLM can watch the charge:

```json
"battery": {"level": "nominal", "volts": 3.97, "charging": false, "on_charger_platform": false,
            "warning": "Off the charger for 24 min; consider go_to_charger before the battery runs low."}
```

- `level` is `low`, `nominal`, `full` or `unknown`; `warning` appears only when the battery is low and not
  charging, or the robot has been off the charger for a long time.
- Backward compatible: a JSON-object result gets one extra `battery` key; any other result (image, plain text,
  error) gets one extra trailing text block `{"battery": {...}}`. Existing fields and block order are unchanged.
- The reading is cached for 30 s per robot (10 s back-off after a failed read) with a 3 s read timeout. A failed
  read never fails or blocks a tool: the block is simply omitted.

Low-battery guard: while the battery is low and Vector is not charging, `drive_wheels`, `drive_straight`,
`turn_in_place`, `leave_charger`, `step_and_look` (when it moves) and every `do_behavior` with risk `motion` or `driving` (except `go_to_charger`)
are refused with an error telling the LLM to call `go_to_charger`. Never guarded: `go_to_charger`, `stop`,
`get_status`, `take_photo`, speech, animations, head and lift. If the battery cannot be read the guard stays open.

| Env var | Default | Meaning |
|---|---|---|
| `VECTORMCP_LOW_BATTERY_GUARD` | `on` | `off` disables the refusal (the warning is still shown) |
| `VECTORMCP_LOW_BATTERY_VOLTS` | `3.6` | Not charging at or below this voltage counts as low, in addition to the robot's own `low` level. `0` uses only the robot's level |
| `VECTORMCP_OFF_DOCK_WARN_MIN` | `20` | Minutes off the charger platform before the off-dock warning |

## Robot in another workspace

The robot can live on a different workspace than the agent that talks to it. The app contributes the scoped gateway profile `vector-remote` (17 tools: behaviors, animations, eye colour, status, location, settings, connection test, photos) so the robot's workspace can publish just that belt. The agent's workspace registers it as an external `http` upstream and points its `vector-voice` profile at it. The full runbook, rollback and the photo recipe are in `skills/aw-vector-escape-pod/SKILL.md`.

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
curl -fsSL https://raw.githubusercontent.com/fredericowu/aw-app-vector-escape-pod/vX.Y.Z/announcer/escapepod_announce.py -o escapepod_announce.py   # vX.Y.Z = the release you installed
python3 escapepod_announce.py ip          # the address it will announce
python3 escapepod_announce.py install     # start at login (launchd on macOS, systemd --user on Linux)
python3 escapepod_announce.py status      # resolves the name and probes the robot-facing ports 80/443/8084
python3 escapepod_announce.py doctor      # read-only: login service, sleep, LAN IP, name, ports; prints the fix for each failure
python3 escapepod_announce.py uninstall
```

Options: `--ip <addr>` (or `ESCAPEPOD_ANNOUNCE_IP`) pins the address instead of auto-detecting,
`--name` changes the label (do not, the robot expects `escapepod`), `--dry-run` shows what would
happen. On Linux also run `loginctl enable-linger $USER` so it starts without a login session.

## Activating a Vector

The full fresh-install runbook (secrets, Whisper, backup, recovery, owner checklist) is in
[`docs/fresh-install.md`](docs/fresh-install.md). In short:

1. Install the app. First run needs no wizard click: `aw-first-run-setup.sh` sets the speech
   language and starts the 443 and 8084 listeners (see *First-run setup*). It is remembered across
   updates and redeploys.
2. Announce the name from the host (above) and confirm `status` prints `name_ok: true` and
   `ports_ok: true`. From a **different** device on the LAN, `getent hosts escapepod.local` or
   `avahi-resolve -4 -n escapepod.local` must return the host's IP.
3. A production Vector needs Escape Pod firmware first (see `docs/fresh-install.md` step 4; OSKR robots skip it). Put the robot on its charger and **double-press its back button** until the key icon appears.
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

## First-run setup (no wizard click)

On a pod that has never been set up the entrypoint runs `container/aw-first-run-setup.sh` next to the
pod. It makes the two calls the wire-pod wizard page makes (`/api/set_stt_info` with `stt_language`,
waiting for the speech-model download if vosk needs one, then `/api-chipper/use_ep`), so the robot
listeners on 443 and 8084 start without opening the web UI. It never touches a pod that is already set
up, including one an operator put in IP mode. If wire-pod refuses a call, the log says so and the wizard
at the app window finishes the job.

## Operator CLI

`aw-workspace-cli vector-escape-pod doctor|backup|restore` (shipped in `commands/`): `doctor` checks the app,
the container, the `vector` agent, the dependent apps and the self-check row; `backup --out FILE` writes a
0600 archive of the data dir (speech models excluded); `restore FILE --yes` needs the pod stopped or absent.

## Self-check

`GET /selfcheck` on the sidecar port (8765, declared as the app's `contributes.doctor` entry, so
`aw-workspace-cli doctor` shows it) answers `{ok, checks[]}`. Each check has an `id`, `ok`, `level`
(`fail`, `warn` or `ok`), a `detail` and, when it is not green, the `fix` step. It covers: first-run setup
done, listeners 80/443/8084, speech service (and the vosk model, or the OpenAI key for whisper), the last
spoken-reply engine and error, the Knowledge Graph pointing at the configured endpoint and model, the agent
key, a paired robot, `robot_ip` when the robot was recorded under the pod's own address, and the robot
answering on 443. It reports whether a secret is present, never its value. A pod still on vosk is a `warn`
(the supported fresh install uses whisper); only a `fail` turns `ok` false.

`POST /selfcheck/live` is the opt-in probe: two turns to the agent endpoint as a throwaway user, the second
carrying only a new message, passing when the agent still knows the first turn (the `resume_by_user`
parameter). It spends a model call, so it is POST-only and not part of the doctor row.

## Configuration

| Setting | Default | Meaning |
|---|---|---|
| `stt_language` | `en-US` | wire-pod `STT_LANGUAGE`, used on first setup and by vosk. Once set up, change it with `wirepod_set_stt` or the web UI |
| `stt_service` | `vosk` | `vosk` (local, one language) or `whisper` (OpenAI Whisper API: English and Portuguese both work; needs `openai_api_key`, without one the pod falls back to vosk). Whisper sends audio to OpenAI, so it is an explicit choice (the fresh-install runbook selects it); the default stays local so upgrading never changes where audio goes. Applied on every start, also on an already set-up pod |
| `whisper_language_mode` | `auto` | `auto`: OpenAI detects each utterance's language (English and Portuguese both work); `pinned`: declare the pod's saved language. The saved language still selects wire-pod's intent set |
| `stt_end_silence_ms` | `800` | `whisper` only: silence (100 to 5000 ms) before the utterance counts as finished. wire-pod's built-in 230 ms cut long sentences at the first pause |
| `openai_api_key` | empty | secret; needed for `whisper`. Audio is sent to OpenAI. Empty key: the pod logs an error and falls back to vosk |
| `tts_service` | `auto` | how replies are spoken: `vector` (robot voice, English only), `openai` (OpenAI TTS always) or `auto` (OpenAI for every language, English included; the robot voice only if the OpenAI call fails). Needs `stt_service=whisper` |
| `tts_voice` | `onyx` | OpenAI voice: `onyx`, `alloy`, `nova`, `fable`, `shimmer`, `echo` |
| `tts_gain_db` | `6` | loudness boost in dB for OpenAI spoken replies, clamped to `0`..`12` (`0` = wire-pod's stock loudness; empty or invalid = `6`). Applied inside wire-pod's volume step, through a soft-clip limiter |
| `agent_answers` | `true` | point wire-pod's Knowledge Graph at the Agents Platform `/v1` endpoint so the workspace agent answers. Inert without `agent_api_key` (the apply step logs a skip) |
| `agent_api_key` | empty | secret (masked in Settings); workspace-bound ApiKey for the `vector` agent. Never printed |
| `agent_endpoint` / `agent_model` | `https://agents-platform.aw.tekflox.com/v1` / `agent/vector` | where the Knowledge Graph calls and which agent answers |
| `kg_intentgraph` | `true` | wire-pod `intentgraph` when `agent_answers` is on; re-applied on every start |
| `kg_save_chat` | `true` | wire-pod `save_chat` when `agent_answers` is on: the last 8 exchanges per robot go with each prompt so a conversation keeps its context (memory only, no expiry, cleared by a pod restart or `wirepod_clear_chats`); re-applied on every start |
| `disable_mdns` | `true` | `false` only for a host-networked Linux container |
| `timezone` | `UTC` | pod timezone |
| `robot_ip` | empty | your Vector's real LAN IPv4; set it when the pod runs behind a VM or bridge (see below) |

## Per-robot agent session (`user` field)

When the knowledge provider is `custom` (the workspace Agents Platform) and
`kg_save_chat` is on, every knowledge-graph request carries the OpenAI `user`
field set to `vector-<ESN>` (patch `container/patches/kg-user.patch`). An agent
that opts in keeps one resumable CLI session per robot and discards the history
wire-pod replays; wire-pod keeps replaying its own remembered chat, so a backend
that cannot resume still has context. With `kg_save_chat` off no `user` is sent
and the robot has no memory. `wirepod_clear_chats` clears only wire-pod's local
history, not the server-side session. Other providers are unchanged.

The agent must opt in with `params.resume_by_user=true` (AP-MT PR #272 adds
that parameter). This app's manifest sets it on the `vector` agent, so a fresh
workspace gets it when the agent is seeded. Core reconcile fills a newly declared
field only when the live value is empty: an agent whose `params` were already set
by hand is left alone (set `resume_by_user` there yourself), and once any other
param is added by hand the app can no longer change `resume_by_user`. Without the
param the `user` field is ignored and each request starts a fresh session.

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

## Whisper speech recognition

wire-pod's stock binary is built for vosk only, so `container/Dockerfile` builds a second binary
(`/opt/aw/chipper-whisper`) from the pinned image's source plus `container/patches/whisper-stt.patch`; the
entrypoint links the right one at start. The patch logs every STT failure (HTTP status, response snippet
with keys redacted, empty transcript, timeout, decode error, panic) with language and duration, and records
the last one in `/data/vectormcp/stt-status.json`. `wirepod_get_stt` reports service, language,
`openai_key_configured` and that status, never the key. Switching back from `whisper` to `vosk` resets the
language to `stt_language` (wire-pod behaviour on a service change).

## Spoken replies (robot voice or OpenAI TTS)

Vector's built-in voice only speaks English, so a Portuguese answer from the workspace agent comes out
unintelligible even though Whisper heard the question correctly. Stock wire-pod's `DoSayText` only uses
OpenAI TTS when the STT language is not `en-US` *and* the Knowledge Graph provider is `openai`, and then
authenticates with the Knowledge Graph key (here the Agents Platform key, which api.openai.com rejects).
`container/patches/tts-service.patch` plus `container/patches/aw_tts.go` replace that decision:

- `tts_service=vector`: always the robot voice. `openai`: always OpenAI TTS. `auto` (default): OpenAI TTS
  for every language, English included; the robot voice only when the OpenAI call itself fails (no audio sent).
  Each reply logs `[tts] lang=<en|other> engine=openai suppressed_robot=true` or `engine=robot fallback=true reason=...`.
- OpenAI TTS uses `OPENAI_KEY`, the Whisper key (`openai_api_key`), never the Knowledge Graph key.
- On any failure (no key, HTTP error, timeout, reply over 4096 bytes) the pod logs `[tts] ERROR ...` with the
  HTTP status and a redacted body, records it, and speaks the reply with the robot voice instead. A robot
  that rejects the audio counts as a failure too, so `openai_ok` only counts replies the robot confirmed.
- The speech model is `tts-1`. If OpenAI retires it, set the container env `AW_TTS_MODEL` (for example
  `gpt-4o-mini-tts`) without a rebuild; until then failures fall back to the robot voice.
- `tts_gain_db` (env `AW_TTS_GAIN_DB`, default 6, clamped 0..12) is a boost on top of wire-pod's own x5 volume step.
  wire-pod hard-clips at that step, so `aw_tts.go` replaces it: same downsample and low-pass, then the x5 and the gain
  applied together through a soft-clip limiter (rational curve, so loud peaks stay distinct; knee at 70% of full scale), so peaks are rounded instead of
  flattened. At `0` the stock hard-clipping step runs unchanged. No extra whole-clip buffer is added.
- Every reply logs `[tts] engine=... reason=...`. `wirepod_get_stt` returns a `tts` section (service, voice,
  key configured, last engine, counters, last error; never the key), read from `/data/vectormcp/tts-status.json`.
- Only the whisper build carries the patch (the stock vosk binary is not rebuilt), so with
  `stt_service=vosk` the setting is inert and the entrypoint logs a warning.
- Not covered by automated tests: audio actually playing on a robot (needs a real Vector and an OpenAI key).
