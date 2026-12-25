// Package gateway 是容器内的主循环：底层通路（原生 IPv4 或 WARP）→ OpenVPN 隧道 → 转发宿主流量。
package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"vpngate-export/internal/backoff"
	"vpngate-export/internal/netx"
	"vpngate-export/internal/ovpn"
	"vpngate-export/internal/score"
	"vpngate-export/internal/vpngate"
	"vpngate-export/internal/warp"
)

const (
	underlayAuto   = "auto"
	underlayNative = "native"
	underlayWARP   = "warp"

	heartbeat  = 20 * time.Second
	tryPerRun  = 6         // 每轮最多尝试的服务器数；之后重新检查底层通路
	excludeFor = time.Hour // 换 IP 后，旧服务器在这段时间内不再使用
)

var errSameIP = errors.New("出口 IP 未变化")

// Config 全部来自环境变量，默认值见 cmd/vpngate-export。
type Config struct {
	Country, Underlay, LAN, WorkDir, APIURL, SpeedURL string
	CheckURLs                                         []string
	MaxServers                                        int
	ListTTL                                           time.Duration
}

type gw struct {
	Config
	warp     warp.Link
	underlay string // 当前实际使用的底层通路；空 = 未就绪
	vpn      *ovpn.Proc
	book     *score.Book
	pool     []vpngate.Server
	cur      vpngate.Server
	exitIP   string
	avoidIP  string
	excluded map[string]time.Time
	st       *status
}

// Run 运行网关直到 ctx 取消。除 HTTP 服务外都在这一个 goroutine 里执行，gw 的字段不加锁。
func Run(ctx context.Context, c Config) error {
	if err := os.MkdirAll(c.WorkDir, 0o755); err != nil {
		return err
	}
	book, err := score.Open(filepath.Join(c.WorkDir, "server_scores.json"))
	if err != nil {
		log.Printf("警告: %v", err)
	}
	g := &gw{Config: c, book: book, excluded: map[string]time.Time{}, st: &status{}}
	g.warp.Dir = c.WorkDir
	if err := setupNet(c.LAN); err != nil {
		return err
	}
	defer func() { g.drop(); g.warp.Down() }()
	newip, err := g.st.serve(ctx, c.WorkDir)
	if err != nil {
		return err
	}
	log.Printf("断线拦截已生效，开始建立出口（地区 %s，底层 %s）", c.Country, c.Underlay)

	limited := 0 // 连续被 Cloudflare 限流的次数
	for fails := 0; ctx.Err() == nil; {
		err := g.ensureUnderlay(ctx)
		if err == nil {
			err = g.connectNext(ctx)
		}
		if err == nil {
			up := time.Now()
			err = g.watch(ctx, newip)
			g.drop()
			if time.Since(up) > 2*time.Minute {
				fails = 0
			}
		}
		if ctx.Err() != nil {
			break
		}
		wait := backoff.Delay(fails, 5*time.Second, 5*time.Minute, nil)
		if errors.Is(err, warp.ErrRateLimited) {
			wait = backoff.Delay(limited, 5*time.Minute, 40*time.Minute, nil)
			limited++
		} else {
			limited = 0
		}
		fails++
		log.Printf("出口不可用: %v；%v 后重试", err, wait.Round(time.Second))
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	log.Printf("正在退出")
	return nil
}

// ensureUnderlay 确认底层通路可用。auto：能直连 IPv4 就用原生，否则用 WARP。
func (g *gw) ensureUnderlay(ctx context.Context) error {
	if g.underlay == underlayWARP {
		if err := g.warp.Check(); err == nil {
			return nil
		}
		log.Printf("WARP 已失效，重新建立")
		g.underlay = ""
		g.warp.Down()
	}
	if g.Underlay != underlayWARP {
		if netx.Reachable("tcp4") {
			if g.underlay != underlayNative {
				log.Printf("底层通路：原生 IPv4")
			}
			g.underlay = underlayNative
			return nil
		}
		g.underlay = ""
		if g.Underlay == underlayNative {
			return fmt.Errorf("原生 IPv4 不通（UNDERLAY=native）")
		}
	}
	if err := g.warp.Up(ctx); err != nil {
		return err
	}
	if err := g.warp.Check(); err != nil {
		g.warp.Down()
		return fmt.Errorf("WARP 握手成功但不通: %w", err)
	}
	g.underlay = underlayWARP
	log.Printf("底层通路：WARP")
	return nil
}

// refresh 重新取列表并排序：TCP 优先，同协议内按历史评分。
func (g *gw) refresh() error {
	hc := netx.Client("", 0)
	raw, src, err := vpngate.LoadList(g.APIURL, hc.Transport, filepath.Join(g.WorkDir, "vpngate_raw.csv"), g.ListTTL, time.Now())
	if err != nil {
		return fmt.Errorf("拉取 VPNGate 列表: %w", err)
	}
	pool := vpngate.Order(vpngate.Parse(raw, g.Country, g.MaxServers))
	if len(pool) == 0 {
		return fmt.Errorf("地区 %s 没有可用服务器", g.Country)
	}
	sort.SliceStable(pool, func(i, j int) bool {
		if pool[i].Proto != pool[j].Proto {
			return pool[i].Proto == "tcp"
		}
		return g.book.Score(pool[i].Host) > g.book.Score(pool[j].Host)
	})
	g.pool = pool
	log.Printf("候选服务器 %d 台（列表来源 %s）", len(pool), src)
	return nil
}

func (g *gw) connectNext(ctx context.Context) error {
	for tries := 0; tries < tryPerRun; {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(g.pool) == 0 {
			if err := g.refresh(); err != nil {
				return err
			}
		}
		s := g.pool[0]
		g.pool = g.pool[1:]
		if time.Now().Before(g.excluded[s.Host]) {
			if len(g.pool) == 0 {
				return fmt.Errorf("候选服务器都在排除期内")
			}
			continue
		}
		tries++
		log.Printf("尝试 %s（%s，%s，评分 %.0f）", s.Host, s.Country, s.Proto, g.book.Score(s.Host))
		err := g.connect(s)
		if err == nil {
			return nil
		}
		log.Printf("  失败: %v", err)
		g.drop()
		if !errors.Is(err, errSameIP) {
			g.book.Failure(s.Host)
		}
	}
	return fmt.Errorf("连续 %d 台服务器都失败", tryPerRun)
}

// connect 连接一台服务器；只有出口探测通过后才放行转发流量。
func (g *gw) connect(s vpngate.Server) error {
	t0 := time.Now()
	conf, err := ovpn.Build(s.OVPN, tunDev)
	if err != nil {
		return err
	}
	path := filepath.Join(g.WorkDir, "current.ovpn")
	if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
		return err
	}
	if g.vpn, err = ovpn.Start(path, prefixLog("[openvpn] ")); err != nil {
		return err
	}
	if err := g.vpn.WaitUp(tunDev, 25*time.Second); err != nil {
		return err
	}
	ip, err := netx.ExitIP(tunDev, g.CheckURLs)
	if err != nil {
		return fmt.Errorf("出口探测: %w", err)
	}
	if ip == g.avoidIP {
		return errSameIP
	}
	if err := openForward(g.LAN, tunMTU(g.underlay)); err != nil {
		return err
	}
	took := time.Since(t0)
	g.cur, g.exitIP = s, ip
	g.publish(true)
	log.Printf("已连接 %s（%s），出口 IP %s，耗时 %v", s.Host, s.Country, ip, took.Round(time.Second))
	g.book.Success(s.Host, took, g.speed())
	return nil
}

// speed 经隧道下载约 1 MB 估算 Mbps，仅用于评分；失败返回 0。
func (g *gw) speed() float64 {
	if g.SpeedURL == "" {
		return 0
	}
	t0 := time.Now()
	resp, err := netx.Client(tunDev, 15*time.Second).Get(g.SpeedURL)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK || n == 0 {
		return 0
	}
	mbps := float64(n) * 8 / time.Since(t0).Seconds() / 1e6
	log.Printf("测速 %.1f Mbps", mbps)
	return mbps
}

// watch 监视隧道：openvpn 退出立即返回，出口连续两次探测失败返回，收到换 IP 请求则原地更换。
func (g *gw) watch(ctx context.Context, newip <-chan chan string) error {
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for fails := 0; ; {
		select {
		case <-ctx.Done():
			return nil
		case <-g.vpn.Done():
			return fmt.Errorf("openvpn 已退出")
		case reply := <-newip:
			err := g.rotate(ctx)
			if err != nil {
				reply <- "fail " + err.Error()
				return err
			}
			reply <- "ok " + g.exitIP
			fails = 0
		case <-tick.C:
			ip, err := netx.ExitIP(tunDev, g.CheckURLs)
			if err != nil {
				fails++
				log.Printf("心跳失败（%d/2）: %v", fails, err)
				g.publish(false)
				if fails >= 2 {
					return fmt.Errorf("出口不通")
				}
				continue
			}
			fails = 0
			if ip != g.exitIP {
				log.Printf("出口 IP 变化：%s → %s", g.exitIP, ip)
				g.exitIP = ip
			}
			g.publish(true)
		}
	}
}

func (g *gw) rotate(ctx context.Context) error {
	log.Printf("换 IP：排除 %s（出口 %s）", g.cur.Host, g.exitIP)
	g.excluded[g.cur.Host] = time.Now().Add(excludeFor)
	g.avoidIP = g.exitIP
	defer func() { g.avoidIP = "" }()
	g.drop()
	return g.connectNext(ctx)
}

// drop 先切断转发再停隧道，保证中间没有泄漏窗口。
func (g *gw) drop() {
	closeForward()
	g.vpn.Stop()
	g.vpn = nil
	g.cur, g.exitIP = vpngate.Server{}, ""
	g.publish(false)
}

func (g *gw) publish(ready bool) {
	g.st.set(Status{Ready: ready, ExitIP: g.exitIP, Country: g.cur.Country, Server: g.cur.Host, Underlay: g.underlay})
}

type prefixLog string

func (p prefixLog) Write(b []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		log.Print(string(p), l)
	}
	return len(b), nil
}
