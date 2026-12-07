#!/usr/bin/env bash
# First-run setup for a pod that has never been set up: replaces the wire-pod web
# wizard (language, then Escape Pod mode), without which the robot listeners on
# 443/8084 do not start.
#
# Runs in the background next to the pod and uses wire-pod's own HTTP API, the
# same two calls the wizard page makes (verified against wire-pod 7098d02, the
# pinned image, and against the published overlay image):
#   POST /api/set_stt_info {"language": ...}   (may start a vosk model download)
#   GET  /api/get_download_status              (polled until "success")
#   GET  /api-chipper/use_ep                   (Escape Pod mode, restarts the server)
#
# Only acts on a pod that is not set up: `pastinitialsetup` false in
# /api/get_config, or true with an empty server port (an earlier run was
# interrupted between the two calls). A set-up pod, including one an operator
# set to IP mode, is never touched. Writes nothing itself and logs no secrets.
set -uo pipefail

BASE="${AW_SETUP_BASE:-http://127.0.0.1:8080}"
LANGUAGE="${AW_SETUP_LANGUAGE:-${WIREPOD_STT_LANGUAGE:-en-US}}"
WAIT="${AW_SETUP_WAIT:-180}"
DL_WAIT="${AW_SETUP_DL_WAIT:-600}"

[ "${AW_SETUP_ENABLE:-true}" = "true" ] || exit 0
case "${LANGUAGE}" in *[!A-Za-z0-9_-]* | "") LANGUAGE=en-US ;; esac

end=$((SECONDS + WAIT))
until curl -fsS -m 5 -o /dev/null "${BASE}/api/is_api_v3" 2>/dev/null; do
    if [ "${SECONDS}" -ge "${end}" ]; then
        echo "aw-first-run-setup: pod web API not up after ${WAIT}s; giving up" >&2
        exit 0
    fi
    sleep 2
done

cfg=$(curl -fsS -m 10 "${BASE}/api/get_config" 2>/dev/null | tr -d ' \n')
if [ -z "${cfg}" ]; then
    echo "aw-first-run-setup: could not read the pod config; skipping" >&2
    exit 0
fi
if printf '%s' "${cfg}" | grep -q '"pastinitialsetup":true'; then
    if ! printf '%s' "${cfg}" | grep -q '"server":{[^}]*"port":""'; then
        exit 0
    fi
    echo "aw-first-run-setup: language set but connection mode missing; finishing"
else
    resp=$(printf '{"language":"%s"}' "${LANGUAGE}" | curl -sS -m 30 -X POST -H 'Content-Type: application/json' \
        --data-binary @- "${BASE}/api/set_stt_info" 2>&1)
    case "${resp}" in
        *downloading*)
            echo "aw-first-run-setup: downloading the ${LANGUAGE} speech model"
            dl_end=$((SECONDS + DL_WAIT))
            while :; do
                st=$(curl -sS -m 10 "${BASE}/api/get_download_status" 2>/dev/null)
                case "${st}" in
                    *success*) break ;;
                    *error*)
                        echo "aw-first-run-setup: model download failed (${st}); finish setup in the wire-pod web UI" >&2
                        exit 0
                        ;;
                esac
                if [ "${SECONDS}" -ge "${dl_end}" ]; then
                    echo "aw-first-run-setup: model download not done after ${DL_WAIT}s; finish setup in the wire-pod web UI" >&2
                    exit 0
                fi
                sleep 3
            done
            ;;
        *success*) ;;
        *)
            echo "aw-first-run-setup: set_stt_info refused (${resp}); finish setup in the wire-pod web UI" >&2
            exit 0
            ;;
    esac
fi

if curl -fsS -m 60 "${BASE}/api-chipper/use_ep" 2>/dev/null | grep -q done; then
    echo "aw-first-run-setup: pod set up (language ${LANGUAGE}, Escape Pod mode)"
else
    echo "aw-first-run-setup: use_ep failed; finish setup in the wire-pod web UI" >&2
fi
exit 0
