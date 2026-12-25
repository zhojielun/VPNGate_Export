// Package vpngate 拉取 VPNGate 服务器列表并筛选成候选池。
// 排序规则与 旧 shell 版的 fetch_server_pool 一致：TCP 优先，其次速度降序、延迟升序。
package vpngate

import (
	"encoding/base64"
	"encoding/csv"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const DefaultAPI = "http://www.vpngate.net/api/iphone/"

// Server 是候选池里的一台 VPNGate 服务器。
type Server struct {
	Host    string // HostName 列
	Country string // CountryShort
	Proto   string // tcp / udp（由 .ovpn 内容决定）
	Speed   int64
	Ping    int
	OVPN    string // 解码后的 OpenVPN 配置
}

// Fetch 下载列表 CSV（官方接口很慢，实测 35 秒以上，所以给 90 秒；有大小上限，防止异常响应撑爆内存）。
func Fetch(url string, transport http.RoundTripper) ([]byte, error) {
	cli := &http.Client{Timeout: 90 * time.Second, Transport: transport}
	resp, err := cli.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

// Parse 解析 CSV，按地区过滤（ALL 表示不过滤），按排序规则截断到 max 条。
func Parse(raw []byte, country string, max int) []Server {
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	text = strings.TrimPrefix(text, "\ufeff")
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "*") || strings.TrimSpace(l) == "" {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) < 2 {
		return nil
	}
	lines[0] = strings.TrimPrefix(lines[0], "#") // 表头以 #HostName 开头
	r := csv.NewReader(strings.NewReader(strings.Join(lines, "\n")))
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil || len(recs) < 2 {
		return nil
	}
	hdr := recs[0]
	col := map[string]int{}
	b64col := -1
	for i, h := range hdr {
		name := strings.TrimSpace(h)
		col[name] = i
		if strings.Contains(name, "Base64") {
			b64col = i
		}
	}
	if b64col < 0 {
		return nil
	}
	country = strings.ToUpper(country)
	var out []Server
	for _, rec := range recs[1:] {
		get := func(name string) string {
			i, ok := col[name]
			if !ok || i >= len(rec) {
				return ""
			}
			return strings.TrimSpace(rec[i])
		}
		cc := strings.ToUpper(get("CountryShort"))
		if country != "ALL" && cc != country {
			continue
		}
		if b64col >= len(rec) {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rec[b64col]))
		if err != nil || len(decoded) == 0 {
			continue
		}
		ovpn := string(decoded)
		proto := "udp"
		if strings.Contains(strings.ToLower(ovpn), "proto tcp") {
			proto = "tcp"
		}
		speed, _ := strconv.ParseInt(get("Speed"), 10, 64)
		ping, err := strconv.Atoi(get("Ping"))
		if err != nil || ping == 0 {
			ping = 9999
		}
		out = append(out, Server{Host: get("HostName"), Country: cc, Proto: proto, Speed: speed, Ping: ping, OVPN: ovpn})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Proto == "tcp") != (b.Proto == "tcp") {
			return a.Proto == "tcp"
		}
		if a.Speed != b.Speed {
			return a.Speed > b.Speed
		}
		return a.Ping < b.Ping
	})
	if max > 0 && len(out) > max {
		out = out[:max]
	}
	return out
}

// Order 为连接尝试打乱顺序：同一协议组内随机，TCP 组仍排在 UDP 组之前。
func Order(servers []Server) []Server {
	var tcp, udp []Server
	for _, s := range servers {
		if s.Proto == "tcp" {
			tcp = append(tcp, s)
		} else {
			udp = append(udp, s)
		}
	}
	rand.Shuffle(len(tcp), func(i, j int) { tcp[i], tcp[j] = tcp[j], tcp[i] })
	rand.Shuffle(len(udp), func(i, j int) { udp[i], udp[j] = udp[j], udp[i] })
	return append(tcp, udp...)
}
