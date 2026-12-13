#!/bin/sh
# Keep the calendar day identical for local and CI builds (UTC+8).
set -eu
day=$(TZ=UTC-8 date +%Y%m%d)
commit=$(git rev-parse --short=7 HEAD 2>/dev/null || echo unknown)
printf 'v%s-%s\n' "$day" "$commit"
