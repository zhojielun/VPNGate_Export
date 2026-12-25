# VPNGate Export

让**整台服务器**的 IPv4 出口变成 VPNGate 的 IP，可指定国家。纯 IPv4、纯 IPv6、双栈服务器都能用。

## 安装

需要 root 和 Docker 27 以上。

> 纯 IPv6 服务器无法直接从 GHCR 拉取镜像，请先看[首次安装](docs/guide.md#纯-ipv6-服务器首次安装)。

**1. 启动网关**（`JP` 换成想要的国家，`ALL` 为不限）

```bash
docker network create --ipv6 --subnet 172.31.250.0/24 --subnet fd31:250::/64 vgexport

docker run -d --name vge --restart unless-stopped \
  --network vgexport --ip 172.31.250.2 \
  --cap-add NET_ADMIN --device /dev/net/tun \
  --sysctl net.ipv4.ip_forward=1 --sysctl net.ipv4.conf.all.rp_filter=2 \
  --log-opt max-size=10m -v vge-data:/data -e COUNTRY=JP \
  ghcr.io/zhojielun/vpngate_export:latest
```

**2. 切换整机出口**

```bash
docker cp vge:/usr/local/bin/vpngate-export /usr/local/bin/
vpngate-export up --wait 5m
```

**3. 确认**：新开一个 SSH 窗口，能登录就执行下面的命令。3 分钟内不执行会自动还原。

```bash
vpngate-export confirm --boot     # 永久生效，开机自启
curl -4 https://api.ipify.org     # 查看现在的出口 IP
```

## 常用命令

| 命令 | 作用 |
|---|---|
| `docker exec vge vpngate-export newip` | 换一个 IP |
| `vpngate-export status` | 查看状态 |
| `vpngate-export down` | 恢复原来的出口（重启后仍会自动启用） |
| `systemctl disable vpngate-export` | 取消开机自启 |
| `docker logs -f vge` | 查看日志 |

## 注意

- **只接管 IPv4**。IPv6 仍走原线路，所以双栈网站有时会看到服务器自己的 IPv6。
- **断线时会断网，不会泄漏原 IP**：VPNGate 断开期间 IPv4 上不了网，会自动重连。SSH 等连进来的连接不受影响。
- VPNGate 由志愿者运营，不保证是住宅 IP；不要通过它传输未加密的敏感内容。

更多内容（更新、全部参数、流量规则、发布镜像、开发）见[详细说明](docs/guide.md)。
