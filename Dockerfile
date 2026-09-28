# Base images are pinned by digest (the multi-arch index digest), so a
# re-pushed tag can't change what ships. To bump one, resolve the tag's
# current index digest and replace the tag and digest together.
FROM golang:1.26-trixie@sha256:bdca99a00bc16590cb1a0bb4e698f5fc5d6a64e4d5eef13d9f18a0ee08e5fa65 AS builder

# Extra CA certificate (PEM text) for building and running behind a
# TLS-intercepting proxy, opt-in only:
#   make image EXTRA_CA_CERT=/usr/local/share/ca-certificates/mitmproxy-ca-cert.crt
# Nothing in the build context is trusted implicitly, and CI never sets it.
ARG EXTRA_CA_CERT=""
RUN if [ -n "$EXTRA_CA_CERT" ]; then \
      printf '%s\n' "$EXTRA_CA_CERT" > /usr/local/share/ca-certificates/extra-ca.crt && \
      update-ca-certificates; \
    fi

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

ARG VERSION=dev
ARG GIT_COMMIT=unknown

RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/myers/drawbar/pkg/version.Version=${VERSION} -X github.com/myers/drawbar/pkg/version.GitCommit=${GIT_COMMIT}" \
    -o /out/controller ./cmd/controller/

RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/myers/drawbar/pkg/version.Version=${VERSION} -X github.com/myers/drawbar/pkg/version.GitCommit=${GIT_COMMIT}" \
    -o /out/entrypoint ./cmd/entrypoint/

RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/myers/drawbar/pkg/version.Version=${VERSION} -X github.com/myers/drawbar/pkg/version.GitCommit=${GIT_COMMIT}" \
    -o /out/drawbar-cache ./cmd/cache/

# Debian rather than distroless: the controller shells out to git for action
# clones, and setup-shim runs `sh -c "cp /entrypoint ..."` from this image.
FROM debian:trixie-slim@sha256:a99cfc517144bc59b1978475ec53b46ecabec7e43635402ee5b77cc54cd1b20a
LABEL org.opencontainers.image.source=https://github.com/myers/drawbar
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
# See the builder stage. Empty (the default) leaves Debian's trust store alone.
ARG EXTRA_CA_CERT=""
RUN if [ -n "$EXTRA_CA_CERT" ]; then \
      printf '%s\n' "$EXTRA_CA_CERT" > /usr/local/share/ca-certificates/extra-ca.crt && \
      update-ca-certificates; \
    fi
RUN useradd -u 1000 -m runner
COPY --from=builder /out/controller /controller
COPY --from=builder /out/entrypoint /entrypoint
# The cache server, run as its own container next to the controller (#17).
COPY --from=builder /out/drawbar-cache /drawbar-cache
USER 1000
ENTRYPOINT ["/controller"]
