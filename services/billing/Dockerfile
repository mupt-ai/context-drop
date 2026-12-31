# The billing service (cmd/billing-server), built from this module alone: nothing in cli/ goes in.
FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/billing-server ./cmd/billing-server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -H -u 65532 appuser
COPY --from=build /out/billing-server /billing-server
USER appuser
EXPOSE 8080
ENTRYPOINT ["/billing-server"]
