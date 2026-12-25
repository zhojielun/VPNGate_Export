// Package netx 提供可绑定网卡、不依赖 /etc/resolv.conf 的 HTTP 客户端，以及执行 ip / nft 的小工具。
// 解析与连接都是并发竞速：同一份代码在纯 IPv4、纯 IPv6、双栈环境都能用，不必先判断地址族。
package netx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

var (
	dns4 = []string{"1.1.1.1:53", "8.8.8.8:53"}
	dns6 = []string{"[2606:4700:4700::1111]:53", "[2001:4860:4860::8888]:53"}
)

// Dialer 返回绑定到 dev（SO_BINDTODEVICE）的拨号器；dev 为空则不绑定。
func Dialer(dev string, timeout time.Duration) *net.Dialer {
	d := &net.Dialer{Timeout: timeout}
	if dev != "" {
		d.Control = func(_, _ string, c syscall.RawConn) error {
			var serr error
			if err := c.Control(func(fd uintptr) {
				serr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, dev)
			}); err != nil {
				return err
			}
			return serr
		}
	}
	return d
}

// race 并发执行 fns，返回第一个成功的结果；全部失败时返回合并后的错误。
// 晚到的成功结果交给 discard（可为 nil）清理。
func race[T any](ctx context.Context, discard func(T), fns ...func(context.Context) (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	var zero T
	ch := make(chan result, len(fns))
	for _, f := range fns {
		go func() {
			v, err := f(ctx)
			ch <- result{v, err}
		}()
	}
	var errs []error
	for i := range fns {
		r := <-ch
		if r.err != nil {
			errs = append(errs, r.err)
			continue
		}
		if rest := len(fns) - i - 1; rest > 0 && discard != nil {
			go func() {
				for range rest {
					if r := <-ch; r.err == nil {
						discard(r.v)
					}
				}
			}()
		}
		return r.v, nil
	}
	return zero, errors.Join(errs...)
}

// lookup 向多个公共解析器并发查询。绑定隧道时只用 v4（VPNGate 隧道不承载 v6），也绝不退回系统解析器。
func lookup(ctx context.Context, dev, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	servers, network := append(append([]string{}, dns6...), dns4...), "ip"
	if dev != "" {
		servers, network = dns4, "ip4"
	}
	var fns []func(context.Context) ([]netip.Addr, error)
	for _, s := range servers {
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, proto, _ string) (net.Conn, error) {
			return Dialer(dev, 4*time.Second).DialContext(ctx, proto, s)
		}}
		fns = append(fns, func(ctx context.Context) ([]netip.Addr, error) { return r.LookupNetIP(ctx, network, host) })
	}
	if dev == "" {
		fns = append(fns, func(ctx context.Context) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, network, host)
		})
	}
	return race(ctx, nil, fns...)
}

// Client 返回不复用连接的 HTTP 客户端：底层通路会被拆除重建，复用的旧连接会静默失效。
func Client(dev string, timeout time.Duration) *http.Client {
	dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := lookup(ctx, dev, host)
		if err != nil {
			return nil, fmt.Errorf("解析 %s: %w", host, err)
		}
		var fns []func(context.Context) (net.Conn, error)
		for _, ip := range ips[:min(len(ips), 6)] {
			fns = append(fns, func(ctx context.Context) (net.Conn, error) {
				return Dialer(dev, 10*time.Second).DialContext(ctx, "tcp", net.JoinHostPort(ip.Unmap().String(), port))
			})
		}
		return race(ctx, func(c net.Conn) { c.Close() }, fns...)
	}
	return &http.Client{Timeout: timeout, Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
}

// Get 请求 url 并返回响应体（最多 4 KB）。
func Get(dev, url string, timeout time.Duration) (string, error) {
	resp, err := Client(dev, timeout).Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return strings.TrimSpace(string(body)), err
}

// ExitIP 经 dev 请求 IP 回显服务。依次尝试多个地址，避免单个服务故障被误判为隧道断开。
func ExitIP(dev string, urls []string) (string, error) {
	var errs []error
	for _, u := range urls {
		body, err := Get(dev, u, 12*time.Second)
		if err == nil {
			if a, perr := netip.ParseAddr(body); perr == nil && a.Is4() {
				return body, nil
			}
			err = fmt.Errorf("%s 响应异常", u)
		}
		errs = append(errs, err)
	}
	return "", errors.Join(errs...)
}

// Reachable 报告能否经指定地址族（tcp4 / tcp6）连到公网。
func Reachable(network string) bool {
	hosts := []string{"1.1.1.1:443", "8.8.8.8:443"}
	if network == "tcp6" {
		hosts = []string{"[2606:4700:4700::1111]:443", "[2001:4860:4860::8888]:443"}
	}
	var fns []func(context.Context) (net.Conn, error)
	for _, h := range hosts {
		fns = append(fns, func(ctx context.Context) (net.Conn, error) {
			return Dialer("", 4*time.Second).DialContext(ctx, network, h)
		})
	}
	c, err := race(context.Background(), func(c net.Conn) { c.Close() }, fns...)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Run 执行命令，失败时把输出带进错误。
func Run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// IP 执行 ip 命令（参数按空格切分）。
func IP(args string) error { return Run("ip", strings.Fields(args)...) }

// NFT 以一个事务加载规则集：要么全部生效，要么保持原样。
func NFT(rules string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nft: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
