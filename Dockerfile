# syntax=docker/dockerfile:1

# ---- build ------------------------------------------------------------------
FROM golang:1.26-alpine AS build
WORKDIR /src

# Dependencies first, so this layer is cached until go.mod/go.sum change.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/org-agent ./cmd/server \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
      -o /out/mockcli ./cmd/mockcli

# ---- runtime ----------------------------------------------------------------
# distroless/static: no shell, no package manager, CA certificates included.
# The :nonroot tag runs as uid/gid 65532.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/org-agent /app/org-agent
COPY --from=build /out/mockcli /app/mockcli

USER nonroot:nonroot
EXPOSE 8080

# There is no shell or curl in the image, so the binary probes itself:
# "org-agent healthcheck" performs GET /readyz against the local listener.
HEALTHCHECK --interval=10s --timeout=3s --start-period=20s --retries=3 \
  CMD ["/app/org-agent", "healthcheck"]

ENTRYPOINT ["/app/org-agent"]
