package ovpn

import (
	"strings"
	"testing"
)

const good = "dev tun\r\nproto udp\r\nremote 219.100.37.1 1195\r\ncipher AES-128-CBC\r\n" +
	"<ca>\r\n-----BEGIN CERTIFICATE-----\r\nAAAA+/=\r\n-----END CERTIFICATE-----\r\n</ca>\r\n" +
	"<cert>\nBBBB\n</cert>\n<key>\nCCCC\n</key>\n"

func TestBuildDropsUntrustedDirectives(t *testing.T) {
	out, err := Build("up \"/bin/sh -c id\"\nplugin /tmp/x.so\nscript-security 3\n"+good, "tun0")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"/bin/sh", "plugin", "script-security 3"} {
		if strings.Contains(out, bad) {
			t.Errorf("不可信指令 %q 进入了配置", bad)
		}
	}
	for _, want := range []string{"proto udp\n", "remote 219.100.37.1 1195\n", "route-nopull\n", "<key>\nCCCC\n</key>"} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q", want)
		}
	}
}

func TestBuildRejects(t *testing.T) {
	for name, raw := range map[string]string{
		"内网地址":  strings.Replace(good, "219.100.37.1", "192.168.1.1", 1),
		"域名":    strings.Replace(good, "219.100.37.1", "evil.example", 1),
		"端口越界":  strings.Replace(good, "1195", "70000", 1),
		"缺证书":   strings.Replace(good, "<cert>", "<x>", 1),
		"段内夹指令": strings.Replace(good, "CCCC", "</ca>\nup \"/bin/sh\"", 1),
	} {
		if _, err := Build(raw, "tun0"); err == nil {
			t.Errorf("%s：应当拒绝", name)
		}
	}
}
