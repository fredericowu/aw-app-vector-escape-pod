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

# Before the upstream entrypoint relinks (a restart keeps the container layer,
# so a regular file there may be newer than the volume copy).
mirror_back
# Ends with the main process (exec keeps this PID), so nothing is orphaned.
parent=$$
( while kill -0 "${parent}" 2>/dev/null; do sleep "${INTERVAL}"; mirror_back || true; done ) >/dev/null 2>&1 &

exec "$@"
