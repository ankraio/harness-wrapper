# harness-wrapper

[![Deploy on Ankra](https://platform.ankra.app/deploy-on-ankra.svg)](https://platform.ankra.app/next/deploy?repo=ankraio/harness-wrapper)

One OpenAI- and Anthropic-compatible API, with function calling, in front of five model backends:

| Backend | What runs | Authenticates with |
|---|---|---|
| `claude-code` | Claude Code CLI (`claude`) | `ANTHROPIC_API_KEY` |
| `codex` | OpenAI Codex CLI (`codex exec`) | `CODEX_API_KEY` or `OPENAI_API_KEY` |
| `antigravity` | Google Antigravity CLI (`agy`) | `GEMINI_API_KEY` |
| `grok` | xAI Grok Build CLI (`grok`), or the xAI API | `XAI_API_KEY` |
| `ollama` | An Ollama server | `OLLAMA_BASE_URL` |

Any client that speaks OpenAI chat completions or Anthropic messages, including agent frameworks that rely on tool
calls, can use these backends. Tool calls go back to the client. The server never runs a client tool. The harnesses'
own tools (shell, file edits, web search) are switched off.

## Quick start

```sh
export HARNESS_WRAPPER_API_KEY="$(openssl rand -hex 32)"
docker run --rm -p 8080:8080 \
  -e HARNESS_WRAPPER_API_KEY \
  -e ANTHROPIC_API_KEY=... \
  registry.ankra.cloud/org-3b7dccca-0788-4470-9910-19478ae345ae-harness-wrapper/harness-wrapper/amd64@sha256:773fb007167e2a1844d4192d6088b09d7986d8be20289e82b97ce7eaaf1773c1
```

The published image is linux/amd64 only. On an arm64 machine, build it yourself (see [Building](#building)).

```sh
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $HARNESS_WRAPPER_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-code/sonnet",
    "messages": [{"role": "user", "content": "What is the weather in Oslo?"}],
    "tools": [{"type": "function", "function": {
      "name": "get_weather",
      "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}
    }}]
  }'
```

The OpenAI and Anthropic SDKs work when you set their base URL to `http://localhost:8080/v1` and their API key to
`HARNESS_WRAPPER_API_KEY`.

**On Kubernetes:** use the Helm chart in [`deploy/chart/harness-wrapper`](deploy/chart/harness-wrapper), or the
Deploy on Ankra button above. The button asks for the provider keys and generates the wrapper's API key. It
publishes the API at `https://harness.<your cluster domain>/v1/...`.

## API

| Method and path | Shape |
|---|---|
| `POST /v1/chat/completions` | OpenAI chat completions: `stream`, `stream_options.include_usage`, `tools`, `tool_choice`, assistant `tool_calls`, `role: "tool"` messages. `system` and `developer` messages become the system prompt. |
| `POST /v1/messages` | Anthropic messages: `system`, `stream`, `tools`, `tool_choice` (`auto`, `any`, `tool`, `none`), `tool_use` and `tool_result` blocks. `thinking` blocks are ignored. Server tools such as `web_search` are refused. |
| `GET /v1/models` | The OpenAI model list. With an `anthropic-version` header, it returns the Anthropic list instead. |
| `GET /healthz` | Liveness. Needs no key. |
| `GET /readyz` | Readiness: whether each enabled backend's executable or server answers. Needs no key and never says anything about credentials. |

**Models** are `<backend>/<model>`, for example `claude-code/opus`, `antigravity/default`,
`grok/default` or `ollama/qwen3:8b`.
- `<backend>/default`, or the bare backend name, uses the harness's own default model, or the backend's
  `_DEFAULT_MODEL` when one is set.
- A model id without a known backend prefix goes to the default backend unchanged. The default backend is
  `HARNESS_WRAPPER_DEFAULT_BACKEND`, or the first enabled backend when that is not set.
- Naming a backend that is not enabled returns 400.

**Errors** come in the caller's API shape, with these statuses:

| Status | Cause |
|---|---|
| 400 | Invalid request |
| 401 | Missing or wrong key |
| 413 | Body too large |
| 502 | The upstream failed, or returned output that is not valid. A harness that reports "Invalid API key" as ordinary text is caught here. |
| 503 | The backend's concurrency queue stayed full for `HARNESS_WRAPPER_QUEUE_TIMEOUT` |
| 504 | The request ran past `HARNESS_WRAPPER_REQUEST_TIMEOUT` |

## How function calling works

**Ollama and the xAI API** (`HARNESS_WRAPPER_GROK_MODE=api`) support tools natively. The wrapper passes the tools
through and forwards the calls. Ollama ignores `tool_choice`, so with Ollama the model decides whether to call a tool.
A `tool_choice` of `none` sends no tools.

**CLI harnesses** take one prompt and return one answer. For these backends the wrapper uses a structured protocol
instead:

1. The conversation becomes one prompt. It holds the client's system prompt, the declared tools with their JSON
   schemas, and the transcript. Earlier tool calls and tool results appear as tagged entries. The harness is told
   that it has no tools of its own and must answer with one JSON envelope:
   ```json
   {"type": "tool_calls", "content": null, "calls": [{"name": "get_weather", "arguments": "{\"city\":\"Oslo\"}"}]}
   {"type": "message", "content": "It is 12 degrees in Oslo.", "calls": []}
   ```
2. Where a harness can force structured output, the wrapper passes the envelope schema as a native flag. That is
   `--json-schema` for Claude Code, Antigravity and Grok, and `--output-schema` for Codex. The schema is
   strict-compatible: every field is required and `name` is an enum of the declared tools.
3. The reply is parsed. The wrapper tolerates code fences and prose around the JSON. It then checks the reply:
   - every call names a declared tool;
   - every call's arguments are valid against that tool's JSON schema;
   - the reply respects `tool_choice`.
4. If any check fails, the harness is asked once more, with the error appended to the prompt. If the second answer
   also fails, the request fails with 502 `invalid_upstream_output`. A client never receives a tool call that does
   not match its schema.
5. Valid calls are returned with fresh ids (`call_…`): as `tool_calls` with `finish_reason: "tool_calls"` in OpenAI,
   and as `tool_use` blocks with `stop_reason: "tool_use"` in Anthropic. The client runs the tools and sends the
   results back in the next request.

When a request declares no tools, the harness's text is returned as it is.

### Limits

- **Streaming from CLI harnesses is not token by token.** The harness runs to completion, then the wrapper streams
  the result as proper SSE events. While the harness runs, the wrapper sends SSE keepalives every 15 seconds:
  `: keepalive` comments for OpenAI and `ping` events for Anthropic. Ollama and the xAI API stream natively.
- **`temperature` and `max_tokens` are not applied to CLI harnesses**, because their headless modes have no such
  flags. Ollama and the xAI API receive them. Other sampling fields, such as `top_p` and `stop`, are ignored
  everywhere.
- **Images and other non-text content parts are refused.** Only text is supported.
- **Each request is a fresh harness session.** The client sends the whole conversation every time, as with any
  chat API. Long conversations therefore cost more tokens than they would in a native API.
- **Antigravity prompts are limited to 120 KiB.** The CLI takes its prompt as a command-line argument, and Linux
  limits a single argument to 128 KiB.
- **Text-error detection is a heuristic.** Some harnesses print an error such as "Invalid API key" as ordinary output
  with exit code 0. When a harness returns no structured output, a short answer that matches a known error phrase
  is treated as an error. A model answer that is only, for example, "Invalid API key" would be misread.

## Backends

All five were checked against official sources in December 2026. The pinned versions are in the `Dockerfile`.

### Claude Code (`claude-code`)

- **Install:** npm `@anthropic-ai/claude-code` 2.1.346. The image copies the native binary from the
  platform package (`@anthropic-ai/claude-code-linux-*`) and skips the npm install script.
- **Invocation:**
  ```sh
  claude -p --bare --output-format json --tools "" --no-session-persistence --strict-mcp-config \
    --disable-slash-commands --permission-mode dontAsk --system-prompt ... [--model ...] [--json-schema ...]
  ```
  The prompt goes in on stdin.
- **Tools:** `--tools ""` removes every built-in tool. `--strict-mcp-config` with no config loads no MCP servers.
- **Authentication:** `ANTHROPIC_API_KEY`. `--bare` reads no other credentials.
- **Output:** a JSON result object with `is_error`, `result`, `structured_output` and `usage`. With an invalid key it
  returns `is_error: true`, `subtype: "success"` and `result: "Invalid API key · Fix external API key"`.
- **Sources:**
  - https://code.claude.com/docs/en/headless
  - https://code.claude.com/docs/en/cli-reference

### Codex CLI (`codex`)

- **Install:** npm `@openai/codex` 0.177.3. The image copies the musl binary from the platform package and skips the
  install script.
- **Invocation:**
  ```sh
  codex exec --json --ephemeral --skip-git-repo-check --sandbox read-only --ignore-user-config --ignore-rules \
    --disable shell_tool --disable unified_exec --disable apps --disable plugins --disable browser_use \
    --disable computer_use --disable in_app_browser --disable image_generation --disable view_image \
    --disable shell_snapshot -c web_search="disabled" [--model ...] [--output-schema FILE] -
  ```
  The prompt goes in on stdin.
- **System prompt:** Codex has no system prompt flag, so the system prompt is placed at the top of the prompt.
- **Tools:** the feature flags above remove command execution, apps, plugins, browser, computer use and images. The
  read-only sandbox is a second barrier.
- **Authentication:** `CODEX_API_KEY`. Each run gets its own empty `CODEX_HOME`.
- **Output:** JSON Lines events. The answer is the last `item.completed` event of type `agent_message`. Errors come
  as `turn.failed` or `error` events.
- **Source:** https://developers.openai.com/codex/noninteractive

### Antigravity CLI (`antigravity`)

- **Install:** the official `agy` binary, 1.5.30. The image downloads the release archive from Google's public
  bucket and checks its pinned SHA-512.
- **Invocation:**
  ```sh
  agy --output-format json --settings '<session settings>' --disable-slash-commands [--model ...] \
    [--json-schema ...] --print=<prompt>
  ```
- **System prompt:** there is no system prompt flag, so the system prompt is placed at the top of the prompt.
- **Authentication:** `GEMINI_API_KEY`, which takes effect with `"modelProvider": "gemini"`.
- **Output:** a JSON object with `status`, `response`, `structured_output`, `error` and `usage`.
- **Sources:**
  - https://antigravity.google/docs/cli/headless
  - https://antigravity.google/docs/cli/reference
  - https://antigravity.google/docs/cli/permissions
  - https://antigravity.google/docs/install

> **Built-in tools are denied, not removed.** The Antigravity CLI has no flag that removes its built-in tools.
> The wrapper passes session settings with:
> - `toolPermission: "strict"`;
> - the terminal sandbox switched on;
> - deny rules for commands, unsandboxed execution, file reads and writes, URL reads and downloads, and MCP.
>
> In headless mode, an action that would need approval is refused. The model still sees the tool list. Treat this
> backend as permission-contained rather than tool-free, and run it only in the container, where the run directory
> is empty and temporary.

### Grok Build (`grok`)

- **Install:** the official xAI CLI `grok`, 2.0.15 (https://github.com/xai-org/grok-build). The image downloads the
  release binary from `x.ai/cli` and checks its pinned SHA-256. The npm package `@xai-official/grok` is an older
  line, and `grok-cli` / `grok-dev` on npm are community projects.
- **Invocation:**
  ```sh
  grok --output-format json --no-auto-update --no-alt-screen --verbatim --deny '*' \
    --disallowed-tools run_terminal_cmd,search_replace,web_search,web_fetch,Agent --disable-web-search \
    --no-subagents --no-plan --max-turns 4 --system-prompt-override ... [-m ...] [--json-schema ...] \
    --prompt-file FILE
  ```
  The run directory also holds a project settings file that denies every permission.
- **Authentication:** `XAI_API_KEY`.
- **Output:** a JSON object with `text`, `stopReason` and `usage`, or `{"type": "error", "message": ...}`.
- **Sources:**
  - https://docs.grok.com/build/overview
  - https://docs.grok.com/build/cli/headless-scripting
  - https://docs.grok.com/build/cli/reference
  - the grok-build user guide chapters "Headless mode" and "Permissions and safety"

> **The Grok CLI path has not been tested with a real key.** Its flags come from the official documentation and
> source. The test suite runs them against recorded output. The pinned binary does start in the container and
> reports its version. Without a valid key, it answers "Not signed in", which the wrapper maps to an authentication
> error.
>
> `HARNESS_WRAPPER_GROK_MODE=api` calls the OpenAI-compatible xAI API (`https://api.x.ai/v1`) directly. That mode
> has native tools and no CLI.

### Ollama (`ollama`)

- **Endpoint:** Ollama's OpenAI-compatible `/v1/chat/completions`, which supports tools and streaming but not
  `tool_choice`. `/api/version` answers readiness checks and `/api/tags` lists the models.
- **Source:** https://docs.ollama.com/api/openai-compatibility

## Security model

- **Authentication is required.**
  - The server refuses to start without `HARNESS_WRAPPER_API_KEY`, which must be at least 16 characters, unless
    `HARNESS_WRAPPER_ALLOW_UNAUTHENTICATED=true`.
  - Keys are accepted as `Authorization: Bearer` or `x-api-key`, and compared in constant time.
  - `/healthz` and `/readyz` need no key and reveal nothing about credentials.
- **Harness tools stay off.**
  - The built-in tools are disabled on every run, as described per backend above.
  - No request field or endpoint turns them on.
  - Client tools are never executed by the server.
- **Every CLI run is isolated.**
  - Each run gets a fresh temporary directory, with its own working directory and its own `HOME`, and the
    directory is removed when the run ends.
  - The environment holds only an allowlist (`PATH`, locale, proxy and CA variables), plus the one credential that
    harness needs.
  - The harness runs in its own process group. That group is killed when the request is cancelled or times out.
  - Output is capped at 16 MiB.
- **Requests are bounded.**
  - Request bodies have a size limit, and each request has a time limit.
  - Each backend has a concurrency limit, with a bounded wait in its queue.
- **Logs and responses are kept clean.**
  - Logs at `info` hold the method, path, status, backend, model and timings, never prompts or completions.
  - Upstream error text is redacted of anything that looks like a key before it is logged or returned.
- **Browsers are off by default.** CORS is off unless `HARNESS_WRAPPER_CORS_ALLOWED_ORIGINS` names origins.
- **The container is locked down.** It runs as non-root uid 10001 and works with a read-only root filesystem, with
  only `/tmp` writable.
- **The Helm chart publishes as little as possible.**
  - Its Ingress publishes only the three API paths, as exact matches.
  - It refuses to render an Ingress without an API key Secret.
  - Its NetworkPolicy admits only Traefik and ingress-nginx pods, and allows egress only to DNS and HTTPS.

The Deploy on Ankra NetworkPolicy also allows port 11434, so an in-cluster Ollama can be reached.

What the wrapper cannot do is stop a model from writing harmful content into a tool call's arguments. Treat tool
calls the way you treat any model output: validate them before your client acts on them.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `HARNESS_WRAPPER_API_KEY` | (required) | The key clients send. At least 16 characters. |
| `HARNESS_WRAPPER_ALLOW_UNAUTHENTICATED` | `false` | Start without a key. Only for a network only you can reach. |
| `HARNESS_WRAPPER_LISTEN_ADDRESS` | `:8080` | Listen address. |
| `HARNESS_WRAPPER_DEFAULT_BACKEND` | first enabled | Backend for model ids without a backend prefix. |
| `HARNESS_WRAPPER_REQUEST_TIMEOUT` | `5m` | Time limit of one request, including a retry. |
| `HARNESS_WRAPPER_QUEUE_TIMEOUT` | `30s` | How long a request waits for a backend slot before 503. |
| `HARNESS_WRAPPER_SHUTDOWN_TIMEOUT` | `30s` | Grace period for requests in flight on SIGTERM. |
| `HARNESS_WRAPPER_MAX_REQUEST_BYTES` | `4194304` | Largest request body. |
| `HARNESS_WRAPPER_CORS_ALLOWED_ORIGINS` | empty | Comma-separated browser origins. Empty keeps CORS off. |
| `HARNESS_WRAPPER_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `HARNESS_WRAPPER_WORK_DIRECTORY` | system temp | Parent of the per-run directories. |
| `HARNESS_WRAPPER_GROK_MODE` | `cli` | `cli` runs Grok Build. `api` calls the xAI API with native tools. |
| `HARNESS_WRAPPER_<BACKEND>_ENABLED` | set when its credential is | Force a backend on or off. |
| `HARNESS_WRAPPER_<BACKEND>_DEFAULT_MODEL` | harness default | Model used for `<backend>/default`. |
| `HARNESS_WRAPPER_<BACKEND>_MODELS` | empty | Comma-separated model ids listed by `/v1/models`. |
| `HARNESS_WRAPPER_<BACKEND>_MAX_CONCURRENCY` | `4` | Requests the backend runs at once. |
| `HARNESS_WRAPPER_<BACKEND>_BINARY` | `claude`, `codex`, `agy`, `grok` | Executable of a CLI backend. |
| `ANTHROPIC_API_KEY` | | Enables `claude-code`. |
| `CODEX_API_KEY`, `OPENAI_API_KEY` | | Enables `codex`. `CODEX_API_KEY` wins when both are set. |
| `GEMINI_API_KEY` | | Enables `antigravity`. |
| `GOOGLE_GEMINI_BASE_URL` | | Optional Gemini endpoint for `antigravity`. |
| `XAI_API_KEY` | | Enables `grok`. |
| `XAI_BASE_URL` | `https://api.x.ai/v1` | xAI API endpoint in `api` mode. |
| `OLLAMA_BASE_URL` | | Enables `ollama`, for example `http://ollama:11434`. |
| `OLLAMA_API_KEY` | | Optional bearer token for an Ollama behind a proxy. |

`<BACKEND>` is `CLAUDE_CODE`, `CODEX`, `ANTIGRAVITY`, `GROK` or `OLLAMA`.

`/readyz` returns 503 when no backend is enabled.

## Building

```sh
go test -race ./...
go build -o harness-wrapper ./cmd/harness-wrapper
docker buildx build --platform linux/amd64,linux/arm64 -t harness-wrapper .
```

## License

MIT. See [LICENSE](LICENSE). Each harness CLI in the container image is distributed under its own license.
