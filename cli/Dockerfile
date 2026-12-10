FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/context-drop-server ./cmd/context-drop-server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates \
	&& adduser -D -H -u 65532 appuser && mkdir /data && chown appuser:appuser /data
COPY --from=build /out/context-drop-server /context-drop-server
USER appuser
# With nothing else set, orgs live in /data/orgs.db and drops under /data: mount a volume there.
# Mods run in the separate mods image (Dockerfile.mods); point CONTEXT_DROP_MODS_URL at it.
ENV CONTEXT_DROP_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/context-drop-server"]
