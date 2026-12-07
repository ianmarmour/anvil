# AGENTS.md — Anvil Go Engineering Standards

This document defines the Go engineering practices and conventions for `anvil`. All code changes in this repository must follow these guidelines.

## Core Principles

- **Uniformity and simplicity:** Favor clear, boring, idiomatic Go over clever abstractions. Keep functions small, shallow, and predictable.
- **Accept interfaces, return structs:** Define small, focused interfaces at the consumer package rather than the producer (for example, `wpp.Transport` for BLE I/O or store interfaces in HTTP handlers) so behavior is decoupled and unit-testable offline.
- **Make the zero value useful:** Design structs so their zero value works cleanly without mandatory constructors whenever practical (for example, `wpp.Decoder` buffers on first `Feed`, and configs apply sensible defaults when fields are unset).
- **Wrap errors with context:** Propagate errors using `fmt.Errorf("action context: %w", err)` so callers can inspect chains with `errors.Is` and `errors.As` while logs explain *what* failed at each boundary. Never discard errors silently without an explicit reason.
- **Propagate `context.Context`:** Pass `ctx context.Context` as the first parameter to every function or method that performs I/O, BLE, database, or network calls so timeouts, deadlines, and cancellation flow cleanly through the call stack. Never store a `context.Context` inside a struct.

## Naming Conventions

- **Name packages after what they do:** Use short, lowercase, singular package names describing their responsibility (`firmware`, `wpp`, `ble`, `store`, `scaleapi`, `web`, `tz`). Avoid catch-all names like `util`, `common`, or `helpers`.
- **Avoid stuttering:** Do not repeat the package name in exported types or functions:
  - Prefer `ble.New()` over `ble.NewAdapter()` or `ble.NewBLEAdapter()`.
  - Prefer `store.Open(ctx, path)` over `store.OpenStore(ctx, path)`.
  - Prefer `wpp.New(transport)` over `wpp.NewWPPSession(transport)`.
  - Prefer `firmware.Generate(ctx, ...)` over `firmware.GenerateFirmware(ctx, ...)`.
- **Avoid `Get` prefixes:** Name getters after the noun they return (for example, `Server(ctx)` and `WiFi(ctx)` instead of `GetServer(ctx)` and `GetWiFi(ctx)`; `SetServer(ctx, ...)` for setters).

## Architecture Boundaries

- **`cmd/anvil-server`** (TrueNAS SCALE / Docker target) must remain pure Go (`CGO_ENABLED=0`) with zero Bluetooth or platform-specific C dependencies so multi-arch Linux builds (`linux/amd64`, `linux/arm64`) cross-compile cleanly.
- **`cmd/anvil-cli`** (macOS / Linux laptop tool) owns BLE scanning, probing, firmware patching/flashing, and initial scale provisioning.
- Never log secrets (device session secrets, Wi-Fi passwords, admin/sync passwords, or session tokens).

## Verification & Enforcement

Before finishing any code change, always run:

```sh
gofmt -s -w .
go vet ./...
go test -race ./...
```

Ensure `gofmt -l .` produces no output and all unit tests pass.

## Git & Pull Requests

- **Author & attribution:** Author all commits and pull requests strictly under the repository owner's Git/GitHub identity. Never mention Antigravity or include AI co-author trailers in commit messages, PR titles, or PR descriptions.
- **PR format:** Every pull request description must contain:
  1. A concise introductory paragraph summarizing the purpose of the change.
  2. A bulleted list of what changed, with each bullet consisting of 1–2 sentences explaining the change.
- **Merging:** Merge pull requests into `main` once posted and verified.

