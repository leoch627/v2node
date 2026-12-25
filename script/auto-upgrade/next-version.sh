#!/usr/bin/env bash
# 输出 tag=<下一个版本>；和上一个 audit 版相比 Go 代码没变化时输出 tag=（不发版）
# 版本号 = 已合并的最新上游标签 + "-audit.N"，例如 v0.4.8-audit.2
set -euo pipefail
UPSTREAM="${UPSTREAM:-https://github.com/wyx2685/v2node}"
git fetch -q "$UPSTREAM" 'refs/tags/v*:refs/tags/v*' 2>/dev/null || true
last="$(git tag --merged HEAD --list 'v*-audit.*' --sort=-creatordate | head -1)"
if [[ -n "$last" ]] && git diff --quiet "$last" HEAD -- '*.go' go.mod go.sum script/build-release.sh; then
    echo "tag="; exit 0
fi
base="$(git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude '*-audit.*' HEAD)"
n="$(git tag --list "$base-audit.*" | sed 's/.*-audit\.//' | grep -E '^[0-9]+$' | sort -n | tail -1 || true)"
echo "tag=$base-audit.$(( ${n:-0} + 1 ))"
