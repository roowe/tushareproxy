package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadJSONDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()

	// 1. 仅配置部分字段时，其余字段正确继承默认值（含 HTTPS 上游默认地址）
	partialPath := filepath.Join(dir, "partial.json")
	if err := os.WriteFile(partialPath, []byte(`{
		"server": {"port": 2233},
		"log": {"level": "debug"}
	}`), 0o600); err != nil {
		t.Fatalf("write partial config failed: %v", err)
	}

	cfg, _, err := Load(partialPath)
	if err != nil {
		t.Fatalf("Load partial config failed: %v", err)
	}
	if cfg.Server.Port != 2233 || cfg.Server.Host != "0.0.0.0" {
		t.Fatalf("unexpected server config: %+v", cfg.Server)
	}
	if cfg.Upstream.URL != DefaultUpstreamURL || cfg.Upstream.Timeout != 30 {
		t.Fatalf("unexpected upstream defaults: %+v", cfg.Upstream)
	}
	if cfg.Log.Level != "debug" || cfg.Log.Output != "console" || cfg.Log.MaxSize != 10 {
		t.Fatalf("unexpected log defaults: %+v", cfg.Log)
	}

	// 2. 未知字段与语法错误应明确报错
	unknownPath := filepath.Join(dir, "unknown.json")
	if err := os.WriteFile(unknownPath, []byte(`{"server":{"unknown_key":1}}`), 0o600); err != nil {
		t.Fatalf("write unknown config failed: %v", err)
	}
	if _, _, err := Load(unknownPath); err == nil {
		t.Fatalf("expected error on unknown JSON field")
	}

	// 3. proxy.json.example 本身必须合法
	if _, _, err := Load("../../proxy.json.example"); err != nil {
		t.Fatalf("proxy.json.example should be valid: %v", err)
	}

	// 4. RedactedURL 脱敏凭据和查询参数，不破坏正常 URL
	if got := (UpstreamConfig{URL: DefaultUpstreamURL}).RedactedURL(); got != DefaultUpstreamURL {
		t.Fatalf("unexpected clean url: %q", got)
	}
	if got := (UpstreamConfig{URL: "https://user:secret@proxy.example.com/dataapi?token=abc"}).RedactedURL(); got != "https://proxy.example.com/dataapi?<redacted>" {
		t.Fatalf("unexpected redacted url: %q", got)
	}
}
