# Builder 1: Logseq frontend static build (based on upstream 0.10.15)
# Avoid apt-get in builder (old bullseye apt lists hit stale/404 packages via proxy);
# reuse official node image binaries instead.
FROM node:18-bookworm-slim AS node-tools

FROM clojure:temurin-11-tools-deps-1.11.1.1208-bullseye-slim AS frontend-builder

ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG NO_PROXY
ENV http_proxy=${HTTP_PROXY} https_proxy=${HTTPS_PROXY} no_proxy=${NO_PROXY} \
    HTTP_PROXY=${HTTP_PROXY} HTTPS_PROXY=${HTTPS_PROXY} NO_PROXY=${NO_PROXY} \
    ELECTRON_SKIP_BINARY_DOWNLOAD=1

COPY --from=node-tools /usr/local/bin/ /usr/local/bin/
COPY --from=node-tools /usr/local/lib/node_modules/ /usr/local/lib/node_modules/
COPY --from=node-tools /opt/yarn-v1.22.22 /opt/yarn-v1.22.22

WORKDIR /data

COPY . .

RUN yarn config set network-timeout 600000 -g && yarn install --network-timeout 600000

RUN yarn release

# Builder 2: Go bridge binary (stdlib only)
FROM golang:1.23-bookworm AS bridge-builder

ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG NO_PROXY
ENV http_proxy=${HTTP_PROXY} https_proxy=${HTTPS_PROXY} no_proxy=${NO_PROXY} \
    HTTP_PROXY=${HTTP_PROXY} HTTPS_PROXY=${HTTPS_PROXY} NO_PROXY=${NO_PROXY}

WORKDIR /src
COPY remote-fs/server/ ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /logseq-bridge .

# Runner: static frontend + Go bridge, non-root uid 1000 (no apt needed)
FROM debian:bookworm-slim
ARG SRC_COMMIT=unknown

COPY --from=frontend-builder /data/static /app/static
COPY --from=bridge-builder /logseq-bridge /app/logseq-bridge
RUN printf '%s\n' "${SRC_COMMIT}" > /app/SRC_COMMIT

USER 1000:1000
EXPOSE 3001

ENTRYPOINT ["/app/logseq-bridge"]
CMD ["--listen=0.0.0.0:3001", "--static=/app/static", "--graph=/graphroot/00-main", "--allow-write=false"]
