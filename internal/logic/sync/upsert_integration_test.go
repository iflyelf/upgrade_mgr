package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/iflyelf/upgrade_mgr/internal/logic/hostfieldmap"
	"github.com/iflyelf/upgrade_mgr/internal/migrate"
	"github.com/iflyelf/upgrade_mgr/internal/testutil"
)

// TestUpsertWithMappings 验证「映射驱动的 upsert」真实落库行为。
//
// 这是替换硬编码映射后最关键的一段：SQL 按映射动态拼列名，
// 必须确认内置列与自定义字段都能写对，且 overwrite 语义符合预期。
// 需要 DATABASE_URL；未设置则跳过（不需要 Consul）。
func TestUpsertWithMappings(t *testing.T) {
	dsn := testutil.DSN(t)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	ctx := context.Background()
	const ip = "203.0.113.77" // TEST-NET-3，不会与真实主机冲突

	// 自定义字段定义：映射到 custom 必须先有定义。
	var defID int64
	err = db.QueryRowContext(ctx, `
		INSERT INTO host_field_defs (field_key, label, field_type, show_in_list, show_in_form, editable)
		VALUES ('rack','机柜','text',true,true,true)
		ON CONFLICT (field_key) DO UPDATE SET label=EXCLUDED.label
		RETURNING id`).Scan(&defID)
	if err != nil {
		t.Fatalf("准备字段定义失败: %v", err)
	}
	t.Cleanup(func() {
		db.Exec(`DELETE FROM host_field_defs WHERE id=$1`, defID)
		db.Exec(`DELETE FROM hosts WHERE ip=$1`, ip)
	})
	db.ExecContext(ctx, `DELETE FROM hosts WHERE ip=$1`, ip)

	syncer := NewSyncer(db)
	now := time.Now()

	// 两条映射：一条写内置列，一条写自定义字段。
	set := hostfieldmap.NewSet([]hostfieldmap.Mapping{
		{Source: "consul", SourceKey: "app_code", TargetKind: "column",
			TargetKey: "app_code", Enabled: true, SortOrder: 10},
		{Source: "consul", SourceKey: "rack_no", TargetKind: "custom",
			TargetKey: "rack", Enabled: true, SortOrder: 20},
	})

	row := &hostRow{
		IP: ip, Node: "node-a", Datacenter: "dc1",
		Meta: map[string]string{"app_code": "pay", "rack_no": "R12", "unmapped": "ignored"},
	}
	if err := syncer.upsert(ctx, row, set, hostfieldmap.SourceConsul, now); err != nil {
		t.Fatalf("首次 upsert 失败: %v", err)
	}

	var appCode, node, dc, source, custom string
	err = db.QueryRowContext(ctx, `
		SELECT app_code, consul_node, datacenter, source, custom_fields::text
		FROM hosts WHERE ip=$1`, ip).Scan(&appCode, &node, &dc, &source, &custom)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if appCode != "pay" {
		t.Errorf("app_code=%q, want pay", appCode)
	}
	if node != "node-a" || dc != "dc1" {
		t.Errorf("node=%q dc=%q，Consul 结构属性应落库", node, dc)
	}
	if source != "consul" {
		t.Errorf("source=%q, want consul", source)
	}
	var cf map[string]string
	if err := json.Unmarshal([]byte(custom), &cf); err != nil {
		t.Fatalf("custom_fields 不是合法 JSON: %v", err)
	}
	if cf["rack"] != "R12" {
		t.Errorf("custom_fields[rack]=%q, want R12", cf["rack"])
	}
	// 未映射的键绝不能进库，否则外部 Meta 会污染字段空间。
	if _, ok := cf["unmapped"]; ok {
		t.Error("未映射的键不应写入 custom_fields")
	}

	// 人工修改后再同步：overwrite=false 必须保留人工值。
	if _, err := db.ExecContext(ctx, `
		UPDATE hosts SET app_code='manual',
		       custom_fields = custom_fields || '{"rack":"MANUAL"}'::jsonb
		WHERE ip=$1`, ip); err != nil {
		t.Fatalf("模拟人工修改失败: %v", err)
	}
	if err := syncer.upsert(ctx, row, set, hostfieldmap.SourceConsul, time.Now()); err != nil {
		t.Fatalf("二次 upsert 失败: %v", err)
	}
	err = db.QueryRowContext(ctx,
		`SELECT app_code, custom_fields::text FROM hosts WHERE ip=$1`, ip).Scan(&appCode, &custom)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	json.Unmarshal([]byte(custom), &cf)
	if appCode != "manual" {
		t.Errorf("overwrite=false 应保留人工值，得到 app_code=%q", appCode)
	}
	if cf["rack"] != "MANUAL" {
		t.Errorf("overwrite=false 应保留人工值，得到 rack=%q", cf["rack"])
	}

	// overwrite=true：以外部来源为准。
	forceSet := hostfieldmap.NewSet([]hostfieldmap.Mapping{
		{Source: "consul", SourceKey: "app_code", TargetKind: "column",
			TargetKey: "app_code", Enabled: true, Overwrite: true, SortOrder: 10},
		{Source: "consul", SourceKey: "rack_no", TargetKind: "custom",
			TargetKey: "rack", Enabled: true, Overwrite: true, SortOrder: 20},
	})
	if err := syncer.upsert(ctx, row, forceSet, hostfieldmap.SourceConsul, time.Now()); err != nil {
		t.Fatalf("overwrite upsert 失败: %v", err)
	}
	err = db.QueryRowContext(ctx,
		`SELECT app_code, custom_fields::text FROM hosts WHERE ip=$1`, ip).Scan(&appCode, &custom)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	json.Unmarshal([]byte(custom), &cf)
	if appCode != "pay" {
		t.Errorf("overwrite=true 应覆盖，得到 app_code=%q", appCode)
	}
	if cf["rack"] != "R12" {
		t.Errorf("overwrite=true 应覆盖，得到 rack=%q", cf["rack"])
	}

	// 空映射集：只更新同步时间，不动业务字段。
	if err := syncer.upsert(ctx, row, hostfieldmap.NewSet(nil),
		hostfieldmap.SourceConsul, time.Now()); err != nil {
		t.Fatalf("空映射 upsert 失败: %v", err)
	}
}

// TestConsulHostnameAuthoritative 验证 Consul/consul_mgr 的 hostname 映射默认覆盖，
// 同步会用清单主机名覆盖 Agent 上报值。
func TestConsulHostnameAuthoritative(t *testing.T) {
	dsn := testutil.DSN(t)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrate.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	ctx := context.Background()
	for _, source := range []string{hostfieldmap.SourceConsul, hostfieldmap.SourceConsulMgr} {
		var overwrite bool
		if err := db.QueryRowContext(ctx, `
			SELECT overwrite FROM host_field_mappings
			 WHERE source=$1 AND source_key='name'
			   AND target_kind='column' AND target_key='hostname'`, source).Scan(&overwrite); err != nil {
			t.Fatalf("读取 %s hostname 映射失败: %v", source, err)
		}
		if !overwrite {
			t.Fatalf("%s hostname 映射应为覆盖模式", source)
		}
	}

	const ip = "203.0.113.78"
	db.ExecContext(ctx, `DELETE FROM hosts WHERE ip=$1`, ip)
	t.Cleanup(func() { db.Exec(`DELETE FROM hosts WHERE ip=$1`, ip) })
	if _, err := db.ExecContext(ctx, `INSERT INTO hosts (ip, hostname, source, tenant_id)
		VALUES ($1,'agent-name','agent',1)`, ip); err != nil {
		t.Fatal(err)
	}

	mappings, err := hostfieldmap.NewRepo(db).Enabled(ctx, hostfieldmap.SourceConsul)
	if err != nil {
		t.Fatalf("加载默认映射失败: %v", err)
	}
	syncer := NewSyncer(db)
	row := &hostRow{IP: ip, Meta: map[string]string{"name": "consul-node-a"}}
	if err := syncer.upsert(ctx, row, hostfieldmap.NewSet(mappings),
		hostfieldmap.SourceConsul, time.Now()); err != nil {
		t.Fatalf("upsert 失败: %v", err)
	}
	var got string
	if err := db.QueryRowContext(ctx, `SELECT hostname FROM hosts WHERE ip=$1`, ip).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "consul-node-a" {
		t.Fatalf("hostname = %q, want consul-node-a（Consul 数据应覆盖 Agent 值）", got)
	}
}

// TestConsulMappedFieldsUpdate 验证默认映射为覆盖模式：
// Consul/consul_mgr 标签值变化后，下次同步会自动更新已有主机的业务字段。
func TestConsulMappedFieldsUpdate(t *testing.T) {
	dsn := testutil.DSN(t)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrate.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	ctx := context.Background()
	// 两个来源的默认映射都应为覆盖模式（hostname 由 045 负责，其余由 046）。
	rows, err := db.QueryContext(ctx, `
		SELECT source, source_key, target_key, overwrite
		  FROM host_field_mappings
		 WHERE source IN ('consul','consul_mgr')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	checked := 0
	for rows.Next() {
		var source, sourceKey, targetKey string
		var overwrite bool
		if err := rows.Scan(&source, &sourceKey, &targetKey, &overwrite); err != nil {
			t.Fatal(err)
		}
		if !overwrite {
			t.Fatalf("%s 映射 %s→%s 应为覆盖模式", source, sourceKey, targetKey)
		}
		checked++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if checked < 16 {
		t.Fatalf("默认映射数量异常: %d", checked)
	}

	const ip = "203.0.113.79"
	db.ExecContext(ctx, `DELETE FROM hosts WHERE ip=$1`, ip)
	t.Cleanup(func() { db.Exec(`DELETE FROM hosts WHERE ip=$1`, ip) })
	if _, err := db.ExecContext(ctx, `
		INSERT INTO hosts (ip, hostname, app_code, biz_group, account, source, tenant_id)
		VALUES ($1,'old-host','old-app','old-group','old-account','consul',1)`, ip); err != nil {
		t.Fatal(err)
	}

	mappings, err := hostfieldmap.NewRepo(db).Enabled(ctx, hostfieldmap.SourceConsul)
	if err != nil {
		t.Fatalf("加载默认映射失败: %v", err)
	}
	syncer := NewSyncer(db)
	row := &hostRow{IP: ip, Meta: map[string]string{
		"name":     "new-host",
		"app_code": "new-app",
		"group":    "new-group",
		"account":  "new-account",
	}}
	if err := syncer.upsert(ctx, row, hostfieldmap.NewSet(mappings),
		hostfieldmap.SourceConsul, time.Now()); err != nil {
		t.Fatalf("upsert 失败: %v", err)
	}

	var hostname, appCode, bizGroup, account string
	if err := db.QueryRowContext(ctx, `
		SELECT hostname, app_code, biz_group, account FROM hosts WHERE ip=$1`, ip).
		Scan(&hostname, &appCode, &bizGroup, &account); err != nil {
		t.Fatal(err)
	}
	if hostname != "new-host" || appCode != "new-app" || bizGroup != "new-group" || account != "new-account" {
		t.Fatalf("标签变化未自动更新: hostname=%q app=%q group=%q account=%q",
			hostname, appCode, bizGroup, account)
	}
}

// TestConsulOSTypeDoesNotOverrideAgent Agent 主机的 os_type 不被清单标签覆盖。
//
// 生产上 Consul/consul_mgr 的 os_type 标签可能把 Windows 主机标成 linux；
// 已接入 Agent 时应保留 Agent 的 windows，未接入 Agent 的清单主机才允许映射。
func TestConsulOSTypeDoesNotOverrideAgent(t *testing.T) {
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
	const ip = "203.0.113.80"
	db.ExecContext(ctx, `DELETE FROM hosts WHERE ip=$1`, ip)
	t.Cleanup(func() { db.Exec(`DELETE FROM hosts WHERE ip=$1`, ip) })
	if _, err := db.ExecContext(ctx, `
		INSERT INTO hosts (ip, hostname, os_family, os_type, agent_id, source, tenant_id)
		VALUES ($1,'win-agent','windows','windows','agent-x','consul_mgr',1)`, ip); err != nil {
		t.Fatal(err)
	}

	set := hostfieldmap.NewSet([]hostfieldmap.Mapping{{
		Source: hostfieldmap.SourceConsulMgr, SourceKey: "os_type",
		TargetKind: "column", TargetKey: "os_type", Enabled: true, Overwrite: true, SortOrder: 10,
	}})
	syncer := NewSyncer(db)
	row := &hostRow{IP: ip, Meta: map[string]string{"os_type": "linux"}}
	if err := syncer.upsert(ctx, row, set, hostfieldmap.SourceConsulMgr, time.Now()); err != nil {
		t.Fatal(err)
	}
	var osType string
	if err := db.QueryRowContext(ctx, `SELECT os_type FROM hosts WHERE ip=$1`, ip).Scan(&osType); err != nil {
		t.Fatal(err)
	}
	if osType != "windows" {
		t.Fatalf("Agent 主机的 os_type 被覆盖为 %q，应为 windows", osType)
	}

	// 未接入 Agent 的清单主机仍按映射写入。
	if _, err := db.ExecContext(ctx, `UPDATE hosts SET agent_id='' WHERE ip=$1`, ip); err != nil {
		t.Fatal(err)
	}
	if err := syncer.upsert(ctx, row, set, hostfieldmap.SourceConsulMgr, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT os_type FROM hosts WHERE ip=$1`, ip).Scan(&osType); err != nil {
		t.Fatal(err)
	}
	if osType != "linux" {
		t.Fatalf("清单主机的 os_type=%q，应按映射为 linux", osType)
	}
}
