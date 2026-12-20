FROM docker.io/oven/bun:1.4.3 AS panel

RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*

WORKDIR /panel
ARG MANAGEMENT_UI_COMMIT=e7e7cba4770d85a27442aa5b2f8d3509bc4afe21
RUN git init && git remote add origin https://github.com/rexlManu/Cli-Proxy-API-Management-Center.git && git fetch --depth 1 origin "${MANAGEMENT_UI_COMMIT}" && git checkout --detach FETCH_HEAD
RUN bun install --frozen-lockfile
RUN VERSION=quota-ledger-${MANAGEMENT_UI_COMMIT} bun run build

FROM docker.io/library/golang:1.26.10-bookworm AS builder

RUN apt-get update && apt-get install -y --no-install-recommends build-essential git && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .

ARG VERSION=v8.1.21-earliest-reset
ARG COMMIT=none
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=1 GOOS=linux go build -buildvcs=false -ldflags="-s -w -X 'main.Version=${VERSION}' -X 'main.Commit=${COMMIT}' -X 'main.BuildDate=${BUILD_DATE}'" -o /CLIProxyAPI ./cmd/server/

FROM docker.io/library/debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends tzdata ca-certificates curl lame && rm -rf /var/lib/apt/lists/*
WORKDIR /CLIProxyAPI
COPY --from=builder /CLIProxyAPI ./CLIProxyAPI
COPY --from=panel /panel/dist/index.html /opt/cliproxy-panel/management.html

ENV TZ=Etc/UTC MANAGEMENT_STATIC_PATH=/opt/cliproxy-panel
EXPOSE 8317
# --local-model keeps the built-in catalogs, which list gpt-6.3-astra. Remove it once the official catalogs list that model.
CMD ["./CLIProxyAPI", "--config", "/config/config.yaml", "--local-model"]
