FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY pkg ./pkg
ARG SERVICE=gateway
ARG VERSION=dev
ARG GIT_COMMIT=none
RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/kh1011/creditproxy/pkg/version.Version=${VERSION} \
              -X github.com/kh1011/creditproxy/pkg/version.Commit=${GIT_COMMIT}" \
    -o /out/service ./cmd/${SERVICE}

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN adduser -D -u 10001 appuser
USER appuser
WORKDIR /app
COPY --from=builder /out/service /app/service
EXPOSE 8080
ENTRYPOINT ["/app/service"]
