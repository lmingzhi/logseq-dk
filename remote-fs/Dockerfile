# Builder 1: Logseq frontend static build (based on upstream 0.10.15 Dockerfile)
FROM clojure:temurin-11-tools-deps-1.11.1.1208-bullseye-slim AS frontend-builder

ARG DEBIAN_FRONTEND=noninteractive
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG NO_PROXY
ENV http_proxy=${HTTP_PROXY} https_proxy=${HTTPS_PROXY} no_proxy=${NO_PROXY} \
    HTTP_PROXY=${HTTP_PROXY} HTTPS_PROXY=${HTTPS_PROXY} NO_PROXY=${NO_PROXY}

RUN apt-get update && apt-get install -y --no-install-recommends \
    curl \
    ca-certificates \
    apt-transport-https \
    gpg \
    build-essential libcairo2-dev libpango1.0-dev libjpeg-dev libgif-dev librsvg2-dev

# install NodeJS & yarn
RUN curl -sL https://deb.nodesource.com/setup_18.x | bash - && \
    apt-get update && apt-get install -y nodejs yarn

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

# Runner: static frontend + Go bridge, non-root uid 1000
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata && \
    rm -rf /var/lib/apt/lists/* && \
    (getent passwd 1000 >/dev/null || useradd -u 1000 -U -m appuser)

COPY --from=frontend-builder /data/static /app/static
COPY --from=bridge-builder /logseq-bridge /app/logseq-bridge

USER 1000:1000
EXPOSE 3001

ENTRYPOINT ["/app/logseq-bridge"]
CMD ["--listen=0.0.0.0:3001", "--static=/app/static", "--graph=/graphroot/00-main", "--allow-write=false"]
