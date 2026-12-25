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

case "${action:-}" in
status)
    echo "version=$(cur_version) active=$(systemctl is-active v2node) ports=$(listen_ports) now=$(date +%s)"
    ;;
upgrade)
    [[ "$arg" =~ ^v[0-9]+\.[0-9]+\.[0-9]+-audit\.[0-9]+$ ]] || { echo "bad version" >&2; exit 2; }
    tmp="$(mktemp)"; trap 'rm -f "$tmp"' EXIT
    curl -fsSL --retry 3 --connect-timeout 15 -o "$tmp" \
        "https://raw.githubusercontent.com/$REPO/$arg/script/deploy.sh" || { echo "下载 deploy.sh 失败" >&2; exit 1; }
    # 输出含节点 ID 和面板地址，只留在本机
    ( umask 077; bash "$tmp" upgrade --version "$arg" >/var/log/v2node-upgrade.log 2>&1 )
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
    tmp="$(mktemp)"; trap 'rm -f "$tmp"' EXIT
    curl -fsSL --retry 3 --connect-timeout 15 -o "$tmp" \
        "https://raw.githubusercontent.com/$REPO/main/script/deploy.sh" || { echo "下载 deploy.sh 失败" >&2; exit 1; }
    bash "$tmp" rollback >>/var/log/v2node-upgrade.log 2>&1 || { echo "回滚失败" >&2; exit 1; }
    systemctl is-active --quiet v2node || { echo "回滚后服务没在运行"; exit 1; }
    echo "version=$(cur_version)"
    ;;
*) echo "bad command" >&2; exit 2 ;;
esac
