package serverupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/iflyelf/upgrade_mgr/internal/config"
	"github.com/iflyelf/upgrade_mgr/internal/migrate"
	"github.com/iflyelf/upgrade_mgr/internal/testutil"
)

func TestIsNewer(t *testing.T) {
	cases := []struct {
		cur, next string
		want      bool
	}{
		{"latest-228-gabc", "latest-228-gabc", false},
		{"latest-228-gabc", "latest-229-gdef", true},
		{"latest-229-gdef", "latest-228-gabc", false},
		{"v1.2.3", "v1.2.4", true},
		{"v1.2.4", "v1.2.3", false},
		{"dev", "latest-230-gabc", true},
		{"", "latest-230-gabc", true},
	}
	for _, c := range cases {
		if got := isNewer(c.cur, c.next); got != c.want {
			t.Fatalf("isNewer(%q,%q)=%v, want %v", c.cur, c.next, got, c.want)
		}
	}
}

func TestFetchManifest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Manifest{
			Version: "latest-230-gabc",
			Binaries: map[string]Binary{
				"linux-amd64": {URL: "https://example.com/bin", SHA256: "abc"},
			},
		})
	}))
	defer srv.Close()
	cfg := config.Default().Server
	cfg.UpdateManifestURL = srv.URL
	u := New(nil, "latest-229-gold", func() config.ServerConfig { return cfg })
	m, err := u.fetchManifest(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "latest-230-gabc" || m.Binaries["linux-amd64"].URL == "" {
		t.Fatalf("manifest=%+v", m)
	}
}

func TestTakeRestartSlotInterval(t *testing.T) {
	db, err := sql.Open("postgres", testutil.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrate.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	db.Exec(`DELETE FROM app_settings WHERE key=$1`, lastRestartKey)
	t.Cleanup(func() { db.Exec(`DELETE FROM app_settings WHERE key=$1`, lastRestartKey) })

	cfg := config.Default().Server
	cfg.UpdateRestartInterval = "2m"
	u := New(db, "v1", func() config.ServerConfig { return cfg })
	ctx := context.Background()
	ok, err := u.takeRestartSlot(ctx, cfg)
	if err != nil || !ok {
		t.Fatalf("首次应拿到槽位: ok=%v err=%v", ok, err)
	}
	ok, err = u.takeRestartSlot(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("重启间隔内不应再次拿到槽位")
	}
	if _, err := db.Exec(`UPDATE app_settings SET value=$2 WHERE key=$1`,
		lastRestartKey, time.Now().Add(-10*time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	ok, err = u.takeRestartSlot(ctx, cfg)
	if err != nil || !ok {
		t.Fatalf("超过间隔应再次拿到槽位: ok=%v err=%v", ok, err)
	}
}

// TestIsReleaseVersion 开发/默认构建不自动升级，发布构建才允许。
func TestIsReleaseVersion(t *testing.T) {
	for v, want := range map[string]bool{
		"":                    false,
		"dev":                 false,
		"0.1.0":               false,
		"latest-256-gf96ecba": true,
		"v1.2.3":              true,
	} {
		if got := isReleaseVersion(v); got != want {
			t.Fatalf("isReleaseVersion(%q)=%v, want %v", v, got, want)
		}
	}
}

// TestVerifyManifestSignature 配置公钥后必须验证签名；篡改/未签名一律拒绝。
func TestVerifyManifestSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m := Manifest{
		Version: "latest-300-gabc", Commit: "abc", GeneratedAt: "2026-01-01T00:00:00Z",
		Binaries: map[string]Binary{"linux-amd64": {URL: "https://example.com/x", SHA256: "sum"}},
	}
	m.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, CanonicalManifestBytes(m)))
	m.KeyID = KeyID(pub)

	cfg := config.Default().Server
	cfg.UpdatePublicKey = base64.StdEncoding.EncodeToString(pub)
	if err := verifyManifest(&m, cfg); err != nil {
		t.Fatalf("有效签名应通过: %v", err)
	}

	bad := m
	bad.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte("tampered")))
	if err := verifyManifest(&bad, cfg); err == nil {
		t.Fatal("错误签名应被拒绝")
	}
	unsigned := m
	unsigned.Signature = ""
	if err := verifyManifest(&unsigned, cfg); err == nil {
		t.Fatal("配置公钥后未签名清单应被拒绝")
	}
	// 未配置公钥时兼容旧清单。
	cfg.UpdatePublicKey = ""
	if err := verifyManifest(&unsigned, cfg); err != nil {
		t.Fatalf("未配置公钥时应兼容未签名清单: %v", err)
	}
}

// TestFailedRecently 回滚后同一版本 24 小时内不再自动尝试；手动检查可清除。
func TestFailedRecently(t *testing.T) {
	dir := t.TempDir()
	u := New(nil, "v1", func() config.ServerConfig { return config.Default().Server })
	u.exe = filepath.Join(dir, "upgrade-mgr")
	failed := u.exe + ".update-failed"
	if err := os.WriteFile(failed, []byte("latest-300-gabc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !u.failedRecently("latest-300-gabc") {
		t.Fatal("应识别同版本失败标记")
	}
	if u.failedRecently("latest-301-gdef") {
		t.Fatal("不同版本不应跳过")
	}
	u.ClearFailure()
	if u.failedRecently("latest-300-gabc") {
		t.Fatal("手动清除后不应再跳过")
	}
}

// TestRestoreBinary 回滚看门狗无法启动时，必须能恢复 .bak 旧二进制。
func TestRestoreBinary(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "upgrade-mgr")
	bak := exe + ".bak"
	if err := os.WriteFile(exe, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bak, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := restoreBinary(exe, bak); err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != "old" {
		t.Fatalf("恢复后内容 = %q, err=%v", got, err)
	}
	if _, err := os.Stat(bak); !os.IsNotExist(err) {
		t.Fatalf(".bak 应已移回，stat err=%v", err)
	}
}
