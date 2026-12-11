# Web UI (cnaf-ui): a static Go binary. Only started when WEB_UI=true.
FROM golang:1.27.5-alpine AS builder
ARG VERSION=dev
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal/ internal/
COPY ui/ ui/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/cnaf-ui .

# Pinned Alpine for reproducibility + predictable security upgrade cadence.
# Bump deliberately when upstream Alpine ships a patch we want.
FROM alpine:3.24

ARG VERSION=dev

LABEL maintainer="ProphetSe7en"
LABEL description="ContainerNetwork AutoFix (CNAF) - Automatically recreates dependent containers when master container restarts"
LABEL org.opencontainers.image.source="https://github.com/prophetse7en/containernetwork-autofix"
LABEL org.opencontainers.image.description="Fork of buxxdev/containernetwork-autofix with xmlstarlet-based template parsing"
LABEL org.opencontainers.image.licenses="MIT"
LABEL org.opencontainers.image.version="${VERSION}"

# Install required packages
# - bash:        entrypoint shell
# - docker-cli:  container management
# - docker-cli-compose: docker compose, for RECREATE_COMPOSE_DEPENDENTS
# - xmlstarlet:  proper XML parser (replaces brittle sed-based template parsing)
# - procps:      pgrep for healthcheck (busybox pgrep doesn't support -f)
# - tzdata:      zoneinfo files so the TZ env var is honored in log timestamps
# apk upgrade first, so each build picks up Alpine security fixes published
# after the alpine:3.24 base image was built.
RUN apk upgrade --no-cache && \
    apk add --no-cache bash docker-cli docker-cli-compose xmlstarlet procps tzdata

# Create app directory
WORKDIR /app

# Copy the script
COPY entrypoint.sh /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh
COPY --from=builder /out/cnaf-ui /app/cnaf-ui

# Web UI port, only listening with WEB_UI=true.
EXPOSE 6065

# Healthcheck: verify docker.sock is reachable AND our event watcher is alive.
# Master container being down is NOT a CNAF problem — CNAF should remain healthy
# while waiting for master to come back. We only check things CNAF itself controls.
HEALTHCHECK --interval=60s --timeout=10s --start-period=30s --retries=3 \
    CMD pgrep -f "docker events" >/dev/null 2>&1 \
        && docker ps >/dev/null 2>&1 \
        || exit 1

# Run the script
ENTRYPOINT ["/app/entrypoint.sh"]
