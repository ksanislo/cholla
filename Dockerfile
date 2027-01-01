FROM alpine:latest

RUN apk --no-cache add ca-certificates tzdata wget && \
    adduser -D -s /bin/sh olla && \
    mkdir -p /app/logs /app/data && \
    chown -R olla:olla /app

WORKDIR /app

# Local builds only (make docker-build-local, from the repo root). Release
# images use Dockerfile.goreleaser, which differs solely in where it copies the
# binary from; keep the two in step.
#
# Copy each runtime file by name rather than COPY . . so the image holds exactly
# what is listed here, not whatever the repo root contains.
COPY olla /usr/local/bin/olla
# config/config.yaml, not the root config.yaml: the loader searches
# config/config.yaml first (internal/config/config.go), so in a repo-root context
# the bare-metal config would win and bind the server to loopback.
COPY build/docker-config.yaml config/config.yaml
COPY config/models.yaml config/models.yaml
COPY config/profiles/ config/profiles/

RUN chown -R olla:olla /app

# Where Olla keeps its history of requests. Mount a volume there to keep it over an update.
ENV STATE_DIRECTORY=/app/data

USER olla

HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:40114/internal/health || exit 1

EXPOSE 40114
ENTRYPOINT ["olla"]
