// vpngate-export 让整台服务器的 IPv4 出站走 VPNGate，支持纯 IPv4、纯 IPv6 与双栈宿主。
//
//	容器内：gateway（默认）| healthcheck | newip
//	宿主机：up | confirm | down | status
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vpngate-export/internal/gateway"
	"vpngate-export/internal/host"
	"vpngate-export/internal/vpngate"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig() (gateway.Config, error) {
	c := gateway.Config{
		Country:   strings.ToUpper(env("COUNTRY", "ALL")),
		Underlay:  strings.ToLower(env("UNDERLAY", "auto")),
		LAN:       env("LAN_DEV", "eth0"),
		WorkDir:   workDir(),
		APIURL:    env("VPNGATE_API_URL", vpngate.DefaultAPI),
		SpeedURL:  env("SPEED_TEST_URL", "https://speed.cloudflare.com/__down?bytes=1000000"),
		CheckURLs: strings.Split(env("CHECK_URLS", "https://api.ipify.org,https://ipv4.icanhazip.com"), ","),
	}
	if c.SpeedURL == "none" {
		c.SpeedURL = ""
	}
	switch c.Underlay {
	case "auto", "native", "warp":
	default:
		return c, fmt.Errorf("UNDERLAY=%q 无效（auto|native|warp）", c.Underlay)
	}
	if _, err := net.InterfaceByName(c.LAN); err != nil {
		return c, fmt.Errorf("LAN_DEV=%s: %w", c.LAN, err)
	}
	var err error
	if c.MaxServers, err = strconv.Atoi(env("MAX_SERVERS", "200")); err != nil {
		return c, fmt.Errorf("MAX_SERVERS: %w", err)
	}
	ttl, err := strconv.Atoi(env("LIST_CACHE_TTL", "3600"))
	c.ListTTL = time.Duration(ttl) * time.Second
	return c, err
}

func workDir() string { return env("WORK_DIR", "/data") }

func main() {
	cmd, args := "gateway", os.Args[1:]
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if err := run(cmd, args); err != nil {
		log.Fatal(err)
	}
}

func run(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	gw := fs.String("gateway", "172.31.250.2", "网关容器的 IPv4 地址")
	if d := os.Getenv("VGE_STATE_DIR"); d != "" {
		host.StateDir = d
	}
	switch cmd {
	case "gateway":
		c, err := loadConfig()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return gateway.Run(ctx, c)
	case "healthcheck":
		resp, err := (&http.Client{Timeout: 4 * time.Second}).Get("http://127.0.0.1:9100/healthz")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		io.Copy(os.Stdout, resp.Body)
		if resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return nil
	case "newip":
		c := http.Client{Timeout: 8 * time.Minute, Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return net.Dial("unix", gateway.SocketPath(workDir()))
		}}}
		resp, err := c.Post("http://gateway/newip", "", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		msg, _ := io.ReadAll(resp.Body)
		fmt.Print(string(msg))
		if !strings.HasPrefix(string(msg), "ok ") {
			os.Exit(1)
		}
		return nil
	case "up":
		o := host.Options{}
		fs.DurationVar(&o.Rollback, "rollback", 3*time.Minute, "未 confirm 时自动还原的时间，0 关闭")
		fs.DurationVar(&o.Wait, "wait", 0, "等待网关就绪的最长时间")
		fs.BoolVar(&o.NoGAI, "no-prefer-v4", false, "不修改 /etc/gai.conf")
		fs.Parse(args)
		o.Gateway = *gw
		return host.Up(o)
	case "confirm":
		boot := fs.Bool("boot", false, "同时设为开机自启")
		fs.Parse(args)
		return host.Confirm(*gw, *boot)
	case "down":
		host.Down()
		fmt.Println("已还原")
		return nil
	case "status":
		fs.Parse(args)
		host.PrintStatus(*gw)
		return nil
	case "rollback-wait":
		if len(args) != 2 {
			return fmt.Errorf("内部命令")
		}
		d, err := time.ParseDuration(args[0])
		if err != nil {
			return err
		}
		host.RollbackWait(d, args[1])
		return nil
	}
	return fmt.Errorf("未知命令 %q（gateway|healthcheck|newip|up|confirm|down|status）", cmd)
}
