package setting

import (
	"context"
	"database/sql"
	"encoding/base64"
	"testing"

	_ "github.com/lib/pq"

	"github.com/iflyelf/upgrade_mgr/internal/config"
	"github.com/iflyelf/upgrade_mgr/internal/migrate"
	"github.com/iflyelf/upgrade_mgr/internal/testutil"
)

// TestServerUpdateSettings 服务端自升级配置可在页面保存，且页面值优先于配置文件。
func TestServerUpdateSettings(t *testing.T) {
	db, err := sql.Open("postgres", testutil.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrate.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	keys := []string{
		"server.auto_update", "server.update_manifest_url", "server.update_proxy",
		"server.update_check_interval", "server.update_restart_interval",
		"server.update_drain_delay", "server.update_service", "server.update_public_key",
	}
	for _, k := range keys {
		db.Exec(`DELETE FROM app_settings WHERE key=$1`, k)
	}
	t.Cleanup(func() {
		for _, k := range keys {
			db.Exec(`DELETE FROM app_settings WHERE key=$1`, k)
		}
	})

	cfg := config.Default()
	cfg.Server.AutoUpdate = false
	svc := NewService(db, cfg)
	if _, err := svc.Apply(context.Background(), map[string]string{
		"server.auto_update":             "true",
		"server.update_manifest_url":     "https://example.com/version.json",
		"server.update_check_interval":   "2h",
		"server.update_restart_interval": "5m",
		"server.update_drain_delay":      "15s",
		"server.update_service":          "upgrade-mgr-test",
		"server.update_public_key":       base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}); err != nil {
		t.Fatal(err)
	}
	snap := svc.Snapshot()
	if !snap.Server.AutoUpdate || snap.Server.UpdateCheckInterval != "2h" ||
		snap.Server.UpdateRestartInterval != "5m" || snap.Server.UpdateDrainDelay != "15s" ||
		snap.Server.UpdateService != "upgrade-mgr-test" || snap.Server.UpdatePublicKey == "" {
		t.Fatalf("页面配置未生效: %+v", snap.Server)
	}

	// 摘流等待限制在 1s-30s。
	if _, err := svc.Apply(context.Background(), map[string]string{
		"server.update_drain_delay": "45s",
	}); err == nil {
		t.Fatal("45s 摘流等待应被拒绝")
	}
	if _, err := svc.Apply(context.Background(), map[string]string{
		"server.update_public_key": "not-base64",
	}); err == nil {
		t.Fatal("非法公钥应被拒绝")
	}
}
