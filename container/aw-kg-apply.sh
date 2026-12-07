#!/usr/bin/env bash
# Points wire-pod's Knowledge Graph (custom OpenAI-compatible provider) at the
# workspace Agents Platform /v1 so the robot answers general questions through
# a workspace agent. wire-pod handles weather and its built-in commands before
# the Knowledge Graph, so those keep working.
#
# Runs in the background next to the pod and goes through wire-pod's own
# /api/set_kg_api (the pod owns apiConfig.json and rewrites it by rename, so we
# never edit the file). Idempotent: it re-applies on every start from app
# config, so a recreated container or reinstall converges to the same state.
#
# AW_KG_ENABLE=true + a key: apply the override and leave a marker in the data
# volume. Anything else: if the marker exists (we applied before) reset the
# Knowledge Graph to wire-pod's disabled default and drop the marker, so turning
# the option off really stops answers going to the workspace. Without a marker
# the pod's own settings are never touched. A Knowledge Graph the user enabled
# against a different endpoint is not overridden. The key is never logged.
# AW_KG_INTENTGRAPH (default true) sets wire-pod's intentgraph flag on every apply.
# AW_KG_SAVE_CHAT (default true) sets wire-pod's save_chat: per robot, the last 8 exchanges
# are sent with each prompt so a conversation keeps its context. In memory only, no expiry,
# reset by a pod restart or wirepod_clear_chats.
set -uo pipefail

BASE="${AW_KG_BASE:-http://127.0.0.1:8080}"
MARKER="${AW_KG_MARKER:-${WIREPOD_DATA_DIR:-/data}/chipper/.aw-kg-applied}"
ENDPOINT="${AW_KG_ENDPOINT:-https://agents-platform.aw.tekflox.com/v1}"
MODEL="${AW_KG_MODEL:-agent/vector}"
NAME="${AW_KG_ROBOT_NAME:-Vector}"
KEY="${AW_KG_API_KEY:-}"
WAIT="${AW_KG_WAIT:-180}"
INTENTGRAPH="${AW_KG_INTENTGRAPH:-true}"
case "${INTENTGRAPH}" in true | false) ;; *) INTENTGRAPH=true ;; esac
SAVE_CHAT="${AW_KG_SAVE_CHAT:-true}"
case "${SAVE_CHAT}" in true | false) ;; *) SAVE_CHAT=true ;; esac

if [ "${AW_KG_ENABLE:-}" = "true" ] && [ -z "${KEY}" ]; then
    echo "aw-kg-apply: AW_KG_ENABLE=true but agent_api_key is empty; skipping" >&2
    exit 0
fi
WANT=0
[ "${AW_KG_ENABLE:-}" = "true" ] && WANT=1
if [ "${WANT}" = 0 ] && [ ! -e "${MARKER}" ]; then
    exit 0
fi

# JSON string escape without jq/python (not in the image): backslash, quote,
# whitespace controls to a space, every other control character dropped.
jstr() { printf '%s' "$1" | tr '\t\r\n' '   ' | tr -d '\000-\037' | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'; }

end=$((SECONDS + WAIT))
until curl -fsS -m 5 -o /dev/null "${BASE}/api/is_api_v3" 2>/dev/null; do
    if [ "${SECONDS}" -ge "${end}" ]; then
        echo "aw-kg-apply: pod web API not up after ${WAIT}s; giving up" >&2
        exit 0
    fi
    sleep 2
done

post() {
    printf '%s' "$1" | curl -fsS -m 10 -o /dev/null -X POST -H 'Content-Type: application/json' \
        --data-binary @- "${BASE}/api/set_kg_api"
}

if [ "${WANT}" = 1 ]; then
    cur=$(curl -fsS -m 5 "${BASE}/api/get_kg_api" 2>/dev/null | tr -d ' \n')
    if [ ! -e "${MARKER}" ] && printf '%s' "${cur}" | grep -q '"enable":true' \
            && ! printf '%s' "${cur}" | grep -qF "\"endpoint\":\"$(jstr "${ENDPOINT}")\""; then
        echo "aw-kg-apply: Knowledge Graph already enabled by the user; not overriding" >&2
        exit 0
    fi
    body=$(printf '{"enable":true,"provider":"custom","key":"%s","endpoint":"%s","model":"%s","robotName":"%s","commands_enable":false,"intentgraph":%s,"save_chat":%s}' \
        "$(jstr "${KEY}")" "$(jstr "${ENDPOINT}")" "$(jstr "${MODEL}")" "$(jstr "${NAME}")" "${INTENTGRAPH}" "${SAVE_CHAT}")
    if post "${body}"; then
        mkdir -p "$(dirname "${MARKER}")" && : >"${MARKER}"
        echo "aw-kg-apply: Knowledge Graph -> ${ENDPOINT} model ${MODEL}"
    else
        echo "aw-kg-apply: set_kg_api failed" >&2
    fi
else
    if post '{"enable":false,"provider":"","key":"","endpoint":"","model":"","robotName":""}'; then
        rm -f "${MARKER}"
        echo "aw-kg-apply: workspace answers off; Knowledge Graph reset to disabled"
    else
        echo "aw-kg-apply: reset failed; will retry on next start" >&2
    fi
fi
exit 0
