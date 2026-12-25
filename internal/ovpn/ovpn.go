// Package ovpn 由 VPNGate 列表里的条目生成 OpenVPN 配置，并管理 openvpn 进程。
//
// 列表经明文 HTTP 下载，内容不可信：.ovpn 里的 up / plugin 等指令能以 root 执行任意代码。
// 所以这里不修补原文件，只提取 remote、proto 与三段证书，其余全部由本程序生成。
package ovpn

import (
	"fmt"
	"io"
	"net"
	"net/netip"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	reRemote = regexp.MustCompile(`(?m)^\s*remote\s+(\S+)\s+(\d+)`)
	reProto  = regexp.MustCompile(`(?m)^\s*proto\s+(tcp|udp)`)
	rePEM    = regexp.MustCompile(`^[A-Za-z0-9+/=\s-]+$`)
	blocks   = []string{"ca", "cert", "key"}
)

// Build 返回可安全交给 openvpn 的配置；字段缺失、地址不是公网 IPv4 或证书段含异常字符时报错。
func Build(raw, dev string) (string, error) {
	raw = strings.ReplaceAll(raw, "\r", "")
	rm, pr := reRemote.FindStringSubmatch(raw), reProto.FindStringSubmatch(raw)
	if rm == nil || pr == nil {
		return "", fmt.Errorf("缺少 remote 或 proto")
	}
	ip, err := netip.ParseAddr(rm[1])
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return "", fmt.Errorf("remote 不是公网 IPv4: %q", rm[1])
	}
	port, err := strconv.Atoi(rm[2])
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("端口无效: %q", rm[2])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "client\ndev %s\ndev-type tun\nproto %s\nremote %s %d\n", dev, pr[1], ip, port)
	b.WriteString("nobind\nroute-nopull\nscript-security 1\nauth SHA1\n" +
		"data-ciphers AES-256-GCM:AES-128-GCM:AES-128-CBC\ndata-ciphers-fallback AES-128-CBC\n" +
		"connect-timeout 15\nconnect-retry-max 1\nping 10\nping-exit 60\nverb 3\n")
	for _, t := range blocks {
		_, rest, ok1 := strings.Cut(raw, "<"+t+">")
		body, _, ok2 := strings.Cut(rest, "</"+t+">")
		if !ok1 || !ok2 || !rePEM.MatchString(body) {
			return "", fmt.Errorf("<%s> 缺失或含异常字符", t)
		}
		fmt.Fprintf(&b, "<%s>\n%s\n</%s>\n", t, strings.TrimSpace(body), t)
	}
	return b.String(), nil
}

// Proc 是一个 openvpn 子进程。
type Proc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// Start 启动 openvpn；本进程退出时内核会一并结束它。
func Start(cfgPath string, logw io.Writer) (*Proc, error) {
	cmd := exec.Command("openvpn", "--config", cfgPath)
	cmd.Stdout, cmd.Stderr = logw, logw
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Proc{cmd: cmd, done: make(chan struct{})}
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
}

// Done 在进程退出后关闭。
func (p *Proc) Done() <-chan struct{} { return p.done }

// Stop 先 SIGTERM，5 秒后 SIGKILL。对 nil 安全。
func (p *Proc) Stop() {
	if p == nil {
		return
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		p.cmd.Process.Kill()
		<-p.done
	}
}

// WaitUp 等待 dev 拿到 IPv4 地址；openvpn 提前退出时立即返回，不必等满超时。
func (p *Proc) WaitUp(dev string, timeout time.Duration) error {
	deadline := time.After(timeout)
	for {
		if ifi, err := net.InterfaceByName(dev); err == nil && ifi.Flags&net.FlagUp != 0 {
			addrs, _ := ifi.Addrs()
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
					return nil
				}
			}
		}
		select {
		case <-p.done:
			return fmt.Errorf("openvpn 已退出")
		case <-deadline:
			return fmt.Errorf("%v 内未建立隧道", timeout)
		case <-time.After(300 * time.Millisecond):
		}
	}
}
