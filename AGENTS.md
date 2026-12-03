# cake-bot
Standalone Go Telegram bridge for the cake CLI. Keep changes inside this repository.
Use the Go standard library unless a dependency has a concrete benefit. Never launch real model runs during tests. Never pass model, profile, or reasoning overrides to cake. Preserve cake sandbox defaults. Never log bot tokens. Use fake HTTP and subprocess fixtures for verification.
Run `just ci` (Python hook tests, Go race tests, vet, build, version check) before handoff. Use Conventional Commits; `just hooks` installs the `commit-msg` hook that enforces the format. Releases are tag-driven through `.goreleaser.yaml`; run `just release-check` before tagging, and never tag a dirty worktree.
