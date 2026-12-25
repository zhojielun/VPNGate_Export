// Package backoff 计算重连等待时间：指数退避，封顶，再加抖动（避免多个节点同步重试）。
package backoff

import (
	"math/rand"
	"time"
)

// Delay 返回第 attempt 次连续失败后的等待时间（attempt 从 0 开始）：
// base * 2^attempt，不超过 max；随后乘以 [0.75, 1.25) 的随机抖动。rnd 为 nil 时用 math/rand。
func Delay(attempt int, base, max time.Duration, rnd func() float64) time.Duration {
	if rnd == nil {
		rnd = rand.Float64
	}
	d := base
	for i := 0; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	j := 0.75 + 0.5*rnd()
	return time.Duration(float64(d) * j)
}
