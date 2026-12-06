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
# Only acts when AW_KG_ENABLE=true and a key is set; any other value leaves the
# pod's own Knowledge Graph settings untouched. The key is never logged.
set -uo pipefail

[ "${AW_KG_ENABLE:-}" = "true" ] || exit 0
KEY="${AW_KG_API_KEY:-}"
if [ -z "${KEY}" ]; then
    echo "aw-kg-apply: AW_KG_ENABLE=true but agent_api_key is empty; skipping" >&2
    exit 0
fi

BASE="${AW_KG_BASE:-http://127.0.0.1:8080}"
ENDPOINT="${AW_KG_ENDPOINT:-https://agents-platform.aw.tekflox.com/v1}"
MODEL="${AW_KG_MODEL:-agent/vector}"
NAME="${AW_KG_ROBOT_NAME:-Vector}"
WAIT="${AW_KG_WAIT:-180}"

jstr() { printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'; }

body=$(printf '{"enable":true,"provider":"custom","key":"%s","endpoint":"%s","model":"%s","robotName":"%s","commands_enable":false,"intentgraph":false,"save_chat":false}' \
    "$(jstr "${KEY}")" "$(jstr "${ENDPOINT}")" "$(jstr "${MODEL}")" "$(jstr "${NAME}")")

end=$((SECONDS + WAIT))
until curl -fsS -m 5 -o /dev/null "${BASE}/api/is_api_v3" 2>/dev/null; do
    if [ "${SECONDS}" -ge "${end}" ]; then
        echo "aw-kg-apply: pod web API not up after ${WAIT}s; giving up" >&2
        exit 0
    fi
    sleep 2
done

if printf '%s' "${body}" | curl -fsS -m 10 -o /dev/null -X POST -H 'Content-Type: application/json' \
        --data-binary @- "${BASE}/api/set_kg_api"; then
    echo "aw-kg-apply: Knowledge Graph -> ${ENDPOINT} model ${MODEL}"
else
    echo "aw-kg-apply: set_kg_api failed" >&2
fi
exit 0
