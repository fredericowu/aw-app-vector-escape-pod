# Fresh install runbook

Goal: a new aw-workspace on a Mac plus an unpaired Vector reaches a spoken agent reply, using only this
repo, its manifest and this page. The baseline is **one workspace** that hosts the pod, the MCP gateway and
the runner of the `vector` agent. Two workspaces is a variant (last section).

Everything marked **(owner)** needs a person with the robot and the LAN: software cannot do it and no
automated check here proves it.

## 0. Prerequisites

- A Mac with a container engine reachable by the workspace (Docker Desktop or podman machine) and
  **ports 80, 443 and 8084 free** on the Mac. On the podman machine VM run once
  `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=80` (persist it in `/etc/sysctl.d/`).
- The Mac stays awake while the robot is in use. `escapepod_announce.py doctor` warns when sleep is on
  (`sudo pmset -a sleep 0`).
- Python 3.8+ on the Mac (stdlib only is used).
- In the workspace: the apps `mcp-gateway` and `agents-platform-runners` installed, and a logged-in Claude
  CLI for the runner (the `vector` agent uses `claude-runner-sonnet`). `kb` and `weather` are optional.
- An OpenAI API key (Whisper and spoken replies) and an Agents Platform **workspace-bound ApiKey** for
  the `vector` agent. Neither is committed anywhere.
- A production Vector must be on Escape Pod firmware first (step 4). The robot on its charger, on the same LAN as the Mac. Reserve its IPv4 in your router.

## 1. Install the app

Install `vector-escape-pod` from the marketplace (Apps grid, or
`aw-workspace-cli marketplace install vector-escape-pod`). The install takes the catalog's current entry; read which version you got with
`aw-workspace-cli marketplace info | grep vector-escape-pod` and use that `vX.Y.Z` wherever this page says
`vX.Y.Z`, never `latest` or `master`. (The manifest's container image is `:latest`, so this page does not
promise a digest-pinned container; only the announcer download is matched to the installed version.) Installing seeds the `vector` agent and its
group; the agent row carries `resume_by_user=true`, which is what gives each robot one resumable session.

The first start runs `container/aw-first-run-setup.sh`, so the listeners on 80, 443 and 8084 come up
**without clicking through wire-pod's wizard**. It never touches a pod that is already set up.

## 2. Choose speech recognition and add the secrets

Open the app's settings (Apps, Vector Escape Pod, Settings) and set, in one save (each change recreates the
container, so batch them):

| Setting | Value | Why |
|---|---|---|
| `stt_service` | `whisper` | an **explicit choice**: audio after the wake word goes to OpenAI. The default stays `vosk` (local) so upgrading never changes where audio goes |
| `openai_api_key` | your key | Whisper and OpenAI spoken replies. Without it the pod falls back to vosk and says so in the log |
| `agent_api_key` | the workspace-bound ApiKey | lets the Knowledge Graph call the `vector` agent. `agent_answers` stays `true` |
| `robot_ip` | the robot's LAN IPv4 | needed on a Mac: behind the VM every connection looks like the pod's own address |
| `stt_language` | e.g. `en-US` | language of the first setup |

Both secrets are masked in settings and never printed by the self-check or the CLI. They live in the app
config, not in git.

## 3. Install the announcer on the Mac (owner or a linked host)

The robot resolves `escapepod.local`, and a container cannot announce it from a VM. Run on the Mac, **pinned
to the release tag you installed** (not `master`):

```
mkdir -p ~/.local/share/aw-vector-escape-pod && cd ~/.local/share/aw-vector-escape-pod
curl -fsSL https://raw.githubusercontent.com/fredericowu/aw-app-vector-escape-pod/vX.Y.Z/announcer/escapepod_announce.py -o escapepod_announce.py
python3 escapepod_announce.py install      # launchd, starts at login; safe to rerun
python3 escapepod_announce.py doctor       # read-only: prints what is wrong and the fix, never applies it
python3 escapepod_announce.py status       # name_ok and ports_ok must be true
```

`doctor` checks the LAN IP, the name, ports 80/443/8084, the login service and (macOS) sleep settings.
Check the name from a **different** LAN device too: `dns-sd -G v4 escapepod.local`.

## 4. Pair and activate the robot (owner)

Before pairing a production Vector, check that it already runs Escape Pod firmware (the firmware version carries an `ep` suffix). If not, follow [wire-pod's production firmware preparation steps](https://github.com/kercre123/wire-pod/wiki/Installation#preparing-the-bot-production-bots-only) first and read its user-data reset step before proceeding. OSKR/dev-unlocked robots skip this.

1. Robot on the charger, **double-press the back button** until the key icon shows.
2. Open the **Vector Escape Pod** window (Chrome or Edge, Web Bluetooth needs HTTPS), *Bot Setup*, Connect
   over Bluetooth, enter the PIN from the robot's screen and the Wi-Fi, Activate.
3. Say "Hey Vector, what time is it?", then a question only the agent can answer.

## 5. Verify

In the workspace:

```
aw-workspace-cli doctor                           # includes the "Escape Pod self-check" row
aw-workspace-cli vector-escape-pod doctor         # app, container, vector agent, dependencies, self-check
```

The self-check (`GET /selfcheck` on the sidecar) names every missing item with a fix: first-run setup,
listeners, speech service and key, Knowledge Graph target, agent key, a paired robot, `robot_ip`, the robot
answering on 443. A pod still on vosk is a `warn`. The opt-in `POST /selfcheck/live` spends two model calls
and passes when the agent remembers the first turn.

Confirm Whisper is active: `wirepod_get_stt` reports `service: whisper` and `openai_key_configured: true`.

## 6. Restart check

Recreate the container (restart the app). Pairing, the STT choice and the Knowledge Graph settings must all
survive: they live in the data dir, not the container. Run `vector-escape-pod doctor` again.

## 7. Backup and recovery

State is the data dir (`<workspace home>/data/vector-escape-pod/data`, `/data` in the pod). It holds the
robot certificates and tokens: **treat the archive as a secret**.

```
aw-workspace-cli vector-escape-pod backup --out ~/pod-backup.tgz     # 0600, speech models excluded
aw-workspace-cli vector-escape-pod restore ~/pod-backup.tgz --yes    # pod must be stopped or absent
```

`restore` refuses unless it can confirm the container is stopped or absent, and rejects archives with
paths that escape the data dir. Stop the app first, restore, start it, run `doctor`.

## 8. Federation variant (two workspaces)

When the robot lives on a different workspace than the agent, follow the runbook in
`skills/aw-vector-escape-pod/SKILL.md` ("Robot lives in another workspace"): the robot's workspace
publishes the `vector-remote` gateway profile and the agent's workspace registers it as an external
upstream. Everything above still applies to the robot's workspace.

## 9. Owner physical checklist (all PENDING until a person runs them)

| # | Check | Result |
|---|---|---|
| P1 | Robot resolves `escapepod.local` from the LAN after `install` | PENDING |
| P2 | Activation succeeds from the browser over Bluetooth | PENDING |
| P3 | "Hey Vector" is heard and transcribed with Whisper | PENDING |
| P4 | The agent's answer is spoken by the robot | PENDING |
| P5 | Pairing and settings survive a container recreate | PENDING |
| P6 | Backup, wipe the data dir, restore: the robot still answers | PENDING |
| P7 | The announcer restarts after a Mac reboot or IP change | PENDING |

## Known limits

- Which files make up the pairing is not verified; `backup` archives the whole data dir minus speech
  models. Whether the robot recovers after a lost data dir is also unverified (P6).
- `restore` may need `docker exec` for files the workspace user cannot read; the error says so.
- The CLI doctor does not call the gateway's `get_status` or `pod_health`: no verified route exists for it.
- The announcer `doctor` has been tested on Linux and with injected macOS commands, not on a real Mac.
