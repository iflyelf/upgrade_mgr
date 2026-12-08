package serverupdate

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
