# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
ARG VERSION=dev
ARG COMMIT=
ARG GOEXPERIMENT=
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} CGO_ENABLED=0 GOEXPERIMENT=${GOEXPERIMENT}
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath \
      -ldflags "-s -w \
        -X github.com/wnnce/sipstage/internal/version.Version=${VERSION} \
        -X github.com/wnnce/sipstage/internal/version.Commit=${COMMIT}" \
      -o /out/sipd ./cmd/sipd

FROM alpine:3.22
# ca-certificates: outbound HTTPS/TLS; tzdata: local timestamps when TZ is set.
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 10001 sipstage && adduser -S -u 10001 -G sipstage sipstage
COPY --from=build /out/sipd /usr/local/bin/sipd
USER 10001:10001
WORKDIR /app
# Admin (keep private), API (REST + WebSocket), SIP over UDP and TCP, SIP
# over TLS, RTP range. Match sip.transports and media.port_min/port_max; with
# Docker, host networking is simpler than publishing 10000 UDP ports.
EXPOSE 9090 8080 5060/udp 5060/tcp 5061/tcp 20000-29999/udp
ENTRYPOINT ["/usr/local/bin/sipd"]
CMD ["-config", "/app/configs/sipd.yaml"]
