# Thin overlay on the official wire-pod image. The base is pinned by its
# multi-arch (amd64 + arm64) index digest; this layer only adds a wrapper
# entrypoint that fixes two behaviours of the upstream image that break a
# persistent install (see aw-entrypoint.sh). No code is compiled here, so the
# build needs no emulation for the arm64 leg.
# robotproxy: static Go helper (see aw-entrypoint.sh, item 4). Cross-compiled on the build
# platform for the target arch, so the arm64 leg still needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.25 AS robotproxy
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY robotproxy/ .
RUN go vet ./... && go test ./... && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /robotproxy .

# vectormcp: MCP server for agents (see README). Same cross-compile approach. It speaks gRPC to the robot with
# vector-go-sdk pinned to the version wire-pod itself uses, and wire-pod's HTTP API on loopback.
FROM --platform=$BUILDPLATFORM golang:1.25 AS vectormcp
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY vectormcp/ .
RUN go vet ./... && go test ./... && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /vectormcp .

# The pinned upstream image, named once: the whisper stage reads its source and the final stage extends it.
FROM ghcr.io/kercre123/wire-pod@sha256:f26498353277ef910f947323cc9ee6bf8e5e748f3cd630f060aab4cdf7706310 AS wirepod

# whisper: the upstream chipper binary is compiled for vosk only (start.sh runs ./chipper whatever
# STT_SERVICE says), so the OpenAI Whisper provider needs its own binary. Built from the source shipped
# in the pinned image plus patches/whisper-stt.patch (logs and records every STT failure with context,
# 30s request timeout, no key in logs, whisper accepted by the web UI's language step) and
# patches/tts-service.patch + aw_tts.go (spoken replies: robot voice or OpenAI TTS, see README "Spoken replies"). Unlike the Go
# helpers above this needs CGO (webrtcvad, libopus), so it builds on the TARGET platform: the arm64 leg
# runs this one stage under QEMU (the release workflow already sets it up).
FROM golang:1.25 AS whisper
WORKDIR /src
RUN apt-get update && apt-get install -y --no-install-recommends libopus-dev pkg-config && rm -rf /var/lib/apt/lists/*
COPY --from=wirepod /opt/wire-pod/chipper/ /src/
# libvosk (header + lib) for the patched default vosk binary built below.
COPY --from=wirepod /opt/vosk/libvosk /opt/vosk/libvosk
COPY patches/whisper-stt.patch patches/tts-service.patch patches/ttr-accents.patch patches/intent-match.patch patches/kg-user.patch /tmp/
COPY patches/whisper_aw_test.go patches/whisper_vad.go patches/whisper_vad_test.go /src/pkg/wirepod/stt/whisper/
# aw_tts.go is new code in wire-pod's ttr package; tts-service.patch hooks it into DoSayText.
COPY patches/aw_tts.go patches/aw_tts_test.go patches/kgsim_aw_test.go patches/aw_intent.go patches/aw_intent_test.go patches/kg_user_aw_test.go /src/pkg/wirepod/ttr/
RUN git apply /tmp/whisper-stt.patch /tmp/tts-service.patch /tmp/ttr-accents.patch /tmp/intent-match.patch /tmp/kg-user.patch \
    && CGO_ENABLED=1 go test -tags nolibopusfile ./pkg/wirepod/stt/whisper/ ./pkg/wirepod/ttr/ \
    && CGO_ENABLED=1 go build -tags nolibopusfile -trimpath -ldflags="-s -w" -o /chipper-whisper ./cmd/experimental/whisper \
    && CGO_ENABLED=1 CGO_CFLAGS=-I/opt/vosk/libvosk CGO_LDFLAGS="-L/opt/vosk/libvosk -lvosk -ldl -lpthread" \
       go build -tags nolibopusfile -trimpath -ldflags="-s -w" -o /chipper-vosk ./cmd/vosk

FROM wirepod

LABEL org.opencontainers.image.source="https://github.com/fredericowu/aw-app-vector-escape-pod" \
      org.opencontainers.image.description="wire-pod (Vector Escape Pod) with config persistence fixes"

# vic-cloud, the on-robot cloud client that wire-pod copies over SSH when it sets up an
# OSKR/dev robot. The upstream image omits it ("../vector-cloud/build/vic-cloud"), so the
# SSH setup fails. Pinned to a commit and verified by checksum at build time; the entrypoint
# installs it into the persistent volume.
ADD --checksum=sha256:1214e5658f109a08de88898b7f982eff093e9451baceb280382658812009ade3 \
    https://raw.githubusercontent.com/kercre123/wire-pod/c72ac943a8ee6280db3b730ce7d1c83f93cde40f/vector-cloud/build/vic-cloud \
    /opt/aw/vic-cloud

COPY --from=robotproxy /robotproxy /opt/aw/robotproxy
COPY --from=vectormcp /vectormcp /opt/aw/vectormcp
# Keep the vosk binary aside (rebuilt from the patched source, not the stock one); the entrypoint links
# whichever the configured STT service needs over /opt/wire-pod/chipper/chipper before the pod starts.
COPY --from=whisper /chipper-vosk /opt/aw/chipper-vosk
COPY --from=whisper /chipper-whisper /opt/aw/chipper-whisper
COPY aw-entrypoint.sh aw-kg-apply.sh aw-first-run-setup.sh /usr/local/bin/
RUN chmod 0755 /usr/local/bin/aw-entrypoint.sh /usr/local/bin/aw-kg-apply.sh /usr/local/bin/aw-first-run-setup.sh

ENTRYPOINT ["/usr/local/bin/aw-entrypoint.sh", "/opt/wire-pod/docker/entrypoint.sh"]
CMD ["/opt/wire-pod/chipper/start.sh"]
