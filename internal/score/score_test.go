package score

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUnknownServerIsNeutral(t *testing.T) {
	b, _ := Open("")
	// 60*0.5 + 25*0.5 + 15*0.5 = 50
	if got := b.Score("new"); got != 50 {
		t.Fatalf("未知服务器应为 50，got %v", got)
	}
}

func TestFailuresLowerScoreSuccessRaisesIt(t *testing.T) {
	b, _ := Open("")
	base := b.Score("h")
	b.Failure("h")
	b.Failure("h")
	bad := b.Score("h")
	if bad >= base {
		t.Fatalf("失败后分数应下降：%v -> %v", base, bad)
	}
	b.Success("h", 2*time.Second, 30)
	if b.Score("h") <= bad {
		t.Fatal("成功后分数应上升")
	}
}

func TestFastServerRanksAboveSlow(t *testing.T) {
	b, _ := Open("")
	b.Success("fast", 2*time.Second, 40)
	b.Success("slow", 25*time.Second, 0.5)
	if b.Score("fast") <= b.Score("slow") {
		t.Fatalf("快服务器应排在前面：fast=%v slow=%v", b.Score("fast"), b.Score("slow"))
	}
}

func TestScoreBounded(t *testing.T) {
	b, _ := Open("")
	for i := 0; i < 50; i++ {
		b.Success("x", 0, 1000)
	}
	if s := b.Score("x"); s < 0 || s > 100 {
		t.Fatalf("分数越界: %v", s)
	}
}

func TestPersistAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scores.json")
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	b.Success("h1", time.Second, 12)
	b.Failure("h2")
	b2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := b2.Snapshot("h1")
	if !ok || r.OK != 1 || r.Mbps != 12 {
		t.Fatalf("reload h1 = %+v ok=%v", r, ok)
	}
	r2, _ := b2.Snapshot("h2")
	if r2.Fail != 1 {
		t.Fatalf("reload h2 = %+v", r2)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("原子写入后不应残留临时文件")
	}
}

func TestCorruptFileStartsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scores.json")
	os.WriteFile(path, []byte("{not json"), 0o644)
	b, err := Open(path)
	if err == nil {
		t.Fatal("损坏文件应报告错误")
	}
	if _, ok := b.Snapshot("anything"); ok {
		t.Fatal("损坏后应从空表开始")
	}
}
