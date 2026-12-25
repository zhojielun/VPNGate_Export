package vpngate

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadListFreshCacheSkipsNetwork(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write([]byte("net"))
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "list.csv")
	os.WriteFile(cache, []byte("cached"), 0o644)
	raw, src, err := LoadList(srv.URL, nil, cache, time.Hour, time.Now())
	if err != nil || src != SourceCache || string(raw) != "cached" || hits != 0 {
		t.Fatalf("raw=%q src=%s err=%v hits=%d", raw, src, err, hits)
	}
}

func TestLoadListExpiredCacheRefetchesAndWrites(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("fresh"))
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "list.csv")
	os.WriteFile(cache, []byte("old"), 0o644)
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(cache, old, old)
	raw, src, err := LoadList(srv.URL, nil, cache, time.Hour, time.Now())
	if err != nil || src != SourceNetwork || string(raw) != "fresh" {
		t.Fatalf("raw=%q src=%s err=%v", raw, src, err)
	}
	disk, _ := os.ReadFile(cache)
	if string(disk) != "fresh" {
		t.Fatalf("缓存未更新: %q", disk)
	}
}

func TestLoadListFallsBackToStaleCacheOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "list.csv")
	os.WriteFile(cache, []byte("stale"), 0o644)
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(cache, old, old)
	raw, src, err := LoadList(srv.URL, nil, cache, time.Hour, time.Now())
	if err != nil || src != SourceStaleCache || string(raw) != "stale" {
		t.Fatalf("raw=%q src=%s err=%v", raw, src, err)
	}
}

func TestLoadListNoCacheFailureIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "list.csv")
	if _, _, err := LoadList(srv.URL, nil, cache, time.Hour, time.Now()); err == nil {
		t.Fatal("无缓存且拉取失败必须报错")
	}
}

func TestLoadListTTLZeroNeverFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "list.csv")
	os.WriteFile(cache, []byte("x"), 0o644)
	if _, _, err := LoadList(srv.URL, nil, cache, 0, time.Now()); err == nil {
		t.Fatal("ttl=0 时不应回退到缓存")
	}
}
