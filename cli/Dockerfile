FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/context-drop-server ./cmd/context-drop-server

# Mods and chiefs of staff run in Deno, which needs glibc.
FROM denoland/deno:bin-2.9.5 AS deno

FROM debian:bookworm-slim
RUN apt-get update -q && apt-get install -yq --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/* \
	&& useradd -M -u 65532 appuser && mkdir /data && chown appuser /data
COPY --from=deno /deno /usr/local/bin/deno
COPY --from=build /out/context-drop-server /context-drop-server
# Chiefs of staff run on pi-durable, at the versions and checksums the server was built with.
RUN CONTEXT_DROP_DENO=/usr/local/bin/deno /context-drop-server install-pi-durable /opt/pi-durable
USER appuser
# With nothing else set, orgs live in /data/orgs.db and drops under /data: mount a volume there.
ENV CONTEXT_DROP_DENO=/usr/local/bin/deno CONTEXT_DROP_PI_DURABLE=/opt/pi-durable CONTEXT_DROP_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/context-drop-server"]
