FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/context-drop-server ./cmd/context-drop-server \
	&& CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/context-drop-managed ./cmd/context-drop-managed

FROM node:24-bookworm-slim AS cloud-pi
WORKDIR /opt/cloud-pi
COPY cloud/e2b/package*.json ./
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund
COPY cloud/e2b/provider.mjs ./

# Production (managed service): compiles in Slack, Linear, and GitHub in-process, installed at
# /context-drop-server so Cloud Run, Terraform, and env vars stay unchanged. No Deno, so nothing
# that runs mod code shares a container with the server's credentials; point CONTEXT_DROP_MODS_URL
# at the separate mods image (services/mods/Dockerfile).
FROM alpine:3.21 AS server
RUN apk add --no-cache ca-certificates nodejs \
	&& adduser -D -H -u 65532 appuser && mkdir /data && chown appuser:appuser /data
COPY --from=cloud-pi /opt/cloud-pi /opt/cloud-pi
COPY --from=build /out/context-drop-managed /context-drop-server
USER appuser
# With nothing else set, orgs live in /data/orgs.db and files under /data: mount a volume there.
ENV CONTEXT_DROP_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/context-drop-server"]

# Self-host (the default target): the pure server (no first-party extensions compiled in) plus
# Deno, so mods run in-process on loopback with nothing else to start. Deno needs glibc.
FROM denoland/deno:bin-2.9.5 AS deno

FROM debian:bookworm-slim AS selfhost
RUN apt-get update -q && apt-get install -yq --no-install-recommends ca-certificates libstdc++6 libatomic1 && rm -rf /var/lib/apt/lists/* \
	&& useradd -M -u 65532 appuser && mkdir /data && chown appuser /data
COPY --from=cloud-pi /opt/cloud-pi /opt/cloud-pi
COPY --from=cloud-pi /usr/local/bin/node /usr/local/bin/node
COPY --from=deno /deno /usr/local/bin/deno
COPY --from=build /out/context-drop-server /context-drop-server
USER appuser
ENV CONTEXT_DROP_DENO=/usr/local/bin/deno CONTEXT_DROP_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/context-drop-server"]
