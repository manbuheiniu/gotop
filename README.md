# gotop —— 单文件 Linux 服务器资源监控

一个零第三方依赖的 Go 单文件监控工具：采集 **CPU / 内存 / 网络 / 磁盘(IO+空间) / 负载**，分钟级历史落盘本地，默认保留 **7 天**，通过内置 Web 页面查看实时状态与历史图表（原生 Canvas 绘图，无任何外部资源，内网可用）。

## 界面预览

实时状态：服务器配置、负载、CPU（含每核）、内存 / Swap、网络、磁盘空间与 IO，每 5 秒自动刷新。

![实时状态](docs/dashboard.png)

历史趋势：可切换 1 小时 / 6 小时 / 24 小时 / 3 天 / 7 天，查看 CPU、内存 / Swap、网络流量、磁盘 IO、根分区使用率，鼠标悬停可查看某一时刻的数值。

![历史趋势](docs/history.png)

## 快速开始

**方式一：下载预编译版本**（Linux x86_64，静态链接，无任何运行时依赖）

从 [Releases](https://github.com/manbuheiniu/gotop/releases/latest) 下载 `gotop_<版本>_linux_amd64.tar.gz`，把同一 Release 里的 `sha256sums.txt` 放在同一目录：

```bash
sha256sum -c sha256sums.txt          # 校验完整性
tar -xzf gotop_<版本>_linux_amd64.tar.gz
./gotop_<版本>_linux_amd64/gotop -version
```

**方式二：自行编译**（仅用标准库，无第三方依赖，需要 Go 1.22+）

```bash
go build -o gotop main.go
# 带版本号: go build -ldflags "-X main.version=1.0.1" -o gotop main.go (不注入时 -version 显示 dev)
```

**运行**

```bash
./gotop
# 浏览器访问 http://127.0.0.1:8080
```

远程服务器查看：SSH 端口转发 `ssh -L 8080:127.0.0.1:8080 user@server`，或用 `-addr 0.0.0.0:8080` 监听公网（建议配合 `-user`/`-pass` 开启认证）。

## 参数

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-addr` | `:8080` | Web 监听地址 |
| `-data` | `./gotop-data` | 历史数据目录（按天一个 JSONL 文件） |
| `-interval` | `5s` | 采集间隔 |
| `-bucket` | `60s` | 历史聚合粒度 |
| `-keep` | `168h`(7天) | 历史保留时长，过期文件自动清理 |
| `-user` / `-pass` | 空 | HTTP Basic 认证（留空关闭） |
| `-version` | - | 打印版本号 |

## API

| 接口 | 说明 |
|------|------|
| `GET /` | 监控页面 |
| `GET /api/now` | 当前实时采样（含每核 CPU、网卡、挂载点明细） |
| `GET /api/host` | 主机信息（系统/内核/核数，以及 CPU 型号、内存、网卡 IP、硬盘等硬件配置） |
| `GET /api/history?range=3600` | 历史数据，`range` 秒；也支持 `start`/`end`/`max` 参数 |

历史查询说明：窗口不超过 2 小时且靠近当前时，返回内存中的细粒度采样（如 5s 粒度），程序重启之前的部分自动用分钟级历史补齐；否则返回分钟级聚合数据。点数过多时按时间平均降采样，响应里的 `bucket` 是实际点间隔（秒）。服务重启不丢失历史。

## systemd 部署（可选）

```ini
# /etc/systemd/system/gotop.service
[Unit]
Description=gotop server monitor
After=network.target

[Service]
ExecStart=/usr/local/bin/gotop -addr :8080 -data /var/lib/gotop
Restart=on-failure
User=nobody

[Install]
WantedBy=multi-user.target
```

`sudo systemctl enable --now gotop` 即可。

## 发布新版本（维护者）

版本号以 Git 标签为准。推送 `v` 开头的标签后，GitHub Actions 会自动编译 linux/amd64 版本、打包并发布到 [Releases](https://github.com/manbuheiniu/gotop/releases)：

```bash
git tag v1.0.1
git push origin v1.0.1
```

也可以在 Actions → Release → Run workflow 里填一个已存在的标签手动重跑。标签名带 `-`（如 `v1.1.0-rc1`）时会标记为预发布。工作流定义见 [`.github/workflows/release.yml`](.github/workflows/release.yml)。

## 数据与指标口径

- CPU：`/proc/stat` 使用率（总体 + 每核）
- 内存：`/proc/meminfo`，used = MemTotal − MemAvailable
- 网络：`/proc/net/dev` 字节速率；聚合时排除回环与常见虚拟网卡（veth/docker/br-/tun 等，明细中仍展示）
- 磁盘 IO：`/proc/diskstats` 整盘读写速率（排除 loop/ram/分区等）
- 磁盘空间：`/proc/mounts` 中真实文件系统 `statfs`（ext4/xfs/btrfs/vfat/overlay 等）
- 历史存储：`<数据目录>/YYYY-MM-DD.jsonl`，每行一条分钟聚合 JSON
- 落盘时机：每满一分钟写入并同步到磁盘；退出时（Ctrl-C / SIGTERM / SIGHUP）保存未满一分钟的部分，被强杀（SIGKILL）时只丢正在进行的这一分钟
- 重启恢复：启动时自动加载保留期内的已有数据并继续记录；同一分钟内重启时，前后两段按覆盖时长合并为一个点；上次异常退出留下的残缺行会自动修复
