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

FROM ghcr.io/kercre123/wire-pod@sha256:f26498353277ef910f947323cc9ee6bf8e5e748f3cd630f060aab4cdf7706310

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
COPY aw-entrypoint.sh aw-kg-apply.sh /usr/local/bin/
RUN chmod 0755 /usr/local/bin/aw-entrypoint.sh /usr/local/bin/aw-kg-apply.sh

ENTRYPOINT ["/usr/local/bin/aw-entrypoint.sh", "/opt/wire-pod/docker/entrypoint.sh"]
CMD ["/opt/wire-pod/chipper/start.sh"]
