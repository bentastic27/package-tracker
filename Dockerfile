# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

ARG TARGETOS=linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
  go build -trimpath -ldflags="-s -w" -o /out/package-tracker ./cmd/package-tracker \
  && mkdir -p /out/data

FROM scratch

COPY --from=build /out/package-tracker /package-tracker
COPY --from=build --chown=65532:65532 /out/data /data

ENV PORT=8000 \
  DB_PATH=/data/package-tracker.db
USER 65532:65532

EXPOSE 8000
VOLUME ["/data"]
STOPSIGNAL SIGTERM
ENTRYPOINT ["/package-tracker"]
