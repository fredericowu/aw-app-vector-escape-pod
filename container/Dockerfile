# Thin overlay on the official wire-pod image. The base is pinned by its
# multi-arch (amd64 + arm64) index digest; this layer only adds a wrapper
# entrypoint that fixes two behaviours of the upstream image that break a
# persistent install (see aw-entrypoint.sh). No code is compiled here, so the
# build needs no emulation for the arm64 leg.
FROM ghcr.io/kercre123/wire-pod@sha256:f26498353277ef910f947323cc9ee6bf8e5e748f3cd630f060aab4cdf7706310

LABEL org.opencontainers.image.source="https://github.com/fredericowu/aw-app-vector-escape-pod" \
      org.opencontainers.image.description="wire-pod (Vector Escape Pod) with config persistence fixes"

COPY aw-entrypoint.sh /usr/local/bin/aw-entrypoint.sh
RUN chmod 0755 /usr/local/bin/aw-entrypoint.sh

ENTRYPOINT ["/usr/local/bin/aw-entrypoint.sh", "/opt/wire-pod/docker/entrypoint.sh"]
CMD ["/opt/wire-pod/chipper/start.sh"]
