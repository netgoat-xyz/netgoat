# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
RUN apk add --no-cache git
WORKDIR /src
COPY wafscript ./wafscript
COPY services/netgoat/go.mod services/netgoat/go.sum ./services/netgoat/
WORKDIR /src/services/netgoat
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY services/netgoat/ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -buildid=" -o /out/netgoat . \
    && mkdir -p /out/database

FROM busybox:1.38.0-musl AS healthcheck

FROM gcr.io/distroless/static-debian13:nonroot
LABEL org.opencontainers.image.description="Minimal hardened NetGoat edge proxy runtime" \
      org.opencontainers.image.base.name="gcr.io/distroless/static-debian13:nonroot"
WORKDIR /app
COPY --from=healthcheck /bin/busybox /busybox
COPY --from=build --chown=nonroot:nonroot /out/netgoat /app/netgoat
COPY --from=build --chown=nonroot:nonroot /out/database /app/database
COPY --chown=nonroot:nonroot services/netgoat/public ./public
COPY --chown=nonroot:nonroot services/netgoat/config.yml ./config.yml
USER nonroot:nonroot
EXPOSE 8080
ENV NO_COLOR=1 \
    GOMEMLIMIT=192MiB
HEALTHCHECK --interval=15s --timeout=5s --retries=10 --start-period=25s CMD ["/busybox", "wget", "-qO-", "http://127.0.0.1:8080/__netgoat/metrics"]
ENTRYPOINT ["/app/netgoat"]
