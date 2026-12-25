#!/usr/bin/env bash
# leoch627/v2node 一键部署 / 升级 / 回滚（带 Audit 的 fork 版）
#
# 部署（新机器，或从 V2bX / XrayR / 上游 v2node 切换）：
#   bash <(curl -fsSL https://raw.githubusercontent.com/leoch627/v2node/main/script/deploy.sh) \
#     --api-host https://面板地址 --api-key 通讯密钥 --node-id 1,2
#   （面板 扩展设置 → v2node 部署与审计 开启 Audit 后，上报地址和 Token 由面板随节点配置下发，不用 --audit-token；
#    面板「v2node 一键部署」页面和节点编辑框会直接生成这条命令）
# 升级（保留现有配置，只换二进制到最新 Release 并重启）：
#   bash <(curl -fsSL https://raw.githubusercontent.com/leoch627/v2node/main/script/deploy.sh) upgrade
# 回滚到上一次部署前的状态（恢复旧二进制/配置并重新启用旧后端）：
#   bash <(curl -fsSL https://raw.githubusercontent.com/leoch627/v2node/main/script/deploy.sh) rollback
#
# 国内机器：脚本检测到本机公网 IP 在中国大陆时，自动用 https://gh-proxy.com/ 加速下载，不用加参数。
# 但上面的命令本身要先能拉到脚本，国内请用 README 里带检测的写法。
#
# 流程：先下载、校验、准备好配置（旧服务照常跑）→ 备份 → 停旧后端、换二进制、启动 v2node（断流约 1~3 秒）
# → 健康检查，启动失败自动回滚。旧后端（V2bX / XrayR）只停用不删除。
set -uo pipefail

REPO="leoch627/v2node"
RAW_BASE="https://raw.githubusercontent.com/${REPO}/main"
DEFAULT_AUDIT_ENDPOINT="https://analyze.starrails.de/api/ingest/node"

BIN_DIR="/usr/local/v2node"
CONF_DIR="/etc/v2node"
CONF_FILE="${CONF_DIR}/config.json"
UNIT_FILE="/etc/systemd/system/v2node.service"
BACKUP_ROOT="/root/v2node-backup"
OLD_SERVICES=(V2bX XrayR)

red='\033[0;31m'; green='\033[0;32m'; yellow='\033[0;33m'; plain='\033[0m'
info() { echo -e "${green}==>${plain} $*"; }
warn() { echo -e "${yellow}[警告]${plain} $*" >&2; }
die()  { echo -e "${red}[错误]${plain} $*" >&2; exit 1; }

usage() {
    cat <<'EOF'
用法: deploy.sh [install|upgrade|rollback] [选项]

动作（默认 install）:
  install            安装或切换到 fork 版 v2node；给了面板参数就写新配置，没给就沿用/导入现有配置。
                     本机在跑的 V2bX / XrayR 会被停用（端口让给 v2node）
  upgrade            只升级二进制，保留 /etc/v2node/config.json 不变，不碰 V2bX / XrayR
  rollback           恢复最近一次备份（旧二进制、配置、unit），重新启用当时在跑的旧后端

面板参数（三个要一起给）:
  --api-host URL     面板地址，如 https://panel.example.com
  --api-key KEY      节点通讯密钥
  --node-id ID[,ID]  节点 ID，多个用逗号分隔（同一面板、同一密钥）

Audit（防滥用上报）:
  推荐在面板 扩展设置 → v2node 部署与审计 里统一开启，由面板下发（覆盖本地 Audit 块），下面的参数可以不用。
  --audit-token T    在本地配置里开启 Audit 并写入上报 Token（面板没下发时才生效）
  --audit-endpoint U 上报地址（不给时沿用现有配置里的，没有则用 https://analyze.starrails.de/api/ingest/node）
  --no-audit         从配置里去掉 Audit 块

其他:
  --version TAG      安装指定 Release 版本（默认最新）
  --gh-proxy PREFIX  GitHub 下载加速前缀；不给时自动检测，国内 IP 用 https://gh-proxy.com/，国外直连。
                     none = 不用加速。也可以用环境变量 GH_PROXY。
                     校验值只从 GitHub 获取（SHA256SUMS，拿不到时用 api.github.com 的摘要），不经过加速站
  --pkg-base URL     从面板下载程序包（面板生成的命令会自动带上），面板拿不到时再用 GitHub。
                     必须是 https；校验值优先用 GitHub 的，GitHub 连不上时用面板给的
  --trust-proxy      GitHub 和它的 API 都拿不到校验值时，允许从加速前缀获取（加速站可同时篡改包和校验值）
  --no-rollback      启动失败时不自动回滚（排查用）
  --dry-run          只下载校验并打印将写入的配置（密钥打码），不改动机器（rollback 不支持）
  --ready-timeout S  等待所有节点启动完成的秒数（默认 90）
  -h, --help         显示帮助

没给面板参数且本机还没有 /etc/v2node/config.json 时，会自动从 /etc/V2bX/config.json
或 /etc/XrayR/config.yml 导入 ApiHost / ApiKey / NodeID。
EOF
}

ACTION="install"
API_HOST=""; API_KEY=""; NODE_IDS=""
AUDIT_TOKEN=""; AUDIT_ENDPOINT=""; NO_AUDIT=0
VERSION=""; GH_PROXY="${GH_PROXY:-}"; TRUST_PROXY=0; PKG_BASE=""; AUTO_ROLLBACK=1; DRY_RUN=0; READY_TIMEOUT=90

need_arg() { [[ $# -ge 2 && -n "$2" ]] || die "参数 $1 需要一个值"; }
while [[ $# -gt 0 ]]; do
    case "$1" in
        install|upgrade|update|rollback) ACTION="$1"; [[ "$1" == update ]] && ACTION=upgrade; shift ;;
        --api-host)       need_arg "$@"; API_HOST="${2%/}"; shift 2 ;;
        --api-key)        need_arg "$@"; API_KEY="$2"; shift 2 ;;
        --node-id)        need_arg "$@"; NODE_IDS="$2"; shift 2 ;;
        --audit-token)    need_arg "$@"; AUDIT_TOKEN="$2"; shift 2 ;;
        --audit-endpoint) need_arg "$@"; AUDIT_ENDPOINT="$2"; shift 2 ;;
        --no-audit)       NO_AUDIT=1; shift ;;
        --version)        need_arg "$@"; VERSION="$2"; shift 2 ;;
        --gh-proxy)       need_arg "$@"; GH_PROXY="$2"; shift 2 ;;
        --pkg-base)       need_arg "$@"; PKG_BASE="${2%/}"; [[ "$PKG_BASE" == https://* ]] || die "--pkg-base 必须是 https 地址"; shift 2 ;;
        --trust-proxy)    TRUST_PROXY=1; shift ;;
        --ready-timeout)  need_arg "$@"; READY_TIMEOUT="$2"; [[ "$2" =~ ^[0-9]+$ ]] || die "--ready-timeout 要是秒数"; shift 2 ;;
        --no-rollback)    AUTO_ROLLBACK=0; shift ;;
        --dry-run)        DRY_RUN=1; shift ;;
        -h|--help)        usage; exit 0 ;;
        *) die "未知参数: $1（--help 查看用法）" ;;
    esac
done

if [[ -n "$API_HOST$API_KEY$NODE_IDS" ]]; then
    [[ -n "$API_HOST" && -n "$API_KEY" && -n "$NODE_IDS" ]] || die "--api-host / --api-key / --node-id 必须一起给"
    [[ "$NODE_IDS" =~ ^[0-9]+(,[0-9]+)*$ ]] || die "--node-id 只能是数字，多个用逗号分隔: $NODE_IDS"
    [[ "$ACTION" == upgrade ]] && die "upgrade 不改配置；要换面板参数请用 install"
fi
[[ -n "$AUDIT_TOKEN" && $NO_AUDIT -eq 1 ]] && die "--audit-token 和 --no-audit 不能同时用"
[[ "$ACTION" == rollback && $DRY_RUN -eq 1 ]] && die "rollback 不支持 --dry-run；备份内容见 $BACKUP_ROOT/latest/state"

[[ $EUID -eq 0 ]] || die "请用 root 运行"
command -v systemctl >/dev/null && [[ -d /run/systemd/system ]] || die "只支持 systemd 系统"

############ 依赖 ############
install_pkgs() {
    if command -v apt-get >/dev/null; then
        apt-get update -qq >/dev/null 2>&1; DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$@" >/dev/null 2>&1
    elif command -v dnf >/dev/null; then dnf install -y -q "$@" >/dev/null 2>&1
    elif command -v yum >/dev/null; then
        [[ " $* " == *" jq "* ]] && yum install -y -q epel-release >/dev/null 2>&1
        yum install -y -q "$@" >/dev/null 2>&1
    elif command -v pacman >/dev/null; then pacman -Sy --noconfirm --needed "$@" >/dev/null 2>&1
    elif command -v zypper >/dev/null; then zypper -nq install "$@" >/dev/null 2>&1
    else return 1; fi
}
ensure_deps() {
    local missing=() c
    for c in curl unzip jq; do command -v "$c" >/dev/null || missing+=("$c"); done
    command -v sha256sum >/dev/null || missing+=(coreutils)
    if [[ ${#missing[@]} -gt 0 ]]; then
        info "安装依赖: ${missing[*]}"
        install_pkgs "${missing[@]}" ca-certificates || true
        for c in curl unzip jq sha256sum; do command -v "$c" >/dev/null || die "缺少 $c，请手动安装后重试"; done
    fi
}

############ 回滚 ############

do_rollback() {
    local dir="${1:-}"
    [[ -n "$dir" ]] || dir="$(readlink -f "$BACKUP_ROOT/latest" 2>/dev/null || true)"
    [[ -n "$dir" && -f "$dir/state" ]] || die "找不到备份（$BACKUP_ROOT/latest），无法回滚"
    info "回滚到备份 $dir"
    systemctl stop v2node >/dev/null 2>&1 || true
    # shellcheck disable=SC1091
    local HAD_BIN=0 HAD_CONF=0 HAD_UNIT=0 V2NODE_ENABLED=0 V2NODE_ACTIVE=0 ACTIVE_OLD="" ENABLED_OLD=""
    source "$dir/state"
    if [[ $HAD_BIN -eq 1 ]]; then rm -rf "$BIN_DIR"; tar -xzf "$dir/bin.tgz" -C /; fi
    if [[ $HAD_CONF -eq 1 ]]; then rm -rf "$CONF_DIR"; tar -xzf "$dir/conf.tgz" -C /; fi
    if [[ $HAD_UNIT -eq 1 ]]; then cp -f "$dir/v2node.service" "$UNIT_FILE"; else rm -f "$UNIT_FILE"; fi
    systemctl daemon-reload
    if [[ $V2NODE_ENABLED -eq 1 ]]; then systemctl enable v2node >/dev/null 2>&1; else systemctl disable v2node >/dev/null 2>&1 || true; fi
    local s
    for s in $ENABLED_OLD; do systemctl enable "$s" >/dev/null 2>&1 || true; done
    for s in $ACTIVE_OLD; do systemctl start "$s" && info "已重新启动 $s" || warn "$s 启动失败"; done
    if [[ $V2NODE_ACTIVE -eq 1 ]]; then systemctl start v2node && info "已用旧版本重新启动 v2node" || warn "旧版 v2node 启动失败"; fi
    info "回滚完成"
}

if [[ "$ACTION" == rollback ]]; then do_rollback; exit 0; fi

############ 下载 ############
ensure_deps

case "$(uname -m)" in
    x86_64|amd64) ASSET="v2node-linux-64.zip" ;;
    aarch64|arm64) ASSET="v2node-linux-arm64-v8a.zip" ;;
    *) die "不支持的架构: $(uname -m)（只发布了 amd64 / arm64）" ;;
esac

# 本机公网 IP 所在国家（两位代码），查不到输出空
detect_country() {
    local c
    c="$(curl -fsS --connect-timeout 4 --max-time 6 https://www.cloudflare.com/cdn-cgi/trace 2>/dev/null | sed -n 's/^loc=//p')"
    [[ "$c" =~ ^[A-Z]{2}$ ]] || c="$(curl -fsS --connect-timeout 4 --max-time 6 https://ipinfo.io/country 2>/dev/null | tr -d '[:space:]')"
    [[ "$c" =~ ^[A-Z]{2}$ ]] && echo "$c"
    return 0
}
DEFAULT_GH_PROXY="https://gh-proxy.com/"
BACKUP_GH_PROXY="https://ghproxy.net/"
FALLBACK_PROXY=""   # 查不到国家时，直连失败改走的加速前缀
PROXY_AUTO=0
case "$GH_PROXY" in
    none|off|direct) GH_PROXY="" ;;
    "")
        COUNTRY="$(detect_country)"
        case "$COUNTRY" in
            CN) GH_PROXY="$DEFAULT_GH_PROXY"; PROXY_AUTO=1; info "检测到国内 IP，GitHub 下载自动走 $GH_PROXY" ;;
            "") FALLBACK_PROXY="$DEFAULT_GH_PROXY" ;;
        esac ;;
    http://*|https://*) [[ "$GH_PROXY" == */ ]] || GH_PROXY="$GH_PROXY/" ;;
    *) die "--gh-proxy 要以 http:// 或 https:// 开头，或者用 none" ;;
esac

# gh_get URL 输出文件 [curl 参数…]：按线路依次尝试。国内镜像优先再直连，国外只直连，查不到国家先直连再镜像
gh_get() {
    local url="$1" out="$2" p; shift 2
    local routes=("$GH_PROXY")
    [[ $PROXY_AUTO -eq 1 ]] && routes+=("$BACKUP_GH_PROXY" "")
    [[ -n "$FALLBACK_PROXY" ]] && routes+=("$FALLBACK_PROXY" "$BACKUP_GH_PROXY")
    for p in "${routes[@]}"; do
        curl -fL --connect-timeout 15 --speed-limit 1024 --speed-time 30 "$@" -o "$out" "$p$url" && { USED_PROXY="$p"; return 0; }
        warn "下载失败: $p$url"
    done
    return 1
}

PANEL_TAG=""   # 面板能提供的版本
if [[ -n "$PKG_BASE" ]]; then
    PANEL_TAG="$(curl -fsSL --retry 2 --connect-timeout 10 --max-time 30 "$PKG_BASE/latest" 2>/dev/null | tr -d '[:space:]')"
    [[ "$PANEL_TAG" =~ ^v[0-9A-Za-z._-]+$ ]] || { warn "面板没有返回可用版本，改用 GitHub"; PANEL_TAG=""; }
    [[ -n "$VERSION" ]] || VERSION="$PANEL_TAG"
fi
if [[ -z "$VERSION" ]]; then
    VERSION="$(curl -fsSL --retry 2 --connect-timeout 15 --max-time 60 "https://api.github.com/repos/${REPO}/releases/latest" | jq -r '.tag_name // empty' 2>/dev/null)"
    if [[ -z "$VERSION" ]]; then
        # API 限流时退回到跟随 releases/latest 跳转
        VERSION="$(curl -fsSIL -o /dev/null --connect-timeout 15 --max-time 60 -w '%{url_effective}' "${GH_PROXY:-$FALLBACK_PROXY}https://github.com/${REPO}/releases/latest" | sed -n 's#.*/tag/##p')"
    fi
    [[ -n "$VERSION" ]] || die "获取最新版本失败，请用 --version 指定"
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
DIRECT="https://github.com/${REPO}/releases/download/${VERSION}"
USED_PROXY=""
info "下载 ${REPO} ${VERSION} (${ASSET})"
PKG_FROM_PANEL=0
if [[ -n "$PANEL_TAG" && "$PANEL_TAG" == "$VERSION" ]]; then
    # 面板第一次提供新版本时要先从 GitHub 取，期间返回 503，--retry 会等它
    if curl -fL --retry 8 --retry-delay 5 --connect-timeout 15 --speed-limit 1024 --speed-time 60 -# -o "$TMP/$ASSET" "$PKG_BASE/$VERSION/$ASSET"; then
        PKG_FROM_PANEL=1; info "程序包由面板提供"
    else
        warn "从面板下载失败，改用 GitHub"
    fi
fi
[[ $PKG_FROM_PANEL -eq 1 ]] || gh_get "$DIRECT/$ASSET" "$TMP/$ASSET" --retry 2 -# || die "下载失败: $DIRECT/$ASSET"

# 校验文件直连 GitHub 获取，加速前缀只用来下载大文件，防止加速站同时篡改包和校验值
fetch_sum() {
    local base="$1"
    if curl -fsSL --retry 1 --connect-timeout 10 --max-time 30 -o "$TMP/SHA256SUMS" "$base/SHA256SUMS" 2>/dev/null; then
        awk -v f="$ASSET" '$2==f || $2=="*"f {print $1}' "$TMP/SHA256SUMS"
    elif curl -fsSL --retry 1 --connect-timeout 10 --max-time 30 -o "$TMP/dgst" "$base/$ASSET.dgst" 2>/dev/null; then
        grep -iE '^SHA(2-)?256' "$TMP/dgst" | head -1 | awk '{print $NF}'
    fi
}
# github.com 连不上时，用 GitHub API 给出的文件摘要（国内通常能直连 api.github.com，同样不经过加速站）
api_sum() {
    curl -fsSL --retry 2 --connect-timeout 10 --max-time 30 "https://api.github.com/repos/${REPO}/releases/tags/${VERSION}" 2>/dev/null \
        | jq -r --arg n "$ASSET" '.assets[]? | select(.name == $n) | .digest // empty' 2>/dev/null \
        | sed -n 's/^sha256:\([0-9a-f]\{64\}\)$/\1/p'
}
expected="$(fetch_sum "$DIRECT")"
[[ -n "$expected" ]] || expected="$(api_sum)"
if [[ -z "$expected" && $PKG_FROM_PANEL -eq 1 ]]; then
    info "连不上 GitHub，使用面板提供的校验值"
    expected="$(fetch_sum "$PKG_BASE/$VERSION")"
fi
if [[ -z "$expected" && -n "$USED_PROXY" ]]; then
    [[ $TRUST_PROXY -eq 1 ]] || die "从 GitHub 和 api.github.com 都拿不到校验值。稍后重试，或确认加速站可信后加 --trust-proxy"
    warn "校验文件改从加速前缀获取（--trust-proxy）"
    expected="$(fetch_sum "$USED_PROXY$DIRECT")"
fi
[[ -n "$expected" ]] || die "拿不到 Release 校验文件（SHA256SUMS / .dgst），拒绝安装"
actual="$(sha256sum "$TMP/$ASSET" | awk '{print $1}')"
[[ "$expected" == "$actual" ]] || die "SHA256 校验失败: 期望 $expected，实际 $actual"
info "SHA256 校验通过"

mkdir -p "$TMP/pkg"
unzip -oq "$TMP/$ASSET" -d "$TMP/pkg" || die "解压失败"
chmod +x "$TMP/pkg/v2node"
"$TMP/pkg/v2node" version >"$TMP/ver.txt" 2>&1 || die "新二进制无法在本机运行: $(head -3 "$TMP/ver.txt")"
NEW_VER_OUT="$(grep -v '^[[:space:]]*$' "$TMP/ver.txt" | head -3 | tr '\n' ' ')"
info "新版本: $NEW_VER_OUT"

############ 配置 ############
detect_running() {
    RUNNING=""
    local s
    for s in "${OLD_SERVICES[@]}" v2node; do
        systemctl is-active --quiet "$s" 2>/dev/null && RUNNING+="$s "
    done
}
detect_running
[[ -n "$RUNNING" ]] && info "当前在运行: $RUNNING"

import_nodes() {
    # 把 [{ApiHost,NodeID,ApiKey,Timeout}] 写到 $1，来源写到 $1.src
    local out="$1" y
    echo "[]" > "$out"
    if [[ -f /etc/V2bX/config.json ]] && jq -c '[.Nodes[]? | select(.ApiHost and .NodeID and .ApiKey)
                | {ApiHost: (.ApiHost|rtrimstr("/")), NodeID: (.NodeID|tonumber), ApiKey, Timeout: 15}]
               | unique_by([.ApiHost,.NodeID])' /etc/V2bX/config.json > "$out" 2>/dev/null \
       && [[ "$(jq length "$out")" -gt 0 ]]; then
        echo /etc/V2bX/config.json > "$out.src"; return
    fi
    for y in /etc/V2bX/config.yml /etc/XrayR/config.yml; do
        [[ -f "$y" ]] || continue
        awk -v q="'" '
            function val(s) { sub(/^[^:]*:[ \t]*/, "", s); sub(/[ \t]+#.*$/, "", s); sub(/[ \t\r]+$/, "", s)
                              if (substr(s,1,1) == "\"" || substr(s,1,1) == q) s = substr(s, 2, length(s) - 2); return s }
            /^[ \t]*#/ { next }
            /^[ \t]*ApiHost:/ { h = val($0) }
            /^[ \t]*ApiKey:/  { k = val($0) }
            /^[ \t]*NodeID:/  { n = val($0) }
            h != "" && k != "" && n ~ /^[0-9]+$/ { printf "%s\t%s\t%s\n", h, n, k; n = "" }
        ' "$y" | jq -R -s -c 'split("\n") | map(select(length>0) | split("\t")
                | {ApiHost: (.[0]|rtrimstr("/")), NodeID: (.[1]|tonumber), ApiKey: .[2], Timeout: 15})
                | unique_by([.ApiHost,.NodeID])' > "$out" \
            && [[ "$(jq length "$out")" -gt 0 ]] && { echo "$y" > "$out.src"; return; }
    done
    echo "[]" > "$out"
}

BASE_CONF='{"Log":{"Level":"warning","Output":"","Access":"none"},"Nodes":[]}'
NEW_CONF="$TMP/config.json"
if [[ -n "$API_HOST" ]]; then
    nodes="$(jq -cn --arg h "$API_HOST" --arg k "$API_KEY" --arg ids "$NODE_IDS" \
        '[$ids | split(",")[] | {ApiHost: $h, NodeID: tonumber, ApiKey: $k, Timeout: 15}]')"
    if [[ -f "$CONF_FILE" ]] && jq -e . "$CONF_FILE" >/dev/null 2>&1; then base="$(cat "$CONF_FILE")"; else base="$BASE_CONF"; fi
    jq --argjson n "$nodes" '.Nodes = $n' <<<"$base" > "$NEW_CONF"
    CONF_SRC="命令行参数"
elif [[ -f "$CONF_FILE" ]]; then
    jq -e . "$CONF_FILE" >/dev/null 2>&1 || die "$CONF_FILE 不是合法 JSON，请先修复或用 --api-host 等参数重新生成"
    cp "$CONF_FILE" "$NEW_CONF"
    CONF_SRC="沿用现有 $CONF_FILE"
else
    [[ "$ACTION" == upgrade ]] && die "本机没装过 v2node（无 $CONF_FILE），请用 install 并给出面板参数"
    import_nodes "$TMP/imported.json"
    [[ "$(jq length "$TMP/imported.json")" -gt 0 ]] || die "没有面板参数，也没找到可导入的 V2bX/XrayR 配置。请加 --api-host --api-key --node-id"
    jq --slurpfile n "$TMP/imported.json" '.Nodes = $n[0]' <<<"$BASE_CONF" > "$NEW_CONF"
    CONF_SRC="从 $(cat "$TMP/imported.json.src") 导入"
fi

if [[ -n "$AUDIT_TOKEN" ]]; then
    # 换 Token 时不改已有的上报地址，除非显式给了 --audit-endpoint
    [[ -n "$AUDIT_ENDPOINT" ]] || AUDIT_ENDPOINT="$(jq -r '.Audit.Endpoint // empty' "$NEW_CONF")"
    AUDIT_ENDPOINT="${AUDIT_ENDPOINT:-$DEFAULT_AUDIT_ENDPOINT}"
    jq --arg e "$AUDIT_ENDPOINT" --arg t "$AUDIT_TOKEN" \
        '.Audit = ((.Audit // {Interval: 60, MaxDestsPerUser: 50}) + {Enable: true, Endpoint: $e, Token: $t})' \
        "$NEW_CONF" > "$NEW_CONF.tmp" && mv "$NEW_CONF.tmp" "$NEW_CONF"
elif [[ $NO_AUDIT -eq 1 ]]; then
    jq 'del(.Audit)' "$NEW_CONF" > "$NEW_CONF.tmp" && mv "$NEW_CONF.tmp" "$NEW_CONF"
fi
jq -e '(.Nodes | type == "array" and length > 0) and all(.Nodes[]; .ApiHost and .NodeID and .ApiKey)' \
    "$NEW_CONF" >/dev/null || die "生成的配置没有有效的 Nodes"

info "配置来源: $CONF_SRC"
jq '(.Nodes[]?.ApiKey) |= "***" | if .Audit.Token then .Audit.Token = "***" else . end' "$NEW_CONF"

if jq -e '.Audit.Enable == true' "$NEW_CONF" >/dev/null; then
    ep="$(jq -r '.Audit.Endpoint' "$NEW_CONF")"; tk="$(jq -r '.Audit.Token' "$NEW_CONF")"
    # Token 走文件传给 curl，不出现在进程参数里
    ( umask 077; printf 'Authorization: Bearer %s\n' "$tk" > "$TMP/auth.hdr" )
    code="$(curl -s -o /dev/null -m 10 -w '%{http_code}' -X POST -H @"$TMP/auth.hdr" \
        -H 'Content-Type: application/json' -d '{"node_id":0,"users":[]}' "$ep" || true)"
    case "$code" in
        401|403) warn "Audit Token 被拒绝（HTTP $code），节点照常运行但不会上报，请检查 Token" ;;
        000|"") warn "Audit 上报地址连不上（$ep），节点照常运行但不会上报" ;;
        5??|404) warn "Audit 上报地址返回 HTTP $code（$ep），节点照常运行但可能不会上报" ;;
        *) info "Audit 上报地址可达，Token 有效（HTTP $code）" ;;
    esac
fi

if [[ $DRY_RUN -eq 1 ]]; then info "--dry-run：到此为止，未改动机器"; exit 0; fi

############ 备份 ############
TS="$(date +%Y%m%d-%H%M%S)"
BK="$BACKUP_ROOT/$TS"
mkdir -p "$BK" || die "无法创建备份目录 $BK，未改动任何东西"
HAD_BIN=0; HAD_CONF=0; HAD_UNIT=0
bkfail() { rm -rf "$BK"; die "备份失败（$1），未改动任何东西。检查 /root 所在磁盘空间后重试"; }
if [[ -d "$BIN_DIR" ]];  then tar -czf "$BK/bin.tgz" -C / "${BIN_DIR#/}" || bkfail bin.tgz; HAD_BIN=1; fi
if [[ -d "$CONF_DIR" ]]; then tar -czf "$BK/conf.tgz" -C / "${CONF_DIR#/}" || bkfail conf.tgz; HAD_CONF=1; fi
if [[ -f "$UNIT_FILE" ]]; then cp "$UNIT_FILE" "$BK/v2node.service" || bkfail v2node.service; HAD_UNIT=1; fi
ENABLED_OLD=""; ACTIVE_OLD=""
# upgrade 只动 v2node；install 才接管本机的 V2bX / XrayR
[[ "$ACTION" == upgrade ]] || for s in "${OLD_SERVICES[@]}"; do
    systemctl is-enabled --quiet "$s" 2>/dev/null && ENABLED_OLD+="$s "
    systemctl is-active --quiet "$s" 2>/dev/null && ACTIVE_OLD+="$s "
done
V2NODE_ENABLED=0; V2NODE_ACTIVE=0
systemctl is-enabled --quiet v2node 2>/dev/null && V2NODE_ENABLED=1
systemctl is-active --quiet v2node 2>/dev/null && V2NODE_ACTIVE=1
cat > "$BK/state.tmp" <<EOF || bkfail state
HAD_BIN=$HAD_BIN
HAD_CONF=$HAD_CONF
HAD_UNIT=$HAD_UNIT
V2NODE_ENABLED=$V2NODE_ENABLED
V2NODE_ACTIVE=$V2NODE_ACTIVE
ENABLED_OLD="$ENABLED_OLD"
ACTIVE_OLD="$ACTIVE_OLD"
EOF
mv -f "$BK/state.tmp" "$BK/state" || bkfail state
ln -sfn "$BK" "$BACKUP_ROOT/latest" || bkfail latest
info "已备份到 $BK"

############ 安装（旧服务仍在跑） ############
mkdir -p "$BIN_DIR" "$CONF_DIR"
install -m 755 "$TMP/pkg/v2node" "$BIN_DIR/v2node.new"
for f in geoip.dat geosite.dat; do [[ -f "$TMP/pkg/$f" ]] && install -m 644 "$TMP/pkg/$f" "$CONF_DIR/$f"; done
cat > "$TMP/v2node.service" <<'EOF'
[Unit]
Description=v2node Service
After=network.target nss-lookup.target
Wants=network.target

[Service]
User=root
Group=root
Type=simple
LimitAS=infinity
LimitRSS=infinity
LimitCORE=infinity
LimitNOFILE=999999
WorkingDirectory=/usr/local/v2node/
ExecStart=/usr/local/v2node/v2node server
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
EOF
if ! cmp -s "$TMP/v2node.service" "$UNIT_FILE"; then
    install -m 644 "$TMP/v2node.service" "$UNIT_FILE"
    systemctl daemon-reload
fi
CONF_CHANGED=0
cmp -s "$NEW_CONF" "$CONF_FILE" || CONF_CHANGED=1

############ 切换（断流从这里开始） ############
info "切换中…"
T0=$(date +%s%N)
for s in $ACTIVE_OLD; do systemctl stop "$s"; done
mv -f "$BIN_DIR/v2node.new" "$BIN_DIR/v2node"
[[ $CONF_CHANGED -eq 1 ]] && install -m 600 "$NEW_CONF" "$CONF_FILE"
systemctl enable v2node >/dev/null 2>&1
systemctl restart v2node
T1=$(date +%s%N)
info "已启动 v2node，切换用时 $(( (T1 - T0) / 1000000 )) ms"

############ 健康检查 ############
# 等新进程打印就绪标记（所有节点从面板拉到配置并启动），进程退出或超时都算失败。
# 不带就绪标记的旧版本（如 v0.4.2）只能看进程是否稳定运行 15 秒。
healthy=0
SINCE="@$((T0 / 1000000000))"
if ! grep -aq 'v2node: all nodes started' "$BIN_DIR/v2node"; then
    warn "这个版本不会报告就绪状态，只检查进程能否稳定运行 15 秒"
    healthy=1
    for _ in $(seq 1 15); do sleep 1; systemctl is-active --quiet v2node || { healthy=0; break; }; done
    restarts="$(systemctl show -p NRestarts --value v2node 2>/dev/null || true)"
    [[ "${restarts:-0}" =~ ^[0-9]+$ && "${restarts:-0}" -gt 0 ]] && healthy=0
    READY_TIMEOUT=0
else
    info "等待节点启动（最多 ${READY_TIMEOUT} 秒）…"
fi
for _ in $(seq 1 "$READY_TIMEOUT"); do
    sleep 1
    systemctl is-active --quiet v2node || break
    if grep -q 'v2node: all nodes started' < <(journalctl -u v2node --since "$SINCE" -o cat --no-pager 2>/dev/null); then
        healthy=1; break
    fi
done
if [[ $healthy -eq 1 ]]; then
    # 就绪后再观察 3 秒，确认没有立即崩溃
    sleep 3
    systemctl is-active --quiet v2node || healthy=0
fi

if [[ $healthy -eq 0 ]]; then
    echo -e "${red}v2node 没有正常启动，最近日志:${plain}"
    journalctl -u v2node -n 40 --no-pager 2>/dev/null || true
    if [[ $AUTO_ROLLBACK -eq 1 ]]; then do_rollback "$BK"; die "部署失败，已自动回滚"; fi
    die "部署失败（--no-rollback，未回滚；手动回滚: deploy.sh rollback）"
fi

info "v2node 已正常启动"
errs="$(journalctl -u v2node --since "$SINCE" --no-pager 2>/dev/null | grep -iE 'error|fail|panic' | tail -5)"
[[ -n "$errs" ]] && warn "v2node 在跑，但日志里有报错（面板参数或节点配置可能不对）:\n$errs"

for s in $ENABLED_OLD; do systemctl disable "$s" >/dev/null 2>&1 && info "已停用旧后端 $s（未删除，可回滚）"; done

# 管理脚本（v2node update / log / restart …），指向 fork
gh_get "${RAW_BASE}/script/v2node.sh" "$TMP/v2node.sh" -sS --retry 1 \
    && install -m 755 "$TMP/v2node.sh" /usr/bin/v2node || warn "管理脚本下载失败（不影响运行）"

echo
info "完成: ${REPO} ${VERSION} 正在运行"
echo "  查看日志: journalctl -u v2node -f    状态: systemctl status v2node"
echo "  一键升级: v2node update"
echo "  回滚:     bash <(curl -fsSL ${USED_PROXY}${RAW_BASE}/script/deploy.sh) rollback   （备份在 $BK）"
