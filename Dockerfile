# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
RUN apk add --no-cache ca-certificates
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/transfer ./cmd/transfer
COPY internal ./internal
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out && \
    GOOS="$TARGETOS" GOARCH="$TARGETARCH" go build -trimpath -ldflags="-s -w" -o /out/transfer ./cmd/transfer && \
    mkdir -m 0700 /out/data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/transfer /transfer
COPY --from=build --chown=65532:65532 /out/data/ /data/
ENV DB_PATH=/data/transfer.sqlite3 TOKEN_FILE=/data/token.json
USER 65532:65532
ENTRYPOINT ["/transfer"]
CMD ["serve"]
HEALTHCHECK --interval=1m --timeout=5s --start-period=15s CMD ["/transfer", "status"]
