#!/usr/bin/env bash
# Regenerates docs/ (the swagger contract) from the handlers' godoc. Run after any API change.
# Definitions are named by struct name only (--useStructName), so they never carry the module path.
set -euo pipefail
cd "$(dirname "$0")/.."
command -v swag >/dev/null || { echo "swag not found: go install github.com/swaggo/swag/cmd/swag@v1.16.4" >&2; exit 1; }
swag init -q -g cmd/app/main.go -o docs --parseInternal --parseDependencyLevel 1 --useStructName
