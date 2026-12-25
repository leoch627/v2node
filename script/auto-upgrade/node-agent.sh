#!/usr/bin/env bash
# 节点端：/usr/local/sbin/v2node-agent，由 authorized_keys 的 command= 强制执行。
# 控制机的钥匙只能做这四件事，拿不到 shell：
#   status | upgrade <版本> | check <unix 秒> | rollback
set -uo pipefail
REPO="leoch627/v2node"
read -r action arg extra <<<"${SSH_ORIGINAL_COMMAND:-$*}"
[[ -z "${extra:-}" ]] || { echo "bad command" >&2; exit 2; }

cur_version() { /usr/local/v2node/v2node version 2>/dev/null | awk '$1=="v2node"{print $2; exit}'; }
# 只数 TCP：UDP 列表里混有出站临时端口，数量会变
listen_ports() { ss -Hlntp 2>/dev/null | grep '"v2node"' | awk '{print $4}' | sort -u | wc -l; }

# 下载 deploy.sh 到 $2：raw 连不上（如国内机器）时走 api.github.com。
# 这里不走第三方加速站：脚本会以 root 无人值守执行，加速站改了内容没人能发现
fetch_deploy() {
    curl -fsSL --retry 2 --connect-timeout 15 --max-time 60 -o "$2" \
        "https://raw.githubusercontent.com/$REPO/$1/script/deploy.sh" 2>/dev/null ||
    curl -fsSL --retry 2 --connect-timeout 15 --max-time 60 -o "$2" -H 'Accept: application/vnd.github.raw+json' \
        "https://api.github.com/repos/$REPO/contents/script/deploy.sh?ref=$1"
}
SAVED=/usr/local/lib/v2node-deploy.sh # 最近一次升级用的脚本，回滚时不依赖网络

# 升级和回滚互斥；控制机断线后靠 status 的 busy 判断节点上是否还在升级
exec 8>/run/v2node-agent.lock
case "${action:-}" in
status)
    busy=0; flock -n 8 || busy=1
    echo "version=$(cur_version) active=$(systemctl is-active v2node) ports=$(listen_ports) now=$(date +%s) busy=$busy"
    ;;
upgrade)
    [[ "$arg" =~ ^v[0-9]+\.[0-9]+\.[0-9]+-audit\.[0-9]+$ ]] || { echo "bad version" >&2; exit 2; }
    flock -w 5 8 || { echo "正在升级" >&2; exit 1; }
    tmp="$(mktemp)"; trap 'rm -f "$tmp"' EXIT
    fetch_deploy "$arg" "$tmp" || { echo "下载 deploy.sh 失败" >&2; exit 1; }
    install -m 700 "$tmp" "$SAVED"
    # 输出含节点 ID 和面板地址，只留在本机
    ( umask 077; bash "$tmp" upgrade --version "$arg" >/var/log/v2node-upgrade.log 2>&1 8>&- )
    rc=$?
    [[ $rc -eq 0 ]] || { grep -a '\[错误\]' /var/log/v2node-upgrade.log | tail -1; exit "$rc"; }
    ;;
check)
    [[ "$arg" =~ ^[0-9]+$ ]] || { echo "bad time" >&2; exit 2; }
    systemctl is-active --quiet v2node || { echo "服务没在运行"; exit 1; }
    log="$(journalctl -u v2node --since "@$arg" -o cat --no-pager 2>/dev/null)"
    # 就绪标记每次启动打印一次：0 次是没起来，多于 1 次是启动后又重启过
    starts="$(grep -c 'v2node: all nodes started' <<<"$log")"
    [[ "$starts" -eq 1 ]] || { echo "升级后启动了 $starts 次（应为 1 次）"; exit 1; }
    grep -qE '^panic:|^fatal error:' <<<"$log" && { echo "日志里有崩溃"; exit 1; }
    grep -q 'Failed to build outbound' <<<"$log" && { echo "有自定义出站在新内核里加载失败"; exit 1; }
    echo "version=$(cur_version) active=active ports=$(listen_ports)"
    ;;
rollback)
    flock -w 300 8 || { echo "正在升级" >&2; exit 1; }
    if [[ ! -f "$SAVED" ]]; then fetch_deploy main "$SAVED" || { rm -f "$SAVED"; echo "下载 deploy.sh 失败" >&2; exit 1; }; fi
    bash "$SAVED" rollback >>/var/log/v2node-upgrade.log 2>&1 8>&- || { echo "回滚失败" >&2; exit 1; }
    systemctl is-active --quiet v2node || { echo "回滚后服务没在运行"; exit 1; }
    echo "version=$(cur_version)"
    ;;
*) echo "bad command" >&2; exit 2 ;;
esac
