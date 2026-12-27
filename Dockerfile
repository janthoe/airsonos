# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/airsonos ./cmd/airsonos

FROM alpine:3.25
ARG VERSION=dev
ARG REVISION=unknown
ARG CREATED=""

LABEL org.opencontainers.image.title="airsonos" \
      org.opencontainers.image.description="Pure-Go AirPlay 2 and AirPlay 1 (RAOP) to Sonos S2 bridge" \
      org.opencontainers.image.url="https://github.com/janthoe/airsonos" \
      org.opencontainers.image.source="https://github.com/janthoe/airsonos" \
      org.opencontainers.image.documentation="https://github.com/janthoe/airsonos#readme" \
      org.opencontainers.image.vendor="janthoe" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.created="${CREATED}" \
      org.opencontainers.image.licenses="MIT"

RUN apk add --no-cache ffmpeg \
	&& adduser -D -H -u 1000 airsonos \
	&& mkdir -p /config \
	&& chown airsonos:airsonos /config

COPY --from=builder /out/airsonos /usr/local/bin/airsonos

USER airsonos
WORKDIR /config

EXPOSE 9490/tcp
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
	CMD ["/usr/local/bin/airsonos", "--healthcheck", "-x", "/config/config.yaml"]

ENTRYPOINT ["/usr/local/bin/airsonos"]
CMD ["-Z", "-x", "/config/config.yaml"]
