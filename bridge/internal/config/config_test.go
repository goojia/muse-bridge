package config_test

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	"muse-bridge/internal/config"
)

var validSecret = base64.StdEncoding.EncodeToString(make([]byte, 32))

// baseEnv 铺一套最小合法配置，单个测试再覆盖自己关心的那一项。
func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("BRIDGE_DATA_DIR", t.TempDir())
	t.Setenv("BRIDGE_SECRET", validSecret)
	t.Setenv("BRIDGE_PUBLIC_URL", "https://bridge.example.com")
	t.Setenv("BRIDGE_TLS", "")
	t.Setenv("BRIDGE_MODE", "")
	t.Setenv("BRIDGE_ADMIN_RESET", "")
	t.Setenv("BRIDGE_ADMIN_PASSWORD", "")
}

func TestLoadDefaults(t *testing.T) {
	baseEnv(t)
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TLSMode != "autocert" {
		t.Fatalf("https PublicURL 应推断 autocert，实际 %q", c.TLSMode)
	}
	if c.Host() != "bridge.example.com" {
		t.Fatalf("Host 不对: %q", c.Host())
	}
	if c.DefaultMode != "webhook" || c.LeaseSeconds != 180 || !c.Typing {
		t.Fatalf("默认值不对: %+v", c)
	}
	if filepath.Base(c.DBPath()) != "bridge.db" {
		t.Fatalf("DBPath 不对: %q", c.DBPath())
	}
}

func TestLoadRejectsBadSecret(t *testing.T) {
	baseEnv(t)
	t.Setenv("BRIDGE_SECRET", "")
	if _, err := config.Load(); err == nil {
		t.Fatal("缺 BRIDGE_SECRET 应报错")
	}
	t.Setenv("BRIDGE_SECRET", "!!!")
	if _, err := config.Load(); err == nil {
		t.Fatal("BRIDGE_SECRET 非 base64 应报错")
	}
	t.Setenv("BRIDGE_SECRET", base64.StdEncoding.EncodeToString(make([]byte, 16)))
	if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), "32") {
		t.Fatalf("主密钥长度不对应报错，实际 %v", err)
	}
}

func TestLoadRejectsBadModeAndTLS(t *testing.T) {
	baseEnv(t)
	t.Setenv("BRIDGE_MODE", "carrier-pigeon")
	if _, err := config.Load(); err == nil {
		t.Fatal("非法 BRIDGE_MODE 应报错")
	}
	t.Setenv("BRIDGE_MODE", "")
	t.Setenv("BRIDGE_TLS", "maybe")
	if _, err := config.Load(); err == nil {
		t.Fatal("非法 BRIDGE_TLS 应报错")
	}
	t.Setenv("BRIDGE_TLS", "cert")
	t.Setenv("BRIDGE_TLS_CERT", "")
	t.Setenv("BRIDGE_TLS_KEY", "")
	if _, err := config.Load(); err == nil {
		t.Fatal("cert 模式缺证书路径应报错")
	}
}

func TestLoadAdminResetNeedsPassword(t *testing.T) {
	baseEnv(t)
	t.Setenv("BRIDGE_ADMIN_RESET", "1")
	if _, err := config.Load(); err == nil {
		t.Fatal("RESET=1 但没给密码应报错")
	}
	t.Setenv("BRIDGE_ADMIN_PASSWORD", "newpw")
	c, err := config.Load()
	if err != nil || !c.AdminReset {
		t.Fatalf("给全了应能加载: %v %+v", err, c)
	}
}

func TestLoadPollModeWithoutPublicURL(t *testing.T) {
	baseEnv(t)
	t.Setenv("BRIDGE_MODE", "poll")
	t.Setenv("BRIDGE_PUBLIC_URL", "")
	t.Setenv("BRIDGE_TLS", "off")
	// off 模式仍要求 PublicURL（Muse 需要可访问地址），应报错。
	if _, err := config.Load(); err == nil {
		t.Fatal("off 模式缺 PublicURL 应报错")
	}
}
