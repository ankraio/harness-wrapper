# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [0.1.0] - 2026-12-12

### Added

- OpenAI `POST /v1/chat/completions` and Anthropic `POST /v1/messages`, streaming and non-streaming, with
  function calling (`tools`, `tool_choice`, `tool_calls`/`role: tool`, `tool_use`/`tool_result`).
- `GET /v1/models` in OpenAI or Anthropic shape, `GET /healthz` and `GET /readyz`.
- Backends: Claude Code 2.1.346, Codex CLI 0.177.3, Antigravity CLI 1.5.30, Grok Build 2.0.15 (CLI, or the xAI API
  with `HARNESS_WRAPPER_GROK_MODE=api`) and Ollama.
- A structured JSON tool-call protocol for CLI harnesses, with schema validation of every call and one retry.
- Bearer or `x-api-key` authentication, request size and time limits, per-backend concurrency limits and graceful
  shutdown.
- Container image (non-root, read-only root filesystem), Helm chart, Deploy on Ankra file and Ankra Pipelines
  definition.
