#!/usr/bin/env bash
# Compatibility entry point for invoking the Go benchmark from the repository root.
set -euo pipefail
cd "$(dirname "$0")/../.."
exec go run ./tools/page_probe "$@"
