package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Status 是 /healthz 返回的内容，宿主机命令也用它判断网关是否就绪。
type Status struct {
	Ready    bool   `json:"ready"`
	ExitIP   string `json:"exit_ip"`
	Country  string `json:"country"`
	Server   string `json:"server"`
	Underlay string `json:"underlay"`
}

type status struct {
	mu sync.Mutex
	v  Status
}

func (s *status) set(v Status) { s.mu.Lock(); s.v = v; s.mu.Unlock() }

func (s *status) healthz(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	v := s.v
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !v.Ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(v)
}

// SocketPath 是换 IP 用的控制套接字，只能在容器内（docker exec）访问。
func SocketPath(workDir string) string { return filepath.Join(workDir, "control.sock") }

// serve 启动只读的 /healthz（TCP）与 /newip（unix 套接字），返回换 IP 请求的通道。
func (s *status) serve(ctx context.Context, workDir string) (<-chan chan string, error) {
	tcp, err := net.Listen("tcp", fmt.Sprintf(":%d", ctlPort))
	if err != nil {
		return nil, err
	}
	sock := SocketPath(workDir)
	os.Remove(sock)
	unix, err := net.Listen("unix", sock)
	if err != nil {
		tcp.Close()
		return nil, err
	}
	os.Chmod(sock, 0o600)
	pub, ctl := http.NewServeMux(), http.NewServeMux()
	pub.HandleFunc("GET /healthz", s.healthz)
	reqs := make(chan chan string)
	ctl.HandleFunc("POST /newip", func(w http.ResponseWriter, r *http.Request) {
		reply := make(chan string, 1)
		select {
		case reqs <- reply:
		case <-r.Context().Done():
			return
		case <-time.After(30 * time.Second):
			fmt.Fprintln(w, "fail 网关尚未连接，稍后再试")
			return
		}
		select {
		case msg := <-reply:
			fmt.Fprintln(w, msg)
		case <-ctx.Done():
		}
	})
	go http.Serve(tcp, pub)
	go http.Serve(unix, ctl)
	go func() { <-ctx.Done(); tcp.Close(); unix.Close() }()
	return reqs, nil
}
