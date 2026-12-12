# Contributing

Thanks for helping. Issues and pull requests are welcome.

## Before you open a pull request

```sh
gofmt -l .                 # prints nothing
go vet ./...
go test -race ./...
golangci-lint run ./...    # v2, configured in .golangci.yml
helm lint --strict deploy/chart/harness-wrapper --set auth.existingSecret=example
```

The same checks run in CI (`.ankra/pipeline.yaml`).

## Conventions

- Identifiers are spelled out in full: `request`, `response`, `configuration`, `message`, `runError`. `ctx`, `ok`,
  short receivers and `i`/`j` in short loops are the exceptions.
- Exported symbols carry doc comments. Function bodies carry no narration comments.
- Every new behaviour gets a test, covering the failure path too. CLI backends are tested with the fake harness in
  `internal/harness/testdata/fake-harness.sh` and recorded outputs, never with real credentials.
- Never log prompts, completions or credentials at `info` or above.
- A harness upgrade updates its pinned version in the `Dockerfile`, re-checks the flags that disable its built-in
  tools, and refreshes the recorded outputs in `internal/harness/testdata/`.

## Reporting security problems

Do not open a public issue. See [SECURITY.md](SECURITY.md).
