# syntax=docker/dockerfile:1.7
#
# harness-wrapper with Claude Code, Codex, the Antigravity CLI and Grok Build installed at
# pinned versions. Every harness ships a native binary, so the runtime image needs no
# Node.js: npm runs only in the stage that fetches the Claude Code and Codex packages.
#
#   docker buildx build --platform linux/amd64,linux/arm64 -t ghcr.io/ankraio/harness-wrapper:0.1.0 .

ARG GO_IMAGE=golang:1.26-bookworm
ARG NODE_IMAGE=node:24.11.1-bookworm-slim
ARG RUNTIME_IMAGE=debian:13-slim

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS server
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /source
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" -o /out/harness-wrapper ./cmd/harness-wrapper

# npm packages: install scripts are skipped; the platform package that npm selects as an
# optional dependency already holds the native binary, which is copied out directly.
FROM ${NODE_IMAGE} AS npm-harnesses
ARG CLAUDE_CODE_VERSION=2.1.346
ARG CODEX_VERSION=0.177.3
WORKDIR /harnesses
RUN npm install --ignore-scripts --no-audit --no-fund --omit=dev --prefix /harnesses \
      "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" "@openai/codex@${CODEX_VERSION}" \
 && mkdir -p /out/bin /out/opt \
 && cp node_modules/@anthropic-ai/claude-code-linux-*/claude /out/bin/claude \
 && codex_vendor=$(find node_modules/@openai -maxdepth 4 -type d -path '*/vendor/*-unknown-linux-musl' | head -n 1) \
 && test -n "$codex_vendor" \
 && mkdir -p /out/opt/codex \
 && cp -r "$codex_vendor/bin" "$codex_vendor/codex-path" /out/opt/codex/ \
 && mkdir -p /out/opt/codex/codex-resources \
 && cp "$codex_vendor/codex-resources/bwrap" /out/opt/codex/codex-resources/ \
 && rm -f /out/opt/codex/bin/codex-code-mode-host

# Antigravity CLI and Grok Build are published as release archives and binaries with
# checksums; the versions and checksums are pinned here.
FROM ${RUNTIME_IMAGE} AS binary-harnesses
ARG TARGETARCH
ARG ANTIGRAVITY_VERSION=1.5.30-6546581994995712
ARG ANTIGRAVITY_SHA512_AMD64=de52a594377781005cf96e28736e15f9e198abec6c473a366ada3c96072798d37a6327c8af4e6297e9bada5f3a1419c686588d85d09ac59a38335525d99dc868
ARG ANTIGRAVITY_SHA512_ARM64=9d8cd240217558b6bfd78d1128f61972266e2da8461f1c0a099e211042847863c50bc9873232f3927b123901585faa8513375b614cd4318817452b41562f0e83
ARG GROK_VERSION=2.0.15
ARG GROK_SHA256_AMD64=20ffe0ce67642d8e24092ec0e63d7ae0c3108c8aaf804f929066a63f583cf7cf
ARG GROK_SHA256_ARM64=97ab22d444ff3a30ec7ac54dd51b52eb6af8bc86679122c4d670be498efd8eb7
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /download
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) agy_path=linux-x64/cli_linux_x64.tar.gz; agy_sum=$ANTIGRAVITY_SHA512_AMD64; grok_platform=linux-x86_64; grok_sum=$GROK_SHA256_AMD64 ;; \
      arm64) agy_path=linux-arm/cli_linux_arm64.tar.gz; agy_sum=$ANTIGRAVITY_SHA512_ARM64; grok_platform=linux-aarch64; grok_sum=$GROK_SHA256_ARM64 ;; \
      *) echo "unsupported architecture $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o agy.tar.gz "https://storage.googleapis.com/antigravity-public/antigravity-cli/${ANTIGRAVITY_VERSION}/${agy_path}"; \
    echo "${agy_sum}  agy.tar.gz" | sha512sum -c -; \
    tar -xzf agy.tar.gz antigravity; \
    curl -fsSL -o grok "https://x.ai/cli/unified/agent-host-${GROK_VERSION}-${grok_platform}"; \
    echo "${grok_sum}  grok" | sha256sum -c -; \
    mkdir -p /out/bin; \
    install -m 0755 antigravity /out/bin/agy; \
    install -m 0755 grok /out/bin/grok

FROM ${RUNTIME_IMAGE}
ARG VERSION=dev
LABEL org.opencontainers.image.title="harness-wrapper" \
      org.opencontainers.image.description="Coding-agent harnesses behind one OpenAI- and Anthropic-compatible API with function calling" \
      org.opencontainers.image.source="https://github.com/ankraio/harness-wrapper" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="${VERSION}"
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 10001 harness \
 && useradd --uid 10001 --gid 10001 --no-create-home --home-dir /tmp --shell /usr/sbin/nologin harness
COPY --from=npm-harnesses /out/bin/claude /usr/local/bin/claude
COPY --from=npm-harnesses /out/opt/codex /opt/codex
COPY --from=binary-harnesses /out/bin/agy /usr/local/bin/agy
COPY --from=binary-harnesses /out/bin/grok /usr/local/bin/grok
COPY --from=server /out/harness-wrapper /usr/local/bin/harness-wrapper
RUN ln -s /opt/codex/bin/codex /usr/local/bin/codex
ENV HOME=/tmp \
    TMPDIR=/tmp \
    HARNESS_WRAPPER_LISTEN_ADDRESS=:8080 \
    DISABLE_AUTOUPDATER=1
USER 10001:10001
RUN harness-wrapper --version && claude --version && codex --version && agy --version && grok --version \
 && find /tmp -mindepth 1 -maxdepth 1 -user 10001 -exec rm -rf {} +
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["harness-wrapper", "healthcheck"]
ENTRYPOINT ["harness-wrapper"]
