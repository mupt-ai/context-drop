# Build with the repository root as context.
ARG GO_IMAGE=golang:1.27.4
FROM ${GO_IMAGE} AS build
WORKDIR /src
ENV GOTOOLCHAIN=local CGO_ENABLED=0
COPY go.mod go.sum ./
COPY core/go.mod core/go.sum ./core/
RUN go mod download && go mod verify

COPY core/ ./core/
COPY modkit/ ./modkit/
COPY mods/ ./mods/
COPY sdk/ ./sdk/
COPY extensions/ ./extensions/
COPY server/ ./server/
COPY cmd/cdrop-server/ ./cmd/cdrop-server/
RUN --network=none go build -mod=readonly -trimpath -buildvcs=false -o /cdrop-server ./cmd/cdrop-server

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /cdrop-server /cdrop-server
USER 65532:65532
ENV LISTEN_ADDR=0.0.0.0:8080
EXPOSE 8080/tcp
STOPSIGNAL SIGTERM
ENTRYPOINT ["/cdrop-server"]
