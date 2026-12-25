package gateway

import (
	"fmt"
	"os"
	"strings"

	"vpngate-export/internal/netx"
)

const (
	tunDev   = "tun0"
	fwdTable = "200"  // 宿主转发流量专用表：只有 tun0 和 unreachable，没有别的出口
	fwdPref  = "1000" // iif <LAN> → fwdTable
	ctlPort  = 9100   // 健康状态端口，只对 LAN 与回环开放
)

// tunMTU 返回 tun0 的 MTU：外层走 WARP（1280）时要再扣掉 OpenVPN 的封装开销。
func tunMTU(underlay string) int {
	if underlay == underlayWARP {
		return 1180
	}
	return 1400
}

// ruleset 生成容器防火墙。forward 默认丢弃：只允许 LAN → tun0 与其回包，
// 隧道对端（志愿者服务器）不能主动连接容器或宿主。发往 53 端口的查询改投 1.1.1.1，从隧道解析。
func ruleset(lan string, mtu int) string {
	r := strings.NewReplacer("LAN", lan, "MSS", fmt.Sprint(mtu-40))
	return r.Replace(`table inet vge {}
delete table inet vge
table inet vge {
  chain forward {
    type filter hook forward priority 0; policy drop;
    tcp flags & (syn|rst) == syn tcp option maxseg size > MSS tcp option maxseg size set MSS
    iifname "LAN" oifname "tun0" accept
    iifname "tun0" oifname "LAN" ct state established,related accept
  }
  chain input {
    type filter hook input priority 0; policy accept;
    iifname { "tun0", "warp" } ct state established,related accept
    iifname { "tun0", "warp" } drop
  }
  chain prerouting {
    type nat hook prerouting priority -100;
    iifname "LAN" meta nfproto ipv4 udp dport 53 dnat ip to 1.1.1.1
    iifname "LAN" meta nfproto ipv4 tcp dport 53 dnat ip to 1.1.1.1
  }
  chain postrouting {
    type nat hook postrouting priority 100;
    oifname "tun0" masquerade
  }
}
`)
}

// setupNet 装好防火墙与断线拦截。之后无论隧道状态如何，转发流量都不可能从 tun0 以外的地方出去。
func setupNet(lan string) error {
	if b, _ := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); strings.TrimSpace(string(b)) != "1" {
		return fmt.Errorf("ip_forward 未开启：docker run 需要 --sysctl net.ipv4.ip_forward=1")
	}
	// 严格反向路径过滤会丢掉从 tun0 回来的包（main 表的默认路由不在 tun0）。
	if b, _ := os.ReadFile("/proc/sys/net/ipv4/conf/all/rp_filter"); strings.TrimSpace(string(b)) != "2" {
		if err := os.WriteFile("/proc/sys/net/ipv4/conf/all/rp_filter", []byte("2"), 0o644); err != nil {
			return fmt.Errorf("rp_filter 需要为 2：docker run 需要 --sysctl net.ipv4.conf.all.rp_filter=2")
		}
	}
	if err := netx.NFT(ruleset(lan, tunMTU(""))); err != nil {
		return err
	}
	if err := netx.IP("route replace unreachable default metric 1000 table " + fwdTable); err != nil {
		return err
	}
	netx.IP("rule del pref " + fwdPref)
	return netx.IP("rule add pref " + fwdPref + " iif " + lan + " lookup " + fwdTable)
}

// openForward 让转发流量进入隧道。tun0 消失时内核会自动删掉这条路由，露出 unreachable。
func openForward(lan string, mtu int) error {
	if err := netx.IP(fmt.Sprintf("link set %s mtu %d", tunDev, mtu)); err != nil {
		return err
	}
	if err := netx.NFT(ruleset(lan, mtu)); err != nil {
		return err
	}
	return netx.IP("route replace default dev " + tunDev + " metric 1 table " + fwdTable)
}

func closeForward() { netx.IP("route del default dev " + tunDev + " metric 1 table " + fwdTable) }
