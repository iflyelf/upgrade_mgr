package agentupdate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/iflyelf/upgrade_mgr/internal/migrate"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/scope"
	"github.com/iflyelf/upgrade_mgr/internal/testutil"
)

// TestEnqueueDedupAndCurrent 验证按主机下发 self_update：
// 已是最新哈希时跳过；下发一次后再次下发会被在途指令去重。
func TestEnqueueDedupAndCurrent(t *testing.T) {
	dsn := testutil.DSN(t)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrate.AutoMigrate(db); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	dir := t.TempDir()
	body := []byte("agent-binary-for-enqueue-test")
	if err := os.WriteFile(filepath.Join(dir, "upgrade-agent-linux-amd64"), body, 0755); err != nil {
		t.Fatal(err)
	}
	r := NewResolver(dir, "v-test")
	target, err := r.Resolve("amd64", "", "http://upgrade.local")
	if err != nil {
		t.Fatal(err)
	}

	agentID := fmt.Sprintf("agent-update-test-%d", time.Now().UnixNano())
	ip := fmt.Sprintf("update-test-%d", time.Now().UnixNano())
	var hostID int64
	if err := db.QueryRow(`
		INSERT INTO hosts (ip, hostname, arch, kernel, agent_id, tenant_id, source,
		                   agent_build_hash, agent_build_version)
		VALUES ($1,'update-test','amd64','5.10.0',$2,1,'agent',$3,'v-old')
		RETURNING id`, ip, agentID, target.SHA256).Scan(&hostID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Exec(`DELETE FROM commands WHERE agent_id=$1`, agentID)
		db.Exec(`DELETE FROM hosts WHERE id=$1`, hostID)
	})

	ctx := context.Background()
	req := EnqueueRequest{HostIDs: []int64{hostID}}
	res, err := Enqueue(ctx, db, scope.System(), r, req, "http://upgrade.local")
	if err != nil {
		t.Fatal(err)
	}
	if res.Enqueued != 0 || res.SkippedCount != 1 {
		t.Fatalf("已是最新版本应跳过: %+v", res)
	}

	// 模拟旧 Agent：哈希为空，应下发。
	if _, err := db.Exec(`UPDATE hosts SET agent_build_hash='' WHERE id=$1`, hostID); err != nil {
		t.Fatal(err)
	}
	res, err = Enqueue(ctx, db, scope.System(), r, req, "http://upgrade.local")
	if err != nil {
		t.Fatal(err)
	}
	if res.Enqueued != 1 {
		t.Fatalf("旧 Agent 应下发: %+v", res)
	}

	// 已有一条 pending 指令，再次下发必须去重。
	res, err = Enqueue(ctx, db, scope.System(), r, req, "http://upgrade.local")
	if err != nil {
		t.Fatal(err)
	}
	if res.Enqueued != 0 || res.SkippedCount != 1 {
		t.Fatalf("在途指令应去重: %+v", res)
	}

	var typ, status, payload string
	if err := db.QueryRow(`SELECT type, status, payload::text FROM commands WHERE agent_id=$1`, agentID).
		Scan(&typ, &status, &payload); err != nil {
		t.Fatal(err)
	}
	if typ != "self_update" || status != "pending" {
		t.Fatalf("指令类型/状态不符: %s/%s", typ, status)
	}
	if !strings.Contains(payload, target.SHA256) || !strings.Contains(payload, "/api/agent/binary/linux-amd64") {
		t.Fatalf("payload 缺少二进制信息: %s", payload)
	}
}

// TestSelfUpdateDelaySeconds 错峰延迟稳定、落在 (0, spread] 内。
func TestSelfUpdateDelaySeconds(t *testing.T) {
	spread := 30 * time.Minute
	for _, id := range []string{"agent-a", "agent-b", "agent-c"} {
		got := selfUpdateDelaySeconds(id, spread)
		if got <= 0 || got > int64(spread/time.Second) {
			t.Fatalf("%s delay=%d 超出范围", id, got)
		}
		if again := selfUpdateDelaySeconds(id, spread); again != got {
			t.Fatalf("%s 延迟不稳定: %d != %d", id, got, again)
		}
	}
}

// TestEnqueueSetsNotBeforeWhenStaggered 大批量升级写入 not_before 错峰。
func TestEnqueueSetsNotBeforeWhenStaggered(t *testing.T) {
	dsn := testutil.DSN(t)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrate.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "upgrade-agent-linux-amd64"),
		[]byte("agent-binary-stagger-test"), 0755); err != nil {
		t.Fatal(err)
	}
	sfx := time.Now().UnixNano()
	agentID := fmt.Sprintf("agent-stagger-%d", sfx)
	ip := fmt.Sprintf("stagger-test-%d", sfx)
	var hostID int64
	if err := db.QueryRow(`
		INSERT INTO hosts (ip, hostname, arch, kernel, agent_id, tenant_id, source, agent_build_hash)
		VALUES ($1,'stagger','amd64','5.10.0',$2,1,'agent','')
		RETURNING id`, ip, agentID).Scan(&hostID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Exec(`DELETE FROM commands WHERE agent_id=$1`, agentID)
		db.Exec(`DELETE FROM hosts WHERE id=$1`, hostID)
	})

	oldThreshold, oldSpread := selfUpdateStaggerThreshold, selfUpdateSpread
	selfUpdateStaggerThreshold, selfUpdateSpread = 0, 10*time.Second
	t.Cleanup(func() {
		selfUpdateStaggerThreshold, selfUpdateSpread = oldThreshold, oldSpread
	})

	before := time.Now()
	res, err := Enqueue(context.Background(), db, scope.System(),
		NewResolver(dir, "v-test"), EnqueueRequest{HostIDs: []int64{hostID}}, "http://upgrade.local")
	if err != nil {
		t.Fatal(err)
	}
	if res.Enqueued != 1 {
		t.Fatalf("应下发 1 台: %+v", res)
	}
	var nb sql.NullTime
	if err := db.QueryRow(`SELECT not_before FROM commands WHERE agent_id=$1`, agentID).Scan(&nb); err != nil {
		t.Fatal(err)
	}
	if !nb.Valid {
		t.Fatal("错峰模式应写入 not_before")
	}
	if nb.Time.Before(before) || nb.Time.After(before.Add(12*time.Second)) {
		t.Fatalf("not_before=%s 不在预期错峰窗口", nb.Time)
	}
}
