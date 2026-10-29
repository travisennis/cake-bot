default:
    @just --list

# Install this clone's git hooks: commit messages must be Conventional Commits.
hooks:
    git config core.hooksPath .githooks
    @echo "Installed .githooks (commit-msg)."

build:
    go build -o bin/cake-telegram ./cmd/cake-telegram

check:
    python3 -B -m unittest discover -s examples/interaction-context -p 'test_*.py'
    go test -race ./...
    go vet ./...
    go build ./...

install:
    go build -o "{{env_var('HOME')}}/bin/cake-telegram" ./cmd/cake-telegram
