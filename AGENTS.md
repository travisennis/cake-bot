# cake-telegram
Standalone Go Telegram bridge for the cake CLI. Keep changes inside this repository.
Use the Go standard library unless a dependency has a concrete benefit. Never launch real model runs during tests. Never pass model, profile, or reasoning overrides to cake. Preserve cake sandbox defaults. Never log bot tokens. Use fake HTTP and subprocess fixtures for verification.
Run `go test -race ./...`, `go vet ./...`, and `go build ./...` before handoff. Use Conventional Commits; `just hooks` installs the `commit-msg` hook that enforces the format.
