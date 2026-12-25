#!/usr/bin/env bash
# 构建 fork 版 v2node 的 Linux 发行包（amd64 / arm64），产物与上游同名，供 script/deploy.sh 下载。
#   用法: script/build-release.sh <版本号> [输出目录，默认 dist]
# CI（.github/workflows/release.yml）和本地手动发版都用这个脚本。
set -euo pipefail

VERSION="${1:?用法: $0 <版本号> [输出目录]}"
OUT="${2:-dist}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

mkdir -p "$WORK/geo"
for f in geoip geosite; do
    # GitHub 偶尔连续返回 503，多等一会儿；raw 不行再从 Release 下载同一份文件
    curl -fsSL --retry 5 --retry-delay 10 --connect-timeout 15 --max-time 300 -o "$WORK/geo/$f.dat" \
        "https://raw.githubusercontent.com/Loyalsoldier/v2ray-rules-dat/release/$f.dat" ||
    curl -fsSL --retry 5 --retry-delay 10 --connect-timeout 15 --max-time 300 -o "$WORK/geo/$f.dat" \
        "https://github.com/Loyalsoldier/v2ray-rules-dat/releases/latest/download/$f.dat"
done

# GOARCH:产物名（与上游 friendly-filenames 一致）
for target in amd64:64 arm64:arm64-v8a; do
    goarch="${target%%:*}"
    name="${target##*:}"
    dir="$WORK/$name"
    mkdir -p "$dir"
    echo ">> linux/$goarch -> v2node-linux-$name.zip"
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" GOEXPERIMENT=jsonv2 \
        go build -o "$dir/v2node" -trimpath \
        -ldflags "-X 'github.com/wyx2685/v2node/cmd.version=$VERSION' -s -w -buildid=")
    cp "$ROOT/README.md" "$ROOT/LICENSE" "$WORK/geo/geoip.dat" "$WORK/geo/geosite.dat" "$dir/"
    rm -f "$OUT/v2node-linux-$name.zip"
    (cd "$dir" && zip -9qr "$OUT/v2node-linux-$name.zip" .)
    (cd "$OUT" && sha256 "v2node-linux-$name.zip" | awk '{print "SHA2-256= " $1}' > "v2node-linux-$name.zip.dgst")
done

(cd "$OUT" && sha256 v2node-linux-*.zip > SHA256SUMS && cat SHA256SUMS)
