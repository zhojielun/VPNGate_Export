package host

import "testing"

func TestGAIContentRoundTrip(t *testing.T) {
	for _, orig := range []string{"", "# 注释\nlabel ::1/128 0\n"} {
		on := gaiContent(orig, true)
		if on == orig {
			t.Fatal("没有写入")
		}
		if again := gaiContent(on, true); again != on {
			t.Errorf("重复启用应当不变:\n%s", again)
		}
		if off := gaiContent(on, false); off != orig {
			t.Errorf("还原后不一致: %q", off)
		}
	}
}
