FROM golang:1.26.12-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS builder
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

FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
RUN adduser -D -u 10001 appuser
USER appuser
WORKDIR /app
COPY --from=builder /out/service /app/service
EXPOSE 8080
ENTRYPOINT ["/app/service"]
