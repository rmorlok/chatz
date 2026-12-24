#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

unformatted=$(gofmt -l cmd internal web/*.go)
if [[ -n "$unformatted" ]]; then
  printf 'Run gofmt on the following files\n%s\n' "$unformatted" >&2
  exit 1
fi
go mod tidy -diff
go vet ./...
go build ./...
go test -race ./...
