package vpngate

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// 列表来源。
const (
	SourceNetwork    = "network"     // 本次从网络拉取（已写入缓存）
	SourceCache      = "cache"       // 缓存仍在 TTL 内，未联网
	SourceStaleCache = "stale-cache" // 拉取失败，回退到过期的缓存
)

// LoadList 取得列表原始内容。
//   - ttl > 0 且缓存未过期：直接用缓存，不联网（重启、频繁重连都不会打扰 VPNGate）。
//   - 否则拉取；成功则覆盖缓存（临时文件 + rename）。
//   - 拉取失败：若还有旧缓存则回退使用（标记 stale-cache）；没有缓存则返回错误。
//   - ttl <= 0：每次都拉取，失败也不回退（保持旧行为，便于排查）。
func LoadList(url string, tr http.RoundTripper, cachePath string, ttl time.Duration, now time.Time) ([]byte, string, error) {
	if ttl > 0 {
		if st, err := os.Stat(cachePath); err == nil && now.Sub(st.ModTime()) < ttl {
			if raw, err := os.ReadFile(cachePath); err == nil && len(raw) > 0 {
				return raw, SourceCache, nil
			}
		}
	}
	raw, err := Fetch(url, tr)
	if err == nil && len(raw) > 0 {
		if ttl > 0 {
			writeCache(cachePath, raw) // 缓存写失败不影响本次使用
		}
		return raw, SourceNetwork, nil
	}
	if err == nil {
		err = fmt.Errorf("列表为空")
	}
	if ttl > 0 {
		if raw, rerr := os.ReadFile(cachePath); rerr == nil && len(raw) > 0 {
			return raw, SourceStaleCache, nil
		}
	}
	return nil, "", err
}

func writeCache(path string, raw []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	os.Rename(tmp, path)
}
