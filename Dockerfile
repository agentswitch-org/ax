# syntax=docker/dockerfile:1
#
# Stateless AgentSwitch Web / Mobile Gateway container image.
#
# Runs `ax serve` as a thin browser and mobile PWA viewport onto remote
# [[host]] machines over 1-hop SSH. No coding-agent Sessions or terminal Clients
# run inside the container: closing a browser tab or restarting the pod never
# interrupts live work on your worker hosts.
#
# Build locally:
#   docker build -t ax:local .
#
# Run locally:
#   docker run --rm -p 7742:7742 \
#     -v "$PWD/config.toml:/etc/ax/config.toml:ro" \
#     -v "$HOME/.ssh:/etc/ax-ssh:ro" \
#     ax:local

ARG GO_VERSION=1.26.12

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS builder
WORKDIR /src

ENV GOTOOLCHAIN=auto

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X github.com/agentswitch-org/ax/internal/build.Version=${VERSION} -X github.com/agentswitch-org/ax/internal/build.Commit=${COMMIT} -X github.com/agentswitch-org/ax/internal/build.Date=${DATE}" \
    -o /out/ax ./cmd/ax

FROM alpine:3.21

LABEL org.opencontainers.image.title="ax" \
      org.opencontainers.image.description="Stateless AgentSwitch Web and Mobile gateway for remote coding-agent sessions over 1-hop SSH" \
      org.opencontainers.image.source="https://github.com/agentswitch-org/ax" \
      org.opencontainers.image.url="https://agentswitch.org" \
      org.opencontainers.image.licenses="MIT"

RUN apk upgrade --no-cache \
    && apk add --no-cache openssh-client ca-certificates tzdata \
    && addgroup -g 1000 -S ax \
    && adduser -u 1000 -S -G ax -h /home/ax -s /sbin/nologin ax \
    && mkdir -p /etc/ax /var/lib/ax /home/ax/.ssh \
    && chmod 700 /home/ax/.ssh \
    && chown -R 1000:1000 /home/ax /var/lib/ax

COPY --from=builder /out/ax /usr/local/bin/ax
COPY LICENSE THIRD-PARTY-NOTICES internal/serve/ui/vendor/LICENSE.xterm internal/serve/ui/vendor/LICENSE.mermaid /usr/share/doc/ax/

ENV HOME=/home/ax \
    XDG_CONFIG_HOME=/etc/ax \
    XDG_STATE_HOME=/var/lib/ax \
    AX_CONFIG=/etc/ax/config.toml

EXPOSE 7742

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:7742/api/v1/health >/dev/null || exit 1

USER 1000:1000

ENTRYPOINT ["/usr/local/bin/ax"]
CMD ["serve", "--allow-remote", "--listen", "0.0.0.0:7742"]
