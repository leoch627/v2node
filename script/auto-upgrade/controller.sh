#!/usr/bin/env bash
# 控制机端：每天凌晨 2:00（台北时间）把所有节点升级到 fork 的最新 Release。
# 先升一台试点并观察，正常再逐台升其余的；任何一台不正常就回滚那台、停止并通知。
# 没有新版本时什么都不做，也不通知。
#
# 配置 /etc/v2node-upgrade/：
#   nodes      每行 "名称 主机 [端口]"，第一台能连上的当试点
#   id_ed25519 专用钥匙（节点上用 command= 限制为 v2node-agent）
#   known_hosts 节点主机指纹（必须预先核对写好，不自动接受）
#   notify     可执行文件，从标准输入读通知内容（可选）
set -uo pipefail
CONF="${CONF:-/etc/v2node-upgrade}"
STATE="${STATE:-/var/lib/v2node-upgrade}"
API="${API:-https://api.github.com/repos/leoch627/v2node/releases/latest}"
SSH="${SSH:-ssh}"
CANARY_WAIT="${CANARY_WAIT:-600}"; NODE_WAIT="${NODE_WAIT:-60}"

mkdir -p "$STATE"
exec 9>"$STATE/lock"; flock -n 9 || { echo "上一次还没跑完"; exit 0; }
log() { echo "$(date '+%F %T') $*"; }
notify() { log "$1"; [[ -x "$CONF/notify" ]] && { printf '%s\n' "$1" | "$CONF/notify" || log "通知发送失败"; }; }
node() { # node <主机> <端口> <命令...>
    local h="$1" p="$2"; shift 2
    timeout 600 "$SSH" -n -i "$CONF/id_ed25519" -p "$p" -o BatchMode=yes -o IdentitiesOnly=yes \
        -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$CONF/known_hosts" \
        -o ConnectTimeout=15 -o ServerAliveInterval=15 "root@$h" "$*"
}
field() { sed -n "s/.*\b$1=\([^ ]*\).*/\1/p" <<<"$2"; }

target="$(curl -fsSL --retry 3 "$API" | grep -m1 '"tag_name"' | sed 's/.*: *"\([^"]*\)".*/\1/')"
[[ "$target" =~ ^v[0-9]+\.[0-9]+\.[0-9]+-audit\.[0-9]+$ ]] || { notify "v2node 自动升级：查不到最新版本，今晚没有升级。"; exit 1; }
if grep -qxF "$target" "$STATE/bad" 2>/dev/null; then log "$target 之前升级失败过，等下一个版本"; exit 0; fi

done_nodes=(); down=(); canary=1
while read -r name host port _; do
    [[ -z "${name:-}" || "$name" == \#* ]] && continue
    port="${port:-22}"
    if ! before="$(node "$host" "$port" status)"; then log "$name 连不上"; down+=("$name"); continue; fi
    old="$(field version "$before")"
    [[ "$old" == "$target" ]] && continue
    since="$(field now "$before")" # 用节点自己的时钟
    log "$name: $old -> $target"
    err=""; rolled=1
    if ! out="$(node "$host" "$port" upgrade "$target" 2>&1)"; then
        # deploy.sh 启动失败会自己回滚；这里只看服务是否已恢复旧版
        err="升级失败：${out##*$'\n'}"
        now="$(node "$host" "$port" status)"
        [[ "$(field active "$now")" == active && "$(field version "$now")" == "$old" ]] || rolled=0
    else
        wait=$NODE_WAIT; [[ $canary -eq 1 ]] && wait=$CANARY_WAIT
        sleep "$wait"
        if ! after="$(node "$host" "$port" check "$since" 2>&1)"; then err="升级后检查不通过：${after##*$'\n'}"
        elif [[ "$(field version "$after")" != "$target" ]]; then err="升级后版本不对"
        elif [[ "$(field ports "$after")" -lt "$(field ports "$before")" ]]; then err="升级后监听端口变少"
        fi
        if [[ -n "$err" ]]; then node "$host" "$port" rollback >/dev/null 2>&1 || rolled=0; fi
    fi
    if [[ -n "$err" ]]; then
        # 下载失败是网络问题，明晚重试；其他情况这个版本不再重试
        retry="明晚会再试"
        [[ "$err" == *下载* ]] || { echo "$target" >> "$STATE/bad"; retry="这个版本不会再重试"; }
        r="已回滚到 $old"; [[ $rolled -eq 1 ]] || r="回滚没有成功，请尽快检查这台"
        notify "v2node 自动升级到 $target 出错，已停止。
$name：$err。$r。
已升级成功：${done_nodes[*]:-无}。其余节点没有动，$retry。"
        exit 1
    fi
    done_nodes+=("$name"); canary=0
done < "$CONF/nodes"

msg=""
[[ ${#done_nodes[@]} -gt 0 ]] && msg="v2node 已自动升级到 $target：${done_nodes[*]}。"
# 连不上的节点只在名单变化时通知，不每晚重复
if [[ "${down[*]:-}" != "$(cat "$STATE/down" 2>/dev/null)" ]]; then
    echo "${down[*]:-}" > "$STATE/down"
    [[ ${#down[@]} -gt 0 ]] && msg+="${msg:+$'\n'}自动升级连不上这些节点：${down[*]}。"
fi
[[ -n "$msg" ]] && notify "$msg"
log "完成"
