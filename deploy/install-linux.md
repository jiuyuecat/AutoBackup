# Linux systemd 安装说明

本文说明如何把 AutoBackup 作为 systemd 系统服务安装到 Linux amd64。文件：

- `autobackup_linux_amd64`：Linux 可执行文件（`scripts/build.sh` 产物）。
- `deploy/autobackup.service`：systemd unit 模板。

以下命令需要 root 或 `sudo`。示例假设当前目录是解压后的发布目录。

## 1. 创建服务用户与数据目录

服务以专用系统用户 `autobackup` 运行，不使用 root。

```bash
# 用户已存在时跳过；--system 创建无登录 shell 的系统用户
getent passwd autobackup >/dev/null || \
  sudo useradd --system --home-dir /var/lib/autobackup \
    --shell /usr/sbin/nologin --comment "AutoBackup" autobackup

# 数据目录 0750，属主为服务用户
sudo install -d -o autobackup -g autobackup -m 0750 /var/lib/autobackup
```

数据目录布局（与 `docs/DEVELOPMENT.md` 第 4 节一致）：

```text
/var/lib/autobackup/
  backupd.db               应用库（任务、设置、运行历史）
  backupd.lock             单实例锁
  index/{taskid}.db        增量任务索引库
  locks/{taskid}.lock      任务运行锁
  logs/YYYY.M.D_HHMM.log   运行日志
```

## 2. 安装可执行文件

```bash
sudo install -o root -g root -m 0755 autobackup_linux_amd64 /usr/local/bin/autobackup
/usr/local/bin/autobackup --version
```

## 3. 安装并启动 unit

```bash
sudo install -o root -g root -m 0644 deploy/autobackup.service \
  /etc/systemd/system/autobackup.service
sudo systemd-analyze verify /etc/systemd/system/autobackup.service   # 可选，检查 unit 语法
sudo systemctl daemon-reload
sudo systemctl enable --now autobackup
```

检查状态：

```bash
systemctl status autobackup
journalctl -u autobackup -f
```

`Restart=on-failure` 会在进程异常退出后 5 秒重启；正常停止不会自动拉起。

## 4. 优雅退出与信号

程序入口同时监听 SIGINT 与 SIGTERM；systemd 停止服务时默认发送 SIGTERM，
因此 unit 不需要额外设置 `KillSignal`：

```ini
TimeoutStopSec=30
```

- `systemctl stop autobackup` 会发送 SIGTERM，程序取消运行中的任务、关闭
  WebUI 并释放单实例锁。
- 30 秒内未退出时 systemd 会发送 SIGKILL；任务可能被强制中断。

## 5. WebUI 访问

默认监听 `0.0.0.0:8200`，局域网内可用主机 IP 访问，本机可用：

```text
http://127.0.0.1:8200/
```

v1 没有登录认证。只允许本机访问时，在 unit 的 `ExecStart` 追加
`--listen=127.0.0.1:8200` 并重启；需要自定义端口时追加
`--listen=0.0.0.0:9000`（或修改 WebUI 设置中的 `web.port` 后重启）。

通过 SSH 隧道访问远程主机（即使服务只监听本机也可用）：

```bash
ssh -L 8200:127.0.0.1:8200 user@server
```

暴露到网络前请确认防火墙策略；v1 没有内置 HTTPS 与认证。

## 6. 备份目录权限

服务用户 `autobackup` 必须能读取备份源、写入备份目标。普通用户目录通常
不可读，需要按需授权，例如：

```bash
# 允许服务用户读取某个目录（ACL 方式，文件系统需支持）
sudo setfacl -R -m u:autobackup:rX /srv/data
# 新建文件/子目录继承同样的读权限
sudo find /srv/data -type d -exec setfacl -m d:u:autobackup:rX {} +
```

不建议直接用 root 运行整个服务。只有在需要恢复 Linux 属主（uid/gid）时，
才以 root 身份手工执行恢复；服务运行期间受单实例锁限制，需先停止服务。

## 7. 升级

```bash
sudo systemctl stop autobackup
sudo install -o root -g root -m 0755 autobackup_linux_amd64 /usr/local/bin/autobackup
sudo systemctl start autobackup
```

数据目录、任务配置与索引库保留在 `/var/lib/autobackup`，升级不需要迁移。

## 8. 卸载

```bash
sudo systemctl disable --now autobackup
sudo rm -f /etc/systemd/system/autobackup.service
sudo systemctl daemon-reload
sudo rm -f /usr/local/bin/autobackup
```

如需删除数据（不可恢复，请先备份）：

```bash
sudo rm -rf /var/lib/autobackup
sudo userdel autobackup
```

## 9. 故障排查

| 现象 | 检查 |
|---|---|
| `status=217/USER` | `autobackup` 用户不存在，回到第 1 步 |
| `status=200/CHDIR` | `/var/lib/autobackup` 不存在或权限不足 |
| 启动即退出，日志提示单实例锁 | 已有另一个实例占用数据目录，检查 `backupd.lock` 与进程 |
| 备份任务报权限错误 | 服务用户对源目录无读权限，或目标目录不可写 |
| 端口被占用 | 修改 `web.port` 或 `--listen`，确认没有其他进程监听 8200 |
| 停止超时后被 SIGKILL | 任务清理超过 30 秒；查看日志，必要时调大 `TimeoutStopSec` |
