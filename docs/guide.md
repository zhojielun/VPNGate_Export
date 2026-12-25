# 详细说明

快速安装见 [README](../README.md)。本文说明工作方式、限制、全部参数、发布与开发。

- [工作方式](#工作方式)
- [安装步骤详解](#安装步骤详解)
- [哪些流量会走 VPNGate](#哪些流量会走-vpngate)
- [网关参数](#网关参数容器环境变量)
- [发布镜像](#发布镜像)
- [开发](#开发)

## 工作方式

```
宿主机程序 ──IPv4──▶ 网关容器 ──OpenVPN──▶ VPNGate 服务器 ──▶ 互联网
                        └─ 底层通路：宿主有 IPv4 就直连；纯 IPv6 宿主自动经 Cloudflare WARP
```

程序不需要配置代理，TCP、UDP、ICMP 都适用。

## 安装步骤详解

需要 Linux、Docker 27 以上、root，宿主机有 `nft` 与 `ip` 命令，并存在 `/dev/net/tun`。

```bash
# 1. 拉取镜像（纯 IPv6 服务器先看下面的"纯 IPv6 服务器首次安装"）
docker pull ghcr.io/zhojielun/vpngate_export:latest

# 2. 创建专用网络（三种宿主机都用这一条）
docker network create --ipv6 --subnet 172.31.250.0/24 --subnet fd31:250::/64 vgexport

# 3. 启动网关
docker run -d --name vge --restart unless-stopped \
  --network vgexport --ip 172.31.250.2 \
  --cap-add NET_ADMIN --device /dev/net/tun \
  --sysctl net.ipv4.ip_forward=1 --sysctl net.ipv4.conf.all.rp_filter=2 \
  --log-opt max-size=10m --log-opt max-file=3 \
  -v vge-data:/data -e COUNTRY=JP \
  ghcr.io/zhojielun/vpngate_export:latest

# 4. 把宿主机命令取出来，接管出站
docker cp vge:/usr/local/bin/vpngate-export /usr/local/bin/
vpngate-export up --wait 5m

# 5. 新开一个 SSH 窗口，确认能登录后执行（3 分钟内不执行会自动还原）
vpngate-export confirm          # 只在本次开机有效
vpngate-export confirm --boot   # 或：同时设为开机自启
```

| 命令 | 作用 |
|---|---|
| `vpngate-export status` | 查看网关与接管状态 |
| `vpngate-export down` | 还原宿主机，恢复原来的出口 |
| `docker exec vge vpngate-export newip` | 换一个出口 IP |
| `docker logs -f vge` | 网关日志 |

彻底停用：先 `systemctl disable vpngate-export` 取消开机自启，再 `vpngate-export down` 还原出口。

### 纯 IPv6 服务器首次安装

GHCR 不支持 IPv6，纯 IPv6 服务器无法直接拉取。任选一种方式：

- **从 Docker Hub 拉取**（支持 IPv6）：需要仓库已配置推送到 Docker Hub，见[发布镜像](#发布镜像)。
  把命令里的镜像名换成 `用户名/镜像名:latest` 即可。
- **从另一台有 IPv4 的电脑传过去**（CPU 架构不同时，`pull` 要加 `--platform linux/amd64` 或 `linux/arm64`）：

  ```bash
  docker pull ghcr.io/zhojielun/vpngate_export:latest
  docker save ghcr.io/zhojielun/vpngate_export:latest | gzip | ssh root@<IPv6 地址> 'gunzip | docker load'
  ```

  然后在服务器上跳过第 1 步，从第 2 步开始。

执行 `up` 之后服务器就有了 IPv4 出口，以后可以直接从 GHCR 拉取更新。

### 更新

```bash
docker pull ghcr.io/zhojielun/vpngate_export:latest
docker rm -f vge          # 期间新的 IPv4 连接会被拦截，SSH 不受影响
# 重新执行上面第 3 步的 docker run；账号与评分保存在 vge-data 卷里，不会丢失
docker cp vge:/usr/local/bin/vpngate-export /usr/local/bin/
```

## 哪些流量会走 VPNGate

| 流量 | 走向 |
|---|---|
| 本机新发起的 IPv4 连接 | VPNGate |
| 别人连进来的连接（SSH、网站等）及其回包 | 原线路 |
| 执行 `up` 之前已经建立的 TCP 连接 | 原线路，不会断开 |
| 内网与直连网段 | 原线路 |
| 其他 Docker 容器 | 原线路（未接管） |
| **IPv6** | **原线路** |

### 限制

- **IPv6 不经过 VPNGate**，因为 VPNGate 只有 IPv4。`up` 会修改 `/etc/gai.conf` 让系统优先使用 IPv4，
  但这**不是强制的**，以下情况访问双栈网站时，对方会看到服务器自己的 IPv6：
  - IPv4 延迟较高：curl、浏览器等只等 IPv4 约 200–300 毫秒，超时就同时尝试 IPv6，先连上的胜出。
    服务器离 VPNGate 出口越远越容易出现（实测纽约 → 日本，建连约 190 毫秒，处在临界点）；
  - IPv4 短暂卡顿或断线，程序自动改用 IPv6；
  - 程序自带解析逻辑，不读取 `gai.conf`（部分 Go 程序、Alpine 容器里的程序等）。

  对出口有要求的程序，请让它只用 IPv4，例如 `curl -4`。
- **断线时拦截，不回落**：隧道断开或网关停止时，新的 IPv4 连接会失败，而不是从原线路出去。
  要恢复原线路，执行 `down`。没有设置开机自启时，重启后也会回到原线路。
- **解析器在内网时 DNS 走原线路**：发往公网解析器的 IPv4 查询会经隧道转给 1.1.1.1；
  内网解析器或 IPv6 解析器收到的查询不经过 VPNGate。
- **不保证是住宅 IP**：VPNGate 多为志愿者的家庭宽带，但也有机房。
- VPNGate 服务器由志愿者运营，对方能看到未加密的内容。换服务器时，已有连接会断开。

## 网关参数（容器环境变量）

| 变量 | 默认 | 说明 |
|---|---|---|
| `COUNTRY` | `ALL` | 国家代码，如 `JP`、`KR` |
| `UNDERLAY` | `auto` | `auto`：IPv4 通就直连，否则用 WARP；`native` / `warp`：强制指定 |
| `MAX_SERVERS` | `200` | 候选服务器上限 |
| `LIST_CACHE_TTL` | `3600` | 服务器列表缓存秒数 |
| `VPNGATE_API_URL` | 官方地址 | 列表来源 |
| `CHECK_URLS` | ipify、icanhazip | 出口检测地址，逗号分隔，依次尝试 |
| `SPEED_TEST_URL` | Cloudflare 1 MB | 连接后测速用于评分，`none` 关闭 |
| `LAN_DEV` | `eth0` | 容器连接宿主机的网卡 |

`up` 的参数：`--rollback 3m`（自动还原时间，`0` 关闭）、`--wait 0`（等待网关就绪）、
`--no-prefer-v4`（不改 `gai.conf`）、`--gateway 172.31.250.2`。

## 发布镜像

推送 `v*` 标签时，GitHub Actions 才会构建并发布 linux/amd64 与 linux/arm64 镜像，普通 push 不会触发：

```bash
git tag v1.0.0 && git push origin v1.0.0     # 发布 1.0.0、1.0 与 latest
```

- 首次发布后，若拉取提示无权限，到 GitHub 的 Packages 页面把该镜像设为 Public。
- 同时推送到 Docker Hub（可选）：在仓库 Settings → Secrets and variables → Actions 里添加
  Variable `DOCKERHUB_IMAGE`（`用户名/镜像名`），以及 Secret `DOCKERHUB_USERNAME`、`DOCKERHUB_TOKEN`。

## 开发

```bash
gofmt -l . && go vet ./... && go test ./...
# 集成测试：在一台双栈测试机上用网络命名空间模拟三种宿主机，三种环境可以同时跑
for s in v4 v6 dual; do test/netns.sh setup $s ./vpngate-export; done
for s in v4 v6 dual; do test/netns.sh run $s & done; wait
for s in v4 v6 dual; do test/netns.sh clean $s; done
```

- `internal/gateway`：容器主循环、防火墙与断线拦截。`internal/host`：宿主机接管与还原。
- `internal/warp`：WARP 底层通路，轮换端点握手。`internal/ovpn`：生成 OpenVPN 配置。
- 列表经明文 HTTP 下载，**不可信**：`ovpn.Build` 只提取地址、协议和证书，不要改成修补原文件。
- 转发表 200 里只能有 `tun0` 与 `unreachable`，这是断线不泄漏的保证。
- 短时间内反复注册 WARP（例如反复删除 `warp_account.json`）会触发 Cloudflare 限流（429），实测十几分钟仍未解除，
  同一 IPv6 网段的其他机器也可能受影响。测试时请保留这个文件；正常使用每台服务器只注册一次。
