package warp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"

	"vpngate-export/internal/netx"
)

// Dev 是 WARP 网卡名，MTU 是它的 MTU。
const (
	Dev = "warp"
	MTU = 1280
)

// 端点按"端口 × 地址"轮换。单个组合约有两成概率无回应（2026-12 实测 65 次成功 51 次），换一个通常立即成功。
var (
	ports  = []string{"2408", "500", "1701", "4500"}
	hosts6 = []string{"2606:4700:d0::a29f:c001", "2606:4700:d1::a29f:c001"}
	hosts4 = []string{"162.159.192.1", "162.159.195.1"}
)

// Link 是 WARP 底层通路：只接管容器自身的 IPv4 默认路由，IPv6 保持原样。
type Link struct {
	Dir  string // 账号保存目录
	dev  *device.Device
	next int      // 下次从哪个端点开始（上次成功的优先）
	undo []string // 拆除时执行的 ip 命令
}

type stored struct {
	PrivateKey string   `json:"private_key"`
	Account    *Account `json:"account"`
}

func (l *Link) account(force bool) (stored, error) {
	path := filepath.Join(l.Dir, "warp_account.json")
	var s stored
	if raw, err := os.ReadFile(path); err == nil && !force {
		if json.Unmarshal(raw, &s) == nil && s.Account != nil && s.PrivateKey != "" {
			return s, nil
		}
		log.Printf("WARP 账号文件损坏，重新注册")
	}
	k, err := NewKeys()
	if err != nil {
		return s, err
	}
	a, err := Register(netx.Client("", 25*time.Second), k.Public)
	if err != nil {
		return s, fmt.Errorf("注册 WARP: %w", err)
	}
	s = stored{k.Private, a}
	raw, _ := json.MarshalIndent(s, "", " ")
	return s, os.WriteFile(path, raw, 0o600)
}

// Up 建立 WARP。已有账号的全部端点都无回应时，重新注册一次再试。
func (l *Link) Up(ctx context.Context) error {
	l.Down()
	var eps []string
	v6, v4 := netx.Reachable("tcp6"), netx.Reachable("tcp4")
	for _, p := range ports {
		if v6 {
			for _, h := range hosts6 {
				eps = append(eps, net.JoinHostPort(h, p))
			}
		}
		if v4 {
			for _, h := range hosts4 {
				eps = append(eps, net.JoinHostPort(h, p))
			}
		}
	}
	if len(eps) == 0 {
		return fmt.Errorf("IPv4 与 IPv6 都不通，无法建立 WARP")
	}
	for _, force := range []bool{false, true} {
		s, err := l.account(force)
		if err != nil {
			return err
		}
		for i := range eps {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			n := (l.next + i) % len(eps)
			ok, err := l.try(s, eps[n])
			if err != nil {
				l.Down()
				return err
			}
			if ok {
				l.next = n
				log.Printf("WARP 握手成功（端点 %s，第 %d 次尝试）", eps[n], i+1)
				return nil
			}
			l.Down()
		}
		log.Printf("WARP 全部 %d 个端点无回应", len(eps))
	}
	return fmt.Errorf("WARP 握手失败")
}

// try 用一个端点握手并接管默认路由。返回 (false, nil) 表示无回应，可换端点。
func (l *Link) try(s stored, ep string) (bool, error) {
	peer := peerPubKey
	if p := s.Account.Config.Peers; len(p) > 0 && p[0].PublicKey != "" {
		peer = p[0].PublicKey
	}
	priv, err := HexKey(s.PrivateKey)
	if err != nil {
		return false, err
	}
	pub, err := HexKey(peer)
	if err != nil {
		return false, err
	}
	exec.Command("ip", "link", "del", Dev).Run() // 上次异常退出的残留
	td, err := tun.CreateTUN(Dev, MTU)
	if err != nil {
		return false, fmt.Errorf("创建 %s: %w", Dev, err)
	}
	l.dev = device.NewDevice(td, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "warp: "))
	if err := l.dev.IpcSet(fmt.Sprintf("private_key=%s\npublic_key=%s\nendpoint=%s\npersistent_keepalive_interval=25\nallowed_ip=0.0.0.0/0\n", priv, pub, ep)); err != nil {
		return false, err
	}
	if err := l.dev.Up(); err != nil {
		return false, err
	}
	for _, c := range []string{"addr add " + s.Account.Config.Interface.Addresses.V4 + "/32 dev " + Dev, "link set " + Dev + " up"} {
		if err := netx.IP(c); err != nil {
			return false, err
		}
	}
	if !l.waitHandshake(3 * time.Second) {
		return false, nil
	}
	return true, l.takeover(ep)
}

func (l *Link) waitHandshake(d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		state, _ := l.dev.IpcGet()
		for _, line := range strings.Split(state, "\n") {
			if v, ok := strings.CutPrefix(line, "last_handshake_time_sec="); ok && v != "0" {
				return true
			}
		}
	}
	return false
}

// takeover 把 IPv4 默认路由指向 WARP。端点是 IPv4 时必须先加例外路由，否则握手包会绕回 WARP 形成环路。
func (l *Link) takeover(ep string) error {
	out, _ := exec.Command("ip", "-4", "route", "show", "default").Output()
	orig, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	orig = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(orig), "linkdown"))
	host, _, _ := net.SplitHostPort(ep)
	if net.ParseIP(host).To4() != nil {
		if orig == "" {
			return fmt.Errorf("没有到端点 %s 的 IPv4 路由", host)
		}
		if err := netx.IP("route replace " + host + "/32 " + strings.TrimPrefix(orig, "default ")); err != nil {
			return err
		}
		l.undo = append(l.undo, "route del "+host+"/32")
	}
	if orig != "" {
		l.undo = append(l.undo, "route replace "+orig)
	} else {
		l.undo = append(l.undo, "route del default dev "+Dev)
	}
	return netx.IP("route replace default dev " + Dev)
}

// Down 关闭 WARP 并还原默认路由。可重复调用。
func (l *Link) Down() {
	for _, c := range l.undo {
		netx.IP(c)
	}
	l.undo = nil
	if l.dev != nil {
		l.dev.Close()
		l.dev = nil
	}
}

// Check 经 WARP 网卡请求 trace，确认它真的在转发流量。
func (l *Link) Check() error {
	if l.dev == nil {
		return fmt.Errorf("WARP 未建立")
	}
	body, err := netx.Get(Dev, "http://1.1.1.1/cdn-cgi/trace", 8*time.Second)
	if err != nil {
		return err
	}
	if !strings.Contains(body, "warp=on") && !strings.Contains(body, "warp=plus") {
		return fmt.Errorf("trace 显示未经过 WARP")
	}
	return nil
}
