# v2node
A v2board backend base on moddified xray-core.
一个基于修改版xray内核的V2board节点服务端。

**注意： 本项目需要搭配[修改版V2board](https://github.com/wyx2685/v2board)**

## 软件安装

### 一键部署（本 fork，带 Audit）

下载本仓库 Release 的 linux amd64/arm64 产物（SHA256 校验），写 systemd 服务并启动。
从 V2bX / XrayR / 上游 v2node 切换时旧后端只停用不删除，断流约 1~3 秒，启动失败自动回滚。

```bash
# 检测本机 IP：国内自动走 gh-proxy.com，国外直连（先执行这行，后面的命令共用 $P）
P=; curl -fsS -m 6 https://www.cloudflare.com/cdn-cgi/trace | grep -q '^loc=CN' && P=https://gh-proxy.com/

# 部署：多个节点 ID 用逗号分隔；不给面板参数时沿用 /etc/v2node/config.json，或从 V2bX/XrayR 配置导入
bash <(curl -fsSL ${P}https://raw.githubusercontent.com/leoch627/v2node/main/script/deploy.sh) \
  --api-host https://panel.example.com --api-key 通讯密钥 --node-id 12,13

# 一键升级：保留配置，只换二进制到最新 Release 并重启（已装好的机器也可以直接 `v2node update`）
bash <(curl -fsSL ${P}https://raw.githubusercontent.com/leoch627/v2node/main/script/deploy.sh) upgrade

# 回滚到最近一次部署/升级之前
bash <(curl -fsSL ${P}https://raw.githubusercontent.com/leoch627/v2node/main/script/deploy.sh) rollback
```

脚本自己也会检测：国内 IP 自动用 gh-proxy.com 下载程序包，SHA256 校验值只从 GitHub 或 api.github.com 获取，不经过加速站。
`--gh-proxy https://其他前缀/` 可换加速站，`--gh-proxy none` 关闭加速。

面板生成的命令默认由面板直接提供脚本和程序包（`--pkg-base`），节点不用连 GitHub；面板拿不到时才改用 GitHub。

面板（leoch627/v2board）的节点编辑框「一键安装指令」和「扩展功能 → v2node 一键部署」页面会直接生成这条命令。
Audit 在面板 扩展设置 → v2node 部署与审计 里开启后随节点配置下发，命令里不用带 `--audit-token`。

其他参数：`--version vX`、`--audit-token T`（本地开启 Audit，面板没下发时才生效）（指定版本）、`--audit-endpoint URL`、`--no-audit`、`--gh-proxy https://加速前缀/`、
`--dry-run`（只校验并打印配置）、`--no-rollback`。完整说明见 `deploy.sh --help`。备份在 `/root/v2node-backup/`。

发版：推 `v*` 标签，自建 runner 上的 `Build and Release` 会用 `script/build-release.sh` 构建并发布。
也可以本地 `script/build-release.sh v0.4.2-audit.1 dist` 后手动上传 `dist/*`。

### 回国流量走 WARP（默认开启）

`geosite:cn` 和 `geoip:cn` 的流量默认经 Cloudflare WARP 出去，国内网站看到的是 Cloudflare 的 IP。不需要面板路由规则，也不用装 WARP 客户端。

- 首次启动时自动注册，每台机器一个账号，保存在 `/etc/v2node/warp.json`（删掉后重启会重新注册，不要在多台机器之间复制）。
- 面板里的 `block` / `route` 规则优先；`default_out` 排在 WARP 之后。
- 每 30 秒探测一次。WARP 连不上时回国流量走原来的出口，恢复后自动切回。
- 节点出口在中国大陆，或缺少 geo 文件时，自动不启用。
- 只按域名和直接访问的 IP 匹配；不在 `geosite:cn` 里、但解析到国内 IP 的域名仍走原出口。

需要改默认行为时，在 `/etc/v2node/config.json` 顶层加：

```json
"Warp": { "Enable": true, "Fallback": "direct" }
```

| 字段 | 说明 | 默认 |
| --- | --- | --- |
| `Enable` | 设为 `false` 关闭 | `true` |
| `Fallback` | WARP 不可用时：`direct` 走原出口，`block` 拦截（不暴露节点 IP，但国内网站会打不开） | `direct` |

### 屏蔽 BT（默认开启）

所有入站默认拦截 BitTorrent，不需要面板路由规则，优先级高于面板规则和 WARP。能识别：BT 握手、uTP 建连、DHT、UDP tracker、HTTP tracker。

识别不了握手加密的 BT 和 HTTPS tracker，所以拦不全。

需要放行时，在 `/etc/v2node/config.json` 顶层加 `"BlockBT": false`。

### 上游一键安装（无 Audit）

```
wget -N https://raw.githubusercontent.com/wyx2685/v2node/master/script/install.sh && bash install.sh
```

## 构建
``` bash
GOEXPERIMENT=jsonv2 go build -v -o build_assets/v2node -trimpath -ldflags "-X 'github.com/wyx2685/v2node/cmd.version=$version' -s -w -buildid="
```

## 审计上报（可选）

### 由面板下发（推荐）

面板 扩展设置 → v2node 部署与审计 里把「Audit 上报」设为开启并填好地址和 Token，面板会在 `/api/v2/server/config`
里带上 `audit` 块，节点拉到新配置后自动重载生效：

```json
"audit": {"enable": true, "endpoint": "https://analyzer.example.com/api/ingest/node", "token": "共享密钥", "interval": 60, "max_dests_per_user": 50}
```

- 面板下发了 `audit`：以面板为准，面板给的字段覆盖本地 `Audit` 块的同名字段，没给的（`Timeout`、`MaxUsers` 等）沿用本地或默认值；
  `"enable": false`（面板选「强制关闭」）会关闭该节点的上报，即使本地开启。
- 面板没下发：沿用下面的本地配置，与旧版本行为一致。旧版本 v2node 会忽略面板的 `audit` 字段。

### 本地配置

在配置文件顶层加入 `Audit` 块后，每个节点会按周期把用户的流量、来源 IP、访问目标上报给分析端（如 v2board-analyzer），
并按返回结果对用户下发临时限速。不配置或 `Enable` 为 `false` 时该功能完全关闭，行为与原来一致。

```json
{
  "Log": { "Level": "info" },
  "Nodes": [
    { "ApiHost": "https://panel.example.com", "NodeID": 12, "ApiKey": "xxxx" }
  ],
  "Audit": {
    "Enable": true,
    "Endpoint": "https://analyzer.example.com/api/ingest/node",
    "Token": "共享密钥",
    "Interval": 60,
    "MaxDestsPerUser": 50
  }
}
```

| 字段 | 说明 | 默认 |
| --- | --- | --- |
| `Enable` | 是否启用 | `false` |
| `Endpoint` | 上报地址，为空时视为关闭 | - |
| `Token` | 以 `Authorization: Bearer <Token>` 发送 | - |
| `Interval` | 上报周期（秒），最小 10 | `60` |
| `MaxDestsPerUser` | 每用户每周期上报的目标数（按连接数降序截断） | `50` |
| `MaxUsers` | 每节点每周期最多跟踪的活跃用户数（空闲用户会让出名额） | `20000` |
| `MaxIPsPerUser` | 每用户每周期最多记录的来源 IP 数 | `64` |
| `Timeout` | 上报请求超时（秒），最大 30 且不超过半个周期；超时只取消本次上报，不会重载节点 | `10` |

说明：

- 上报内容：`node_id`、`node_type`、`ts`、`interval`，以及每个用户本周期的 `up`/`down`（实际字节数，未乘倍率，独立计数，不影响向面板上报的流量）、来源 `ips`、目标 `dests`（`host` 优先使用嗅探到的 TLS SNI / HTTP Host，否则为目标 IP）。
- 分析端响应 `{"limits":[{"uid":123,"speed_mbps":20,"expire":1765986400}]}` 时，对该用户在本节点设置临时限速，到期自动恢复；`speed_mbps` 为 `0` 表示立即解除；`expire` 为 `0` 时默认限速 24 小时；未出现在列表中的用户不变。临时限速不会放宽面板设置的用户限速。
- 上报失败（超时、无法连接、非 2xx）只记录日志，本周期数据丢弃，不影响代理。
- 临时限速按 `expire` 准时到期（到期时刻即恢复，已建立的连接同样生效），不依赖上报周期。
- 临时限速对已建立的长连接（含下发限速前就已打开、当时不限速的连接）同样生效，解除后再次限速也会作用到这些连接。
- 性能取舍：启用审计的节点上每条连接都会挂载用户的限速桶（不限速时只多一次原子读取，不做等待），因此这些节点不再使用 splice 零拷贝（仅影响 VLESS XTLS Vision + TCP，数据改走用户态转发，CPU 占用略增）。原因是 splice 一旦开始，数据绕过用户态，之后下发的限速无法生效。未启用审计的节点行为不变。
- 节点启动或重载后会立即上报一次；分析端每次响应都会重新下发本节点所有生效中的限速，因此重载后限速会很快恢复。
- `Endpoint` 请使用 `https://`：Token 与用户数据（IP、访问目标）会随请求发送。使用 `http://` 时启动会打印警告（`127.0.0.1` / `localhost` 等本机地址除外）。
- 经中转（如 relay-panel）接入时，需在中转开启 PROXY protocol，并在面板节点配置中开启 `acceptProxyProtocol`，这样上报的才是用户真实 IP。

## Stars 增长记录

[![Stargazers over time](https://starchart.cc/wyx2685/v2node.svg?variant=adaptive)](https://starchart.cc/wyx2685/v2node)
