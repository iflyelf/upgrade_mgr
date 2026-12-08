package agentgw

import (
	"context"
	"database/sql"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/iflyelf/upgrade_mgr/internal/migrate"
	"github.com/iflyelf/upgrade_mgr/internal/testutil"
)

// TestDequeueHonorsNotBefore 未到 not_before 的自升级指令不能被 Agent 取走。
func TestDequeueHonorsNotBefore(t *testing.T) {
	dsn := testutil.DSN(t)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrate.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	agentID := "test-notbefore-" + time.Now().Format("20060102150405")
	t.Cleanup(func() {
		db.Exec(`DELETE FROM commands WHERE agent_id=$1`, agentID)
		db.Exec(`DELETE FROM agents WHERE agent_id=$1`, agentID)
	})
	if _, err := db.Exec(`
		INSERT INTO agents (agent_id, ip, token_hash, secret, signature_modes, status)
		VALUES ($1,'127.0.0.1','hash','secret','id','online')`, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO commands (agent_id, type, payload, status, not_before)
		VALUES ($1,'self_update','{"to_version":"v2"}'::jsonb,'pending',NOW() + INTERVAL '10 minutes')`,
		agentID); err != nil {
		t.Fatal(err)
	}

	g := New(db)
	if cmd, err := g.Dequeue(ctx, agentID); err != nil {
		t.Fatal(err)
	} else if cmd != nil {
		t.Fatal("未到 not_before 不应取到指令")
	}
	if _, err := db.Exec(`UPDATE commands SET not_before=NOW() - INTERVAL '1 second' WHERE agent_id=$1`, agentID); err != nil {
		t.Fatal(err)
	}
	cmd, err := g.Dequeue(ctx, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if cmd == nil {
		t.Fatal("已到 not_before 应取到指令")
	}
}
