---
name: aw-vector-escape-pod
description: Activate and troubleshoot a Vector robot with the Vector Escape Pod app (wire-pod in a container). Covers the escapepod.local name, the host-side announcer, the ports, pairing in the browser and what each failure means.
---

# Vector Escape Pod

The app runs wire-pod (open source Escape Pod server, pinned image digest in
`aw-app.json`). The robot talks to it by the name `escapepod.local` on TCP
80/443/8084; the setup UI is on 8080 and is what the app window shows.

## Fresh install, doctor and backup

The end-to-end runbook is `docs/fresh-install.md` (choose Whisper + key, announcer pinned to a release tag, verify, restart check, backup, recovery, owner checklist). Checks: `python3 escapepod_announce.py doctor` on the host (read-only, prints the fix) and `aw-workspace-cli vector-escape-pod doctor|backup|restore` in the workspace.

## Why a host-side announcer

Vector resolves `escapepod.local` over mDNS. mDNS multicast does not leave a VM
or a bridge, so a container on macOS (podman machine, Docker Desktop) or on a
bridged Linux engine cannot announce it. Run `announcer/escapepod_announce.py`
on the HOST: `install` (login service), `status` (resolves the name and probes
the four ports, exit 0 = healthy), `ip`, `run`, `uninstall`. macOS uses the
built in `dns-sd`, Linux uses `avahi-publish` (`avahi-utils`). Keep
`disable_mdns=true` in the app config when the host announces.

## Robot IP behind NAT (SDK calls fail)

On macOS (podman machine) or rootless bridge networking wire-pod records the robot under the pod's own
address, so `/api-sdk/volume`, control etc. fail with `unknown service ...ExternalInterface`. Set the
app config `robot_ip` to the robot's real LAN IPv4 (changing it recreates the container): the
entrypoint starts `robotproxy` and redirects wire-pod's dials to the robot. The pod log then prints
`robotproxy: <pod ip>:443 -> <robot ip>:443`. One robot per pod. Never delete the robot's RSA key files
or certs while doing this.

## Installing/updating the announcer on a linked host

The platform cannot contribute a host service, so install it through the remote host (replace TAG):
`aw-workspace-cli remote-hosts exec-wait --timeout 60 --host <host_id> 'mkdir -p ~/.local/share/aw-vector-escape-pod && curl -fsSL https://raw.githubusercontent.com/fredericowu/aw-app-vector-escape-pod/TAG/announcer/escapepod_announce.py -o ~/.local/share/aw-vector-escape-pod/escapepod_announce.py && python3 ~/.local/share/aw-vector-escape-pod/escapepod_announce.py install' < /dev/null`.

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
- Portuguese (or any non-English) replies sound garbled or unintelligible: Vector's built-in voice is English only. Check `wirepod_get_stt` -> `tts`: `tts_service` must be `auto` (default) or `openai`, `openai_api_key` set, and `stt_service` = `whisper` (the vosk build is not patched). A `[tts] ERROR ... status=401` in the pod log means the OpenAI key is bad; the robot voice is used meanwhile.

## Robot lives in another workspace (federation, runbook)

The robot, wire-pod and the vectormcp sidecar can run on a different workspace than the `vector` agent (today: the robot on the fredericowu Mac, the agent on `aw`). The aw copy of this app is then an empty pod and its local `vector` tools fail with "no robot paired with this pod". Pull federation over the gateway, no new sidecar:

1. **Mac (robot side)**: the app contributes the scoped gateway profile `vector-remote` (17 tools: behaviors, animations, eye colour, status, location, settings, `robot_connection_test`, `list_robots`, photos; no drive_*, say_*, wirepod_*). Until the Mac runs this version, hand-author it: read `/app/config/gateway.json` in the Mac `aw-app-mcp-gateway` container, add `configs["vector-remote"] = {upstreams: ["vector"], tools_allow: [...]}` and `PUT http://127.0.0.1:9200/admin/configs` with the whole `configs` object. Check `POST /mcp/vector-remote` `tools/list` returns exactly those tools.
2. **aw (agent side)**: register one external upstream. `PUT http://aw-app-mcp-gateway:9200/admin/external-upstreams/vector-remote` (bearer = aw gateway token) with `{"spec": {"type": "http", "url": "<Mac public gateway URL>/mcp/vector-remote", "headers": {"Authorization": "Bearer ${secret:vector-remote-token}"}}, "secrets": {"vector-remote-token": "<Mac gateway token>"}}`. Expect `status: running`, `tools: 17`. Keep the Mac token in a shell variable, never print it.
3. **aw profile override**: PUT `/admin/configs` with the hand-authored `configs` read from aw `gateway.json` ON DISK (never GET-edit-PUT: the GET merges app-scanned profiles and would freeze them as hand overrides), adding `vector-voice = {upstreams: [vector-remote, weather, kb], tools_allow: <this manifest's vector-voice list>}`. Tool names stay bare, so the agent and its prompt are unchanged. Public names in the aw root pool are `aw__vector_remote__<tool>`.
4. Check: aw `/mcp/vector-voice` `tools/list`, then `get_location` and `robot_connection_test` through it. A new tool is invisible to the session that created it: test with curl and a fresh agent run.

Rollback: DELETE `/admin/external-upstreams/vector-remote` on aw, PUT aw configs without `vector-voice`, PUT Mac configs without `vector-remote`. Once the Mac runs a version of this app that contributes `vector-remote`, removing the hand-authored copy does NOT withdraw the endpoint: the app-contributed profile takes its place. To really withdraw access, rotate or change the Mac gateway token (the aw side then gets 401) or uninstall/downgrade the app on the Mac, then verify from aw that `POST <Mac public URL>/mcp/vector-remote` with the old token no longer answers `tools/list` (expect 401/404).

**Credential scope (accepted risk).** Pull federation has no per-peer token: aw stores the Mac gateway's master bearer (side store, `${secret:}` ref). The profile limits what the endpoint serves, but the same bearer also opens the Mac gateway's root `/mcp` and admin routes wherever they are publicly reachable. This was a deliberate design choice (v1); it adds no new privilege because aw already has shell on that Mac through remote-hosts. Treat the aw secret store as holding the Mac gateway key: rotate it if aw is ever compromised. A profile-scoped bearer needs a gateway feature (separate aw-mcp-gateway card).

**Upgrading an existing `vector` agent.** The provisioner never rewrites the prompt of an agent that already exists, so after upgrading the app an old install keeps the prompt without the photo line. Apply it with `update_agent` on slug `vector`: append the "- Photos: ..." bullet from `prompts/vector-system-prompt.md` (just before the "Do the action first" bullet) to the current `system_prompt`, keeping any operator edits. If the Mac sleeps or its gateway token changes the upstream parks and the tools fail (`aw-workspace-cli doctor` shows it). Calls cross the public edge (about 30 s cut): long blocking behaviors can fail in transit while the robot still acts.

### Presence: when the robot drops off wifi

Vector can leave wifi for hours and stay off until rebooted. The pod cannot fix that, but it logs it: a TCP 443 probe every 30 s per paired robot, transitions kept in `<state>/presence.json` (last 200). Read it with `vector_presence` (state, `last_seen`, `offline_s`, battery at last sighting, `candidate_ip`, last N transitions); the self-check (`/selfcheck`, doctor) warns while a robot is down. Alerts: `subscribe_events {events:["robot_offline","robot_online"]}` wakes the session once after the outage passes `offline_alert_min` (default 5; at most hourly) and again on recovery. `candidate_ip` comes from a /24 scan for a host whose port 443 cert names the serial and is only a hint: the pod never rewrites `robot_ip`, the operator does. Behind a VM or bridge (macOS) the pod cannot scan the LAN, so there is no candidate. Never drive or speak to a robot reported down; tell the operator to power-cycle him and check the wifi.

### Photos: getting the bytes into a file

`take_photo`, `get_photo`, `camera_burst` (several images in one result) and `step_and_look` return MCP `image` content blocks (base64 JPEG in `data`, plus a text block with `bytes`/`saved`); the `saved` path is on the robot's pod (Mac), not reachable from aw. The image block is the only copy that crosses the gateway, so a chat agent saves it from Bash and sends the file with `[[ATTACH: path]]`:

```bash
python3 - <<'PY'
import json, base64, time, urllib.request
tok = json.load(open('/opt/aw-workspace/.aw-workspace/data/mcp-gateway/gateway.json'))['token']
out = '/opt/aw-workspace/.tmp/vector/photo-%d.jpg' % time.time()
req = urllib.request.Request('http://aw-app-mcp-gateway:9200/mcp/vector-voice',
  data=json.dumps({"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"take_photo","arguments":{}}}).encode(),
  headers={"Authorization":"Bearer "+tok,"Content-Type":"application/json","Accept":"application/json, text/event-stream"})
for c in json.load(urllib.request.urlopen(req, timeout=120))["result"]["content"]:
    if c["type"] == "image": open(out,"wb").write(base64.b64decode(c["data"])); print(out)
PY
```

Use `get_photo` with `{"id": N}` for a stored photo. Then reply with `[[ATTACH: <printed path>]]`. Create `/opt/aw-workspace/.tmp/vector/` first if missing.

Gotchas measured on the real robot: when Vector sleeps on the charger (`calm_power_mode: true`), `take_photo` fails after ~90 s with `DeadlineExceeded` and `do_behavior` fails with `ListAnimations request timed out`. Wake it with any behavior (retry `do_behavior happy`; the first try may time out), then `take_photo` answers in about 2 s. The call outlives the edge cut, so on a sleeping robot wake it first.
