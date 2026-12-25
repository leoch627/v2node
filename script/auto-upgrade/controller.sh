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
LATEST="${LATEST:-https://github.com/leoch627/v2node/releases/latest}"
SSH="${SSH:-ssh}"
CANARY_WAIT="${CANARY_WAIT:-600}"; NODE_WAIT="${NODE_WAIT:-60}"; RETRY_WAIT="${RETRY_WAIT:-20}"

mkdir -p "$STATE"
exec 9>"$STATE/lock"; flock -n 9 || { echo "上一次还没跑完"; exit 0; }
log() { echo "$(date '+%F %T') $*"; }
notify() { log "$1"; [[ -x "$CONF/notify" ]] && { printf '%s\n' "$1" | "$CONF/notify" || log "通知发送失败"; }; }
node() { # node <主机> <端口> <命令...>
    local h="$1" p="$2"; shift 2
    timeout 900 "$SSH" -n -i "$CONF/id_ed25519" -p "$p" -o BatchMode=yes -o IdentitiesOnly=yes \
        -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$CONF/known_hosts" \
        -o ConnectTimeout=15 -o ServerAliveInterval=15 "root@$h" "$*"
}
lost() { [[ $1 -eq 255 || $1 -eq 124 ]]; } # ssh 断线或超时，不代表新版本有问题
# 只读命令断线时重试
query() {
    local rc i
    for i in 1 2 3; do
        node "$@"; rc=$?
        lost $rc || return $rc
        [[ $i -eq 3 ]] || sleep "$RETRY_WAIT"
    done
    return $rc
}
field() { sed -n "s/.*\b$1=\([^ ]*\).*/\1/p" <<<"$2"; }

# API 匿名额度按出口 IP 算（60 次/小时），共享 IP 的控制机会碰上 403，取不到时改看 releases/latest 跳转到哪个版本
target="$(curl -fsSL --retry 3 --connect-timeout 15 --max-time 60 "$API" | grep -m1 '"tag_name"' | sed 's/.*: *"\([^"]*\)".*/\1/')"
[[ -n "$target" ]] || target="$(curl -fsSIL -o /dev/null --retry 3 --connect-timeout 15 --max-time 60 -w '%{url_effective}' "$LATEST" | sed -n 's#.*/tag/##p')"
[[ "$target" =~ ^v[0-9]+\.[0-9]+\.[0-9]+-audit\.[0-9]+$ ]] || { notify "v2node 自动升级：查不到最新版本，今晚没有升级。"; exit 1; }
if grep -qxF "$target" "$STATE/bad" 2>/dev/null; then log "$target 之前升级失败过，等下一个版本"; exit 0; fi

done_nodes=(); down=(); canary=1
while read -r name host port _ || [[ -n "${name:-}" ]]; do
    [[ -z "${name:-}" || "$name" == \#* ]] && continue
    port="${port:-22}"
    if ! before="$(query "$host" "$port" status)"; then log "$name 连不上"; down+=("$name"); continue; fi
    old="$(field version "$before")"
    [[ "$old" == "$target" ]] && continue
    since="$(field now "$before")" # 用节点自己的时钟
    log "$name: $old -> $target"
    err=""; net=0; rolled=1 # net=1：网络问题，不算版本有问题，明晚重试
    out="$(node "$host" "$port" upgrade "$target" 2>&1)"; rc=$?
    if [[ $rc -ne 0 ]]; then
        # 断线时节点上的升级会继续跑完，等它结束再看结果
        now=""
        for _ in $(seq 1 30); do
            now="$(query "$host" "$port" status)"
            [[ -n "$now" && "$(field busy "$now")" != 1 ]] && break
            sleep "$RETRY_WAIT"
        done
        if lost $rc && [[ "$(field version "$now")" == "$target" ]]; then
            log "$name: 升级时断线，但已装好"
        else
            err="升级失败：${out##*$'\n'}"
            lost $rc && err="升级时连接中断"
            if lost $rc || [[ "$out" == *下载* || "$out" == *校验* || "$out" == *获取最新版本* ]]; then net=1; fi
            # deploy.sh 启动失败会自己回滚；这里只看服务是否已恢复旧版
            [[ "$(field active "$now")" == active && "$(field version "$now")" == "$old" ]] || rolled=0
        fi
    fi
    if [[ -z "$err" ]]; then
        wait=$NODE_WAIT; [[ $canary -eq 1 ]] && wait=$CANARY_WAIT
        sleep "$wait"
        after="$(query "$host" "$port" check "$since" 2>&1)"; rc=$?
        if lost $rc; then
            # 连不上就没法判断好坏，也没法回滚；停下，明晚接着升其余的
            notify "v2node 自动升级到 $target 中途停止：$name 已装上新版，但之后连不上，无法检查，请看一下这台。
已升级成功：${done_nodes[*]:-无}。其余节点没有动，明晚会再试。"
            exit 1
        elif [[ $rc -ne 0 ]]; then err="升级后检查不通过：${after##*$'\n'}"
        elif [[ "$(field version "$after")" != "$target" ]]; then err="升级后版本不对"
        elif [[ "$(field ports "$after")" -lt "$(field ports "$before")" ]]; then err="升级后监听端口变少"
        fi
        if [[ -n "$err" ]]; then node "$host" "$port" rollback >/dev/null 2>&1 || rolled=0; fi
    fi
    if [[ -n "$err" ]]; then
        retry="明晚会再试"
        [[ $net -eq 1 ]] || { echo "$target" >> "$STATE/bad"; retry="这个版本不会再重试"; }
        r="已回滚到 $old"; [[ $net -eq 1 ]] && r="这台仍在旧版 $old 上正常运行"
        [[ $rolled -eq 1 ]] || r="没有恢复到旧版，请尽快检查这台"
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
