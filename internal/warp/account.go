// Package warp 注册 Cloudflare WARP 账号，并用用户态 WireGuard 建立只承载 IPv4 的底层通路。
package warp

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

const (
	apiBase    = "https://api.cloudflareclient.com/v0a2158"
	peerPubKey = "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=" // 账号下发缺失时的兜底
)

// ErrRateLimited 表示 Cloudflare 限制了注册频率：频繁重试只会延长限制，调用方应等待几分钟。
var ErrRateLimited = errors.New("Cloudflare 限制了注册频率（429）")

// Account 是注册返回并落盘的账号信息。
type Account struct {
	ID     string `json:"id"`
	Token  string `json:"token"`
	Config struct {
		ClientID  string `json:"client_id"`
		Interface struct {
			Addresses struct {
				V4 string `json:"v4"`
				V6 string `json:"v6"`
			} `json:"addresses"`
		} `json:"interface"`
		Peers []struct {
			PublicKey string `json:"public_key"`
			Endpoint  struct {
				Host string `json:"host"`
				V4   string `json:"v4"`
			} `json:"endpoint"`
		} `json:"peers"`
	} `json:"config"`
}

// Keys 是本地 WireGuard 密钥对（base64）。
type Keys struct {
	Private string
	Public  string
}

// NewKeys 生成 X25519 密钥对（与 wg genkey / wg pubkey 等价）。
func NewKeys() (Keys, error) {
	priv := make([]byte, 32)
	if _, err := rand.Read(priv); err != nil {
		return Keys{}, err
	}
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return Keys{}, err
	}
	b64 := base64.StdEncoding
	return Keys{Private: b64.EncodeToString(priv), Public: b64.EncodeToString(k.PublicKey().Bytes())}, nil
}

// Register 向 Cloudflare 注册新设备。Cloudflare 偶尔限流（1015），调用方可重试。
func Register(client *http.Client, pub string) (*Account, error) {
	installID := randomAlnum(22)
	payload := map[string]any{
		"key":           pub,
		"install_id":    installID,
		"fcm_token":     installID + ":APA91b" + strings.Repeat("A", 134),
		"tos":           time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"model":         "PC",
		"serial_number": installID,
		"locale":        "zh_CN",
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, apiBase+"/reg", bytes.NewReader(body))
	setHeaders(req, "")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, ErrRateLimited
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("注册失败 HTTP %d: %s", resp.StatusCode, truncate(raw, 200))
	}
	var acct Account
	if err := json.Unmarshal(raw, &acct); err != nil || acct.ID == "" {
		return nil, fmt.Errorf("注册响应无效: %s", truncate(raw, 200))
	}
	return &acct, nil
}

// HexKey 把 base64 密钥转成 UAPI 需要的 hex 形式。
func HexKey(b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) != 32 {
		return "", fmt.Errorf("密钥无效")
	}
	return hex.EncodeToString(raw), nil
}

func setHeaders(req *http.Request, token string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "okhttp/3.12.1")
	req.Header.Set("CF-Client-Version", "a-6.10-2158")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func randomAlnum(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	out := make([]byte, n)
	for i := range out {
		v, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		out[i] = chars[v.Int64()]
	}
	return string(out)
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n])
	}
	return string(b)
}
