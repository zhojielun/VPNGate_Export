// Package host 在宿主机上把"本机新发起的 IPv4 连接"交给网关容器，并负责完整还原。
//
// 不接管：入站连接的回包、启用前已有的 TCP 连接（含当前 SSH）、内网与直连网段、其他容器的流量、全部 IPv6。
// 网关停止时流量被拦截而不是回到原出口；要恢复原出口，执行 down。
package host

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vpngate-export/internal/gateway"
	"vpngate-export/internal/netx"
)

const (
	table    = "5220"
	prefMark = 5210 // 带豁免标记的包 → main
	prefBase = 5211 // 直连与具体路由 → main；之后依次是内网网段
	prefGW   = 5220 // 其余本机流量 → 网关
	mark     = "0x5647"

	gaiPath  = "/etc/gai.conf"
	gaiBegin = "# >>> vpngate-export"
	gaiEnd   = "# <<< vpngate-export"
	unitPath = "/etc/systemd/system/vpngate-export.service"
)

var private = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3"}

// StateDir 存放待确认标记。放在 /run：重启后自然清空，与路由一起回到初始状态。
var StateDir = "/run/vpngate-export"

func pendingPath() string { return filepath.Join(StateDir, "pending") }

// nftRules 给不该接管的包打豁免标记。判断顺序：
//  1. 其他程序已打标记的包不动；
//  2. 入站连接的回包走原路；
//  3. 启用后由本机新建的 TCP 连接（SYN）记为已接管；
//  4. 剩下的 TCP 都是启用前就有的连接，走原路，避免中途换出口而断开。
func nftRules(dev string) string {
	return strings.NewReplacer("DEV", dev, "MARK", mark).Replace(`table ip vge_host {}
delete table ip vge_host
table ip vge_host {
  chain output {
    type route hook output priority mangle; policy accept;
    meta mark != 0 accept
    ct direction reply meta mark set MARK accept
    ct mark MARK accept
    tcp flags & (syn|ack) == syn ct mark set MARK accept
    meta l4proto tcp meta mark set MARK
  }
  chain postrouting {
    type nat hook postrouting priority srcnat; policy accept;
    oifname "DEV" fib saddr type local masquerade
  }
}
`)
}

// Options 是 up 的参数。
type Options struct {
	Gateway  string
	Rollback time.Duration // 0 = 不自动回滚
	Wait     time.Duration // 等待网关就绪的最长时间
	NoGAI    bool          // 不修改 gai.conf
}

func fetchStatus(gw string) (gateway.Status, error) {
	var s gateway.Status
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + gw + ":9100/healthz")
	if err != nil {
		return s, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return s, err
	}
	if !s.Ready {
		return s, fmt.Errorf("网关尚未就绪")
	}
	return s, nil
}

// routeGet 解析 ip route get 的结果，返回网卡、源地址以及是否经过下一跳。
func routeGet(dst string) (dev, src string, via bool, err error) {
	out, err := exec.Command("ip", "-4", "route", "get", dst).Output()
	if err != nil {
		return "", "", false, fmt.Errorf("没有到 %s 的路由", dst)
	}
	f := strings.Fields(string(out))
	for i := 0; i+1 < len(f); i++ {
		switch f[i] {
		case "dev":
			dev = f[i+1]
		case "src":
			src = f[i+1]
		case "via":
			via = true
		}
	}
	return dev, src, via, nil
}

// Up 接管本机 IPv4 出站。任何一步失败都会完整还原。
func Up(o Options) (err error) {
	if a, perr := netip.ParseAddr(o.Gateway); perr != nil || !a.Is4() {
		return fmt.Errorf("网关地址无效: %q", o.Gateway)
	}
	var st gateway.Status
	for end := time.Now().Add(o.Wait); ; time.Sleep(3 * time.Second) {
		if st, err = fetchStatus(o.Gateway); err == nil {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("网关 %s 不可用，未做任何修改: %w", o.Gateway, err)
		}
	}
	Down() // 清掉上次的残留，也保证下面读到的是原始路由
	dev, _, via, err := routeGet(o.Gateway)
	if err != nil {
		return err
	}
	if via || dev == "lo" {
		return fmt.Errorf("网关 %s 不在直连网段内，未做任何修改", o.Gateway)
	}
	defer func() {
		if err != nil {
			Down()
			err = fmt.Errorf("%w（已还原）", err)
		}
	}()
	// 回滚计时器先于任何修改启动：即使随后 SSH 断开也能自动恢复。
	if o.Rollback > 0 {
		if err = startRollback(o.Rollback); err != nil {
			return err
		}
	}
	if err = netx.NFT(nftRules(dev)); err != nil {
		return err
	}
	route := "route replace default via " + o.Gateway + " dev " + dev + " metric 1 table " + table
	// 有原生 IPv4 时保留原来的源地址，未指定源地址的 UDP 服务才能用正确的地址回包。
	if _, src, _, e := routeGet("1.1.1.1"); e == nil && src != "" {
		route += " src " + src
	}
	cmds := []string{
		"route replace unreachable default metric 1000 table " + table,
		route,
		fmt.Sprintf("rule add pref %d fwmark %s lookup main", prefMark, mark),
		fmt.Sprintf("rule add pref %d iif lo lookup main suppress_prefixlength 0", prefBase),
	}
	for i, n := range private {
		cmds = append(cmds, fmt.Sprintf("rule add pref %d iif lo to %s lookup main", prefBase+1+i, n))
	}
	cmds = append(cmds, fmt.Sprintf("rule add pref %d iif lo lookup %s", prefGW, table))
	for _, c := range cmds {
		if err = netx.IP(c); err != nil {
			return err
		}
	}
	if !o.NoGAI {
		if err = editGAI(true); err != nil {
			return err
		}
	}
	var ip string
	for range 3 {
		if ip, err = myIPv4(); err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("接管后无法访问 IPv4: %w", err)
	}
	fmt.Printf("已接管 IPv4 出站：出口 %s（%s，底层 %s）\n", ip, st.Country, st.Underlay)
	if o.Rollback > 0 {
		fmt.Printf("%v 后会自动还原。请新开一个 SSH 连接，确认能登录后执行 confirm。\n", o.Rollback)
	}
	return nil
}

// myIPv4 以普通程序的方式（系统解析器、不绑网卡）查询本机 IPv4 出口。
func myIPv4() (string, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	c := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, a string) (net.Conn, error) { return d.DialContext(ctx, "tcp4", a) }}}
	resp, err := c.Get("https://api.ipify.org")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b := make([]byte, 64)
	n, _ := resp.Body.Read(b)
	a, err := netip.ParseAddr(strings.TrimSpace(string(b[:n])))
	return a.String(), err
}

// Down 还原全部修改。可重复调用。
func Down() {
	for p := prefMark; p <= prefGW; p++ {
		for i := 0; i < 8 && netx.IP(fmt.Sprintf("rule del pref %d", p)) == nil; i++ {
		}
	}
	netx.IP("route flush table " + table)
	netx.Run("nft", "delete", "table", "ip", "vge_host")
	editGAI(false)
	os.Remove(pendingPath())
}

// startRollback 启动脱离当前会话的回滚进程。
func startRollback(d time.Duration) error {
	if err := os.MkdirAll(StateDir, 0o755); err != nil {
		return err
	}
	token := strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := os.WriteFile(pendingPath(), []byte(token), 0o600); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "rollback-wait", d.String(), token)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// RollbackWait 到时仍未确认（标记还是自己那一个）就还原。
func RollbackWait(d time.Duration, token string) {
	time.Sleep(d)
	if b, err := os.ReadFile(pendingPath()); err == nil && string(b) == token {
		Down()
	}
}

// Confirm 取消自动回滚；boot 为 true 时安装开机自启。
func Confirm(gw string, boot bool) error {
	if err := netx.Run("nft", "list", "table", "ip", "vge_host"); err != nil {
		return fmt.Errorf("当前没有接管（可能已自动还原），请重新执行 up")
	}
	os.Remove(pendingPath())
	if !boot {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	unit := fmt.Sprintf(`[Unit]
Description=VPNGate Export 宿主机 IPv4 出口
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=%s up --gateway %s --rollback 0 --wait 10m
ExecStop=%s down
TimeoutStartSec=11min
Restart=on-failure
RestartSec=30

[Install]
WantedBy=multi-user.target
`, self, gw, self)
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return err
	}
	if err := netx.Run("systemctl", "daemon-reload"); err != nil {
		return err
	}
	return netx.Run("systemctl", "enable", "vpngate-export.service")
}

// PrintStatus 打印网关与接管状态。
func PrintStatus(gw string) {
	st, err := fetchStatus(gw)
	fmt.Printf("网关 %s：就绪=%v 出口=%s 国家=%s 底层=%s\n", gw, err == nil, st.ExitIP, st.Country, st.Underlay)
	if netx.Run("nft", "list", "table", "ip", "vge_host") != nil {
		fmt.Println("宿主机：未接管")
		return
	}
	if _, err := os.Stat(pendingPath()); err == nil {
		fmt.Println("宿主机：已接管，等待 confirm（否则自动还原）")
	} else {
		fmt.Println("宿主机：已接管")
	}
}

// editGAI 增删 gai.conf 里的 IPv4 优先设置。原地写入而不是 rename，保留权限与属主。
func editGAI(on bool) error {
	raw, err := os.ReadFile(gaiPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	next := gaiContent(string(raw), on)
	if next == string(raw) {
		return nil
	}
	return os.WriteFile(gaiPath, []byte(next), 0o644)
}

// gaiContent 只动本程序的标记区块。glibc 见到任何 precedence 行就会弃用内置表，所以要写全。
func gaiContent(s string, on bool) string {
	if pre, rest, ok := strings.Cut(s, gaiBegin+"\n"); ok {
		if _, post, ok := strings.Cut(rest, gaiEnd+"\n"); ok {
			s = pre + post
		}
	}
	if !on {
		return s
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + gaiBegin + "\nprecedence ::1/128 50\nprecedence ::/0 40\nprecedence 2002::/16 30\nprecedence ::/96 20\nprecedence ::ffff:0:0/96 100\n" + gaiEnd + "\n"
}
