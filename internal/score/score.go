// Package score 记录每台 VPNGate 服务器的历史表现（成功/失败次数、连接耗时、测得的吞吐），
// 并给出 0–100 的质量分，供选服时优先尝试表现好的服务器。数据是节点私有的，持久化在工作目录。
package score

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

const alpha = 0.3 // 耗时与吞吐的 EWMA 平滑系数

// Rec 是单台服务器的记录。
type Rec struct {
	OK      int       `json:"ok"`
	Fail    int       `json:"fail"`
	ConnSec float64   `json:"conn_sec,omitempty"` // 连接耗时（秒，EWMA）
	Mbps    float64   `json:"mbps,omitempty"`     // 隧道内测得的下载吞吐（Mbps，EWMA）
	Updated time.Time `json:"updated"`
}

// Book 是持久化的记录表。所有方法并发安全。
type Book struct {
	mu   sync.Mutex
	path string
	recs map[string]*Rec
}

// Open 读取 path；文件不存在视为空表。文件损坏时返回错误（调用方可选择忽略并从空表开始）。
func Open(path string) (*Book, error) {
	b := &Book{path: path, recs: map[string]*Rec{}}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(raw, &b.recs); err != nil {
		b.recs = map[string]*Rec{}
		return b, fmt.Errorf("服务器评分文件损坏，已从空表开始: %w", err)
	}
	return b, nil
}

func (b *Book) rec(host string) *Rec {
	r := b.recs[host]
	if r == nil {
		r = &Rec{}
		b.recs[host] = r
	}
	return r
}

// Success 记录一次成功连接。connect 为连接耗时；mbps<=0 表示没有测速（不更新吞吐）。
func (b *Book) Success(host string, connect time.Duration, mbps float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.rec(host)
	r.OK++
	sec := connect.Seconds()
	if r.ConnSec == 0 {
		r.ConnSec = sec
	} else {
		r.ConnSec = alpha*sec + (1-alpha)*r.ConnSec
	}
	if mbps > 0 {
		if r.Mbps == 0 {
			r.Mbps = mbps
		} else {
			r.Mbps = alpha*mbps + (1-alpha)*r.Mbps
		}
	}
	r.Updated = time.Now()
	return b.saveLocked()
}

// Failure 记录一次失败（隧道建立或出口探测没通过）。
func (b *Book) Failure(host string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.rec(host)
	r.Fail++
	r.Updated = time.Now()
	return b.saveLocked()
}

// Score 返回质量分（0–100）。成功率用拉普拉斯平滑（未知服务器接近 50%）；
// 吞吐在 20 Mbps 封顶，耗时在 30 秒封顶；未测过的项取中性值。
func (b *Book) Score(host string) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.recs[host]
	if r == nil {
		r = &Rec{}
	}
	rate := (float64(r.OK) + 1) / (float64(r.OK+r.Fail) + 2)
	speed := 0.5
	if r.Mbps > 0 {
		speed = min(r.Mbps/20, 1)
	}
	conn := 0.5
	if r.ConnSec > 0 {
		conn = 1 - min(r.ConnSec, 30)/30
	}
	return 60*rate + 25*speed + 15*conn
}

// Snapshot 返回某台服务器记录的副本（测试与诊断用）。
func (b *Book) Snapshot(host string) (Rec, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.recs[host]
	if !ok {
		return Rec{}, false
	}
	return *r, true
}

// saveLocked 原子写入：临时文件 → rename。调用方持有 mu。
func (b *Book) saveLocked() error {
	if b.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(b.recs, "", " ")
	if err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, b.path)
}
