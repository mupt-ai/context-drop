FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY core/go.mod ./core/
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/context-drop-mods ./cmd/context-drop-mods

# Mods run in Deno, which needs glibc.
FROM denoland/deno:bin-2.9.5 AS deno

FROM debian:bookworm-slim
RUN apt-get update -q && apt-get install -yq --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/* \
	&& useradd -M -u 65532 appuser && mkdir /data && chown appuser /data
COPY --from=deno /deno /usr/local/bin/deno
COPY --from=build /out/context-drop-mods /context-drop-mods
USER appuser
ENV CONTEXT_DROP_DENO=/usr/local/bin/deno
VOLUME /data
EXPOSE 8081
ENTRYPOINT ["/context-drop-mods"]
