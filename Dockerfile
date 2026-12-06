# check=skip=InvalidDefaultArgInFrom
# Built by `make image`, which passes GO_IMAGE from the Makefile: the Makefile's
# GO_IMAGE pin (tag + multi-arch index digest) is the single source of the Go
# toolchain, so there is deliberately no default here and a bare `docker build`
# fails with "base name should not be blank".
ARG GO_IMAGE

# The build stage runs on the builder's own platform and cross-compiles, so a
# multi-platform build needs no emulation (GO_IMAGE is a multi-arch index).
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/spendd ./cmd/spendd

# distroless static: CA certificates, no shell, non-root user (uid 65532).
# Digest of the multi-arch index for gcr.io/distroless/static-debian12:nonroot,
# from `docker buildx imagetools inspect <tag>` on 2026-12-06.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG VERSION=dev
ARG COMMIT=none
LABEL org.opencontainers.image.title="spendd" \
      org.opencontainers.image.description="AI spend attribution from OpenTelemetry GenAI telemetry" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.source="https://github.com/alexremn/spendd" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}"
COPY --from=build /out/spendd /spendd
# Numeric, so Kubernetes can verify runAsNonRoot (nonroot = 65532).
USER 65532:65532
ENTRYPOINT ["/spendd"]
