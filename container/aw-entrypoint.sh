#!/usr/bin/env bash
# Wrapper around wire-pod's own docker entrypoint. Fixes, for a pod whose
# /data volume must survive container recreation:
#
# 1. Empty apiConfig.json. The upstream entrypoint creates apiConfig.json as a
#    0-byte file; wire-pod then fails to parse it ("unexpected end of JSON
#    input"), ignores its STT_* environment and rejects the setup wizard's
#    language step ("service must be vosk or whisper"), so a first run cannot
#    be completed. A valid empty object makes wire-pod read its environment.
#
# 2. Config lost on recreation. wire-pod rewrites its config files by
#    write-temp-then-rename, which REPLACES the /opt/wire-pod/chipper/<file>
#    symlink into /data with a regular file inside the container layer. The
#    volume keeps the stale copy, so after an app update the pod boots
#    "not setup" and no robot can connect until someone redoes the wizard.
#    A small watcher mirrors any such regular file back into /data.
set -euo pipefail

DATA_ROOT="${WIREPOD_DATA_DIR:-/data}"
APP_ROOT="${AW_APP_ROOT:-/opt/wire-pod}"
INTERVAL="${AW_MIRROR_INTERVAL:-5}"
FILES="chipper/apiConfig.json chipper/botConfig.json chipper/customIntents.json chipper/pico.key chipper/useepod chipper/source.sh"

mkdir -p "${DATA_ROOT}/chipper"
if [ ! -s "${DATA_ROOT}/chipper/apiConfig.json" ]; then
    printf '{}\n' >"${DATA_ROOT}/chipper/apiConfig.json"
fi

mirror_back() {
    local rel src dest
    for rel in ${FILES}; do
        src="${APP_ROOT}/${rel}"
        dest="${DATA_ROOT}/${rel}"
        if [ -f "${src}" ] && [ ! -L "${src}" ] && ! cmp -s "${src}" "${dest}" 2>/dev/null; then
            cp "${src}" "${dest}.aw-tmp" && mv "${dest}.aw-tmp" "${dest}"
        fi
    done
}

# 3. Missing vic-cloud. The SSH setup for OSKR robots reads
#    vector-cloud/build/vic-cloud, which the upstream image lacks. Install the
#    checksum-verified copy baked into this image (kept in the persistent volume,
#    where the upstream entrypoint links vector-cloud/build).
VIC_SRC="${AW_VIC_CLOUD:-/opt/aw/vic-cloud}"
if [ -f "${VIC_SRC}" ] && [ ! -s "${DATA_ROOT}/vector-cloud/build/vic-cloud" ]; then
    mkdir -p "${DATA_ROOT}/vector-cloud/build"
    cp "${VIC_SRC}" "${DATA_ROOT}/vector-cloud/build/vic-cloud.aw-tmp" \
        && chmod 0755 "${DATA_ROOT}/vector-cloud/build/vic-cloud.aw-tmp" \
        && mv "${DATA_ROOT}/vector-cloud/build/vic-cloud.aw-tmp" "${DATA_ROOT}/vector-cloud/build/vic-cloud"
fi

# 3b. MCP sidecar. vectormcp serves the agent tools (MCP over HTTP on VECTORMCP_PORT, unpublished: only
#    the workspace network reaches it). Supervised restart loop like the proxy above, and started BEFORE
#    HTTPS_PROXY is exported below so it never inherits the robot redirect (it dials the robot itself).
MCP_BIN="${AW_VECTORMCP:-/opt/aw/vectormcp}"
RESTART_FLAG="${DATA_ROOT}/vectormcp/restart-wirepod"
mkdir -p "${DATA_ROOT}/vectormcp"
rm -f "${RESTART_FLAG}"
if [ -x "${MCP_BIN}" ]; then
    ( while :; do
        VECTORMCP_PORT="${VECTORMCP_PORT:-8765}" "${MCP_BIN}" || true
        sleep 1
      done ) &
    mcp_loop=$!
fi

# 4. Robot seen as the pod itself. Behind a VM or bridge (macOS podman machine, rootless
#    bridge) every inbound connection arrives with the POD'S OWN address as its source, so
#    wire-pod records the robot under that address and dials itself for SDK calls
#    ("unknown service Anki.Vector.external_interface.ExternalInterface"). The source cannot be
#    preserved, and the pod has no NET_ADMIN to DNAT it, so when the real robot address is
#    configured (WIREPOD_ROBOT_IP) a tiny CONNECT proxy is put in front of wire-pod's gRPC
#    client (it honours HTTPS_PROXY) and redirects dials to the pod's own address to the robot.
ROBOT_IP="${WIREPOD_ROBOT_IP:-}"
PROXY_BIN="${AW_ROBOTPROXY:-/opt/aw/robotproxy}"
PROXY_PORT="${AW_ROBOTPROXY_PORT:-8899}"
PROXY_ADDR="127.0.0.1:${PROXY_PORT}"

valid_ipv4() {
    local IFS=. o
    # shellcheck disable=SC2206
    local -a octets=($1)
    [[ "$1" =~ ^[0-9]+(\.[0-9]+){3}$ ]] || return 1
    for o in "${octets[@]}"; do [ "${#o}" -le 3 ] && [ "$((10#$o))" -le 255 ] || return 1; done
}

if [ -n "${ROBOT_IP}" ]; then
    if ! valid_ipv4 "${ROBOT_IP}"; then
        echo "aw-entrypoint: WIREPOD_ROBOT_IP=${ROBOT_IP} is not an IPv4 address, ignoring" >&2
    elif [ -x "${PROXY_BIN}" ]; then
        # Started BEFORE the proxy variables are exported below, so the helper inherits the pod's
        # own HTTPS_PROXY/NO_PROXY (if any) and keeps honouring them for every non-robot dial.
        ( while :; do
            ROBOTPROXY_BOTINFO="${DATA_ROOT}/chipper/jdocs/botSdkInfo.json" ROBOTPROXY_LISTEN="${PROXY_ADDR}" ROBOTPROXY_ROBOT_IP="${ROBOT_IP}" "${PROXY_BIN}" || true
            sleep 1
          done ) &
        proxy_loop=$!
        ready=0
        for _ in $(seq 1 50); do
            if (exec 3<>"/dev/tcp/127.0.0.1/${PROXY_PORT}") 2>/dev/null; then ready=1; break; fi
            sleep 0.1
        done
        if [ "${ready}" = 1 ]; then
            export HTTPS_PROXY="http://${PROXY_ADDR}" https_proxy="http://${PROXY_ADDR}"
            export NO_PROXY="localhost,127.0.0.1" no_proxy="localhost,127.0.0.1"
            echo "aw-entrypoint: robot SDK dials to the pod's own address are redirected to ${ROBOT_IP}"
        else
            echo "aw-entrypoint: robotproxy did not start listening on ${PROXY_ADDR}; robot redirect NOT active" >&2
        fi
    fi
fi

# 6. STT provider. The upstream chipper binary is compiled for vosk only and start.sh runs it whatever
#    STT_SERVICE says, so "whisper" needs the separately built binary (see the Dockerfile). The service
#    itself reaches an already set-up pod through WIREPOD_STT_SERVICE -> source.sh -> STT_SERVICE, which
#    wire-pod's config loader applies over the saved service on every start. whisper without a key (or
#    without the binary) is a logged error and a fall back to vosk, never a crash.
select_stt() {
    local live="${APP_ROOT}/chipper/chipper" vosk_bin="${AW_CHIPPER_VOSK:-/opt/aw/chipper-vosk}"
    local whisper_bin="${AW_CHIPPER_WHISPER:-/opt/aw/chipper-whisper}"
    if [ "${WIREPOD_STT_SERVICE:-}" = "whisper" ]; then
        if [ -z "${OPENAI_KEY:-}" ]; then
            echo "aw-entrypoint: ERROR stt_service=whisper but openai_api_key is empty; falling back to vosk" >&2
            export WIREPOD_STT_SERVICE=vosk
        elif [ ! -x "${whisper_bin}" ]; then
            echo "aw-entrypoint: ERROR stt_service=whisper but ${whisper_bin} is missing; falling back to vosk" >&2
            export WIREPOD_STT_SERVICE=vosk
        fi
    fi
    [ -d "${APP_ROOT}/chipper" ] || return 0
    if [ "${WIREPOD_STT_SERVICE:-}" = "whisper" ]; then
        ln -sfn "${whisper_bin}" "${live}"
        echo "aw-entrypoint: STT = OpenAI Whisper (audio is sent to OpenAI; key configured, value not logged)"
    elif [ -x "${vosk_bin}" ]; then
        ln -sfn "${vosk_bin}" "${live}"
        case "${AW_TTS_SERVICE:-}" in
            openai | auto) echo "aw-entrypoint: WARNING tts_service=${AW_TTS_SERVICE} needs stt_service=whisper (only that build carries OpenAI spoken replies); Vector keeps its robot voice" >&2 ;;
        esac
    fi
}
select_stt

# Before the upstream entrypoint relinks (a restart keeps the container layer,
# so a regular file there may be newer than the volume copy).
mirror_back

# Run the pod as a supervised child instead of exec so a final mirror happens
# when it exits or is stopped (a write made just before `podman stop` or a crash
# would otherwise fall between two polls). SIGTERM/SIGINT are forwarded.
# The wirepod_restart MCP tool drops RESTART_FLAG; the watcher then stops the child and the loop
# below relaunches it in place (the container, and so the MCP sidecar, keep running).
stopping=0
launch() {
    "$@" &
    child=$!
    ( while kill -0 "${child}" 2>/dev/null; do
        sleep "${INTERVAL}"; mirror_back || true
        [ -f "${RESTART_FLAG}" ] && kill -TERM "${child}" 2>/dev/null
      done ) >/dev/null 2>&1 &
    watcher=$!
}
launch "$@"
# 5. First-run setup in place of the web wizard (no-op on a pod that is already set up).
"${AW_FIRST_RUN_SETUP:-/usr/local/bin/aw-first-run-setup.sh}" &
# 6. Answer through the workspace agent (no-op unless AW_KG_ENABLE=true).
"${AW_KG_APPLY:-/usr/local/bin/aw-kg-apply.sh}" &
forward() { kill -"$1" "${child}" 2>/dev/null || true; }
trap 'stopping=1; forward TERM' TERM
trap 'stopping=1; forward INT' INT
status=0
while :; do
    wait "${child}" && status=0 || status=$?
    # A forwarded signal interrupts `wait` (status > 128) while the child is still alive.
    kill -0 "${child}" 2>/dev/null && continue
    if [ "${stopping}" = 0 ] && [ -f "${RESTART_FLAG}" ]; then
        rm -f "${RESTART_FLAG}"
        kill "${watcher}" 2>/dev/null || true
        mirror_back || true
        echo "aw-entrypoint: restarting wire-pod on request"
        launch "$@"
        continue
    fi
    break
done
kill "${watcher}" 2>/dev/null || true
[ -n "${proxy_loop:-}" ] && { pkill -P "${proxy_loop}" 2>/dev/null; kill "${proxy_loop}" 2>/dev/null; } || true
[ -n "${mcp_loop:-}" ] && { pkill -P "${mcp_loop}" 2>/dev/null; kill "${mcp_loop}" 2>/dev/null; } || true
mirror_back || true
exit "${status}"
