# 每天凌晨 2:00 自动升级节点

1. 上游更新合并进 main 后，`release.yml` 在自建 runner 上测试、构建并自动发布下一个 `vX.Y.Z-audit.N`。
2. 控制机的 `v2node-upgrade.timer` 在台北时间 2:00 运行 `controller.sh`：先升一台试点、观察 10 分钟，再逐台升其余节点。
3. 任何一台不正常：回滚那台、停止、通知，并记下这个版本不再重试（`/var/lib/v2node-upgrade/bad`，删掉对应行可重试）。

## 安装
控制机（root）：
- `controller.sh` → `/usr/local/sbin/v2node-upgrade`，两个 unit → `/etc/systemd/system/`，`systemctl enable --now v2node-upgrade.timer`
- `/etc/v2node-upgrade/`（700）：`nodes`、`id_ed25519`（专用钥匙）、`known_hosts`（核对过的指纹）、`notify`（可选）

每台节点：
- `node-agent.sh` → `/usr/local/sbin/v2node-agent`（root 所有，755）
- `/root/.ssh/authorized_keys` 加一行：`restrict,command="/usr/local/sbin/v2node-agent" ssh-ed25519 AAAA... v2node-upgrade`

停用：`systemctl disable --now v2node-upgrade.timer`。runner 用普通用户运行，读不到控制机的钥匙。
