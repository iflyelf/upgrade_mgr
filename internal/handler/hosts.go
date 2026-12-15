package handler

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/iflyelf/upgrade_mgr/internal/logic/hostmerge"
	synclogic "github.com/iflyelf/upgrade_mgr/internal/logic/sync"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/audit"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/httpx"
	"github.com/iflyelf/upgrade_mgr/internal/svc"
)

// Host 主机列表行。
type Host struct {
	ID int64  `json:"id"`
	IP string `json:"ip"`
	// ExitIP 是 Agent 探测的本机出口 IP（多网卡时区别于注册来源地址）。
	ExitIP string `json:"exit_ip"`
	// TunnelIP 是主机侧隧道 IP（展示/筛选）。
	TunnelIP string `json:"tunnel_ip"`
	// ServerURLOverride 是连接地址覆盖：非空时服务端下发给 Agent 切换连接入口。
	ServerURLOverride string `json:"server_url_override"`
	// ServerURLIsAuto 表示该覆盖由 server.external_url 自动同步（手工修改后为 false）。
	ServerURLIsAuto  bool   `json:"server_url_auto"`
	AgentServerURL   string `json:"agent_server_url"`
	DefaultServerURL string `json:"agent_default_server_url"`
	// 隧道自检结果：nil 表示未检查/已清空；false 时列表标红。
	TunnelCheckOK        *bool      `json:"tunnel_check_ok"`
	TunnelCheckSource    string     `json:"tunnel_check_source"`
	TunnelCheckAt        *time.Time `json:"tunnel_check_at,omitempty"`
	TunnelCheckLatencyMS int        `json:"tunnel_check_latency_ms"`
	TunnelCheckDetail    string     `json:"tunnel_check_detail"`
	// CustomFields 主机自定义字段值（键见 host_field_defs）。
	CustomFields      map[string]string `json:"custom_fields,omitempty"`
	Hostname          string            `json:"hostname"`
	OSFamily          string            `json:"os_family"`
	OSType            string            `json:"os_type"`
	Arch              string            `json:"arch"`
	Account           string            `json:"account"`
	AppCode           string            `json:"app_code"`
	BizGroup          string            `json:"biz_group"`
	Department        string            `json:"department"`
	Vendor            string            `json:"vendor"`
	HostType          string            `json:"host_type"`
	AgentID           string            `json:"agent_id"`
	AgentVersion      string            `json:"agent_version"`
	AgentBuildVersion string            `json:"agent_build_version"`
	AgentBuildHash    string            `json:"agent_build_hash"`
	AgentBuildVariant string            `json:"agent_build_variant"`
	AgentStatus       string            `json:"agent_status"`
	// Maintenance 表示主机处于升级/维护租约内，此时不应因心跳超时显示离线。
	Maintenance       bool       `json:"maintenance"`
	MaintenanceUntil  *time.Time `json:"maintenance_until,omitempty"`
	MaintenanceReason string     `json:"maintenance_reason,omitempty"`
	AgentUpdateStatus string     `json:"agent_update_status,omitempty"`
	AgentUpdateStage  string     `json:"agent_update_stage,omitempty"`
	AgentUpdateLog    string     `json:"agent_update_log,omitempty"`
	AgentUpdateAt     *time.Time `json:"agent_update_at,omitempty"`
	Source            string     `json:"source"`
}

// hostOfflineAfter 返回离线判定阈值；解析失败时回退默认 1m，避免配置错误导致列表失效。
func hostOfflineAfter(s *svc.ServiceContext) time.Duration {
	offlineAfter := "1m"
	if s.Settings != nil {
		offlineAfter = s.Settings.Snapshot().Agent.OfflineAfter
	}
	d, err := time.ParseDuration(strings.TrimSpace(offlineAfter))
	if err != nil || d < 1*time.Second {
		d = 1 * time.Minute
	}
	return d
}

// hostListFilter 按查询参数构造主机列表的 WHERE 子句（表别名 h）。
//
// 列表与「按筛选条件全选」共用，保证两者命中的主机集合一致。
// 返回 WHERE 子句、参数，以及下一个可用的占位符序号。
// filterValues 解析多选筛选参数：兼容重复参数（a=1&a=2）与逗号分隔，去空去重。
func filterValues(r *http.Request, key string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range r.URL.Query()[key] {
		for _, v := range strings.Split(raw, ",") {
			v = strings.TrimSpace(v)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func hostListFilter(s *svc.ServiceContext, r *http.Request) (string, []any, int) {
	offlineInterval := fmt.Sprintf("'%.0f seconds'", hostOfflineAfter(s).Seconds())

	q := r.URL.Query()
	// 租户隔离：恒为第一个条件，确保任何过滤组合下都不会漏过滤。
	tCond, tArgs := reqScope(r).Where("h", 1)
	var (
		where = []string{tCond}
		args  = append([]any{}, tArgs...)
		i     = len(tArgs) + 1
	)
	if kw := strings.TrimSpace(q.Get("q")); kw != "" {
		// 出口 IP / 隧道地址也参与搜索：运维通常按实际业务网地址找主机。
		where = append(where,
			"(h.ip ILIKE $"+strconv.Itoa(i)+" OR h.exit_ip ILIKE $"+strconv.Itoa(i)+
				" OR h.tunnel_ip ILIKE $"+strconv.Itoa(i)+
				" OR h.server_url_override ILIKE $"+strconv.Itoa(i)+
				" OR h.hostname ILIKE $"+strconv.Itoa(i)+
				" OR h.app_code ILIKE $"+strconv.Itoa(i)+
				" OR h.account ILIKE $"+strconv.Itoa(i)+
				" OR h.biz_group ILIKE $"+strconv.Itoa(i)+")")
		args = append(args, "%"+kw+"%")
		i++
	}
	// 多选筛选：值来自标签框，支持重复参数与逗号分隔。
	addMulti := func(cond string, vals []string) {
		if len(vals) == 0 {
			return
		}
		where = append(where, cond+" = ANY($"+strconv.Itoa(i)+")")
		args = append(args, pq.Array(vals))
		i++
	}
	addMulti("h.app_code", filterValues(r, "app_code"))
	addMulti("h.biz_group", filterValues(r, "biz_group"))
	// OS 筛选与列表展示一致：优先发行版族 os_family（rhel/debian 等），
	// 没有 Agent 信息的清单主机回退到 os_type（linux/windows）。
	if osVals := filterValues(r, "os_family"); len(osVals) > 0 {
		p := "$" + strconv.Itoa(i)
		where = append(where, "(h.os_family = ANY("+p+")"+
			" OR (COALESCE(h.os_family,'')='' AND h.os_type = ANY("+p+")))")
		args = append(args, pq.Array(osVals))
		i++
	}
	addMulti("h.account", filterValues(r, "account"))
	// 构建版本：版本分布卡片点击后跳转筛选；旧 Agent 未上报 build_version 时回退 agent_version。
	if vs := filterValues(r, "agent_build_version"); len(vs) > 0 {
		p := "$" + strconv.Itoa(i)
		where = append(where, "COALESCE(NULLIF(h.agent_build_version,''), h.agent_version) = ANY("+p+")")
		args = append(args, pq.Array(vs))
		i++
	}

	// agent_status 按「页面显示的有效状态」过滤，与 ListHosts 的计算规则一致：
	// 有 Agent 且心跳超时 → offline；否则取库里的状态，空值视为 unknown。
	// 未接入 Agent 的主机（如 Consul 同步）显示「未知」，因此按 unknown 筛选命中，而不是 offline。
	if statusVals := filterValues(r, "agent_status"); len(statusVals) > 0 {
		where = append(where, "(CASE WHEN h.maintenance_until IS NOT NULL AND h.maintenance_until > NOW() "+
			"THEN COALESCE(NULLIF(h.agent_status,''),'upgrading') "+
			"WHEN COALESCE(h.agent_id,'')<>'' AND (h.last_seen IS NULL OR h.last_seen < NOW() - INTERVAL "+
			offlineInterval+") THEN 'offline' ELSE COALESCE(NULLIF(h.agent_status,''),'unknown') END)=ANY($"+strconv.Itoa(i)+")")
		args = append(args, pq.Array(statusVals))
		i++
	}

	// upgrade_status：
	//   success 最近一次自升级指令成功；
	//   failed/timeout/canceled/rolled_back/expired 最近一次自升级失败；
	//   none 未升级到当前目标版本（构建哈希/版本与目标二进制不一致），
	//        与 Agent 版本分布卡片的「旧版本」统计口径完全一致。
	if ups := filterValues(r, "upgrade_status"); len(ups) > 0 {
		latest := "(SELECT c.status FROM commands c " +
			"WHERE c.agent_id = h.agent_id AND c.type='self_update' " +
			"ORDER BY c.id DESC LIMIT 1)"
		var parts []string
		for _, up := range ups {
			switch up {
			case "success":
				parts = append(parts, "COALESCE(h.agent_id,'')<>'' AND "+latest+" = 'success'")
			case "failed":
				parts = append(parts, "COALESCE(h.agent_id,'')<>'' AND "+latest+
					" IN ('failed','timeout','canceled','rolled_back','expired')")
			case "none":
				parts = append(parts, hostOutdatedCondition(s))
			}
		}
		if len(parts) > 0 {
			where = append(where, "("+strings.Join(parts, " OR ")+")")
		}
	}
	return " WHERE " + strings.Join(where, " AND "), args, i
}

// hostOutdatedCondition 返回与 AgentStats 同口径的「旧版本」条件。
//
// 判断依据是主机上报的构建哈希/版本是否匹配当前目标 Agent 二进制（按 OS/架构/变体解析），
// 而不是自升级指令状态：已失败/等待中/从未下发过自升级的旧版本主机都会命中。
func hostOutdatedCondition(s *svc.ServiceContext) string {
	resolver := agentUpdateResolver(s)
	type target struct{ osName, arch, variant, hash string }
	var targets []target
	for _, osName := range []string{"linux", "windows"} {
		arches := []string{"amd64", "arm64", "arm", "386"}
		variants := []string{"", "legacy"}
		if osName == "windows" {
			arches = []string{"amd64", "arm64"}
			variants = []string{""}
		}
		for _, arch := range arches {
			for _, variant := range variants {
				t, err := resolver.ResolveOS(osName, arch, variant, "")
				if err != nil {
					continue
				}
				targets = append(targets, target{osName, arch, variant, t.SHA256})
			}
		}
	}
	osExpr := "CASE WHEN lower(COALESCE(NULLIF(h.os_family,''), h.os_type, ''))='windows' THEN 'windows' ELSE 'linux' END"
	archExpr := "lower(COALESCE(h.arch,''))"
	variantExpr := "CASE WHEN COALESCE(h.agent_build_variant,'')='' AND COALESCE(h.kernel,'') LIKE '2.%' " +
		"THEN 'legacy' ELSE COALESCE(h.agent_build_variant,'') END"
	hashExpr := "lower(COALESCE(h.agent_build_hash,''))"
	versionExpr := "COALESCE(NULLIF(h.agent_build_version,''), h.agent_version, '')"
	versionMatch := versionExpr + " = " + pq.QuoteLiteral(strings.TrimSpace(resolver.Version))
	latest := versionMatch
	if len(targets) > 0 {
		rows := make([]string, 0, len(targets))
		for _, t := range targets {
			rows = append(rows, "("+pq.QuoteLiteral(t.osName)+","+pq.QuoteLiteral(t.arch)+","+
				pq.QuoteLiteral(t.variant)+","+pq.QuoteLiteral(t.hash)+")")
		}
		values := "(VALUES " + strings.Join(rows, ",") + ") AS t(os,arch,variant,hash)"
		where := " WHERE t.os=" + osExpr + " AND t.arch=" + archExpr + " AND t.variant=" + variantExpr
		match := "EXISTS (SELECT 1 FROM " + values + where + ")"
		hashMatch := "EXISTS (SELECT 1 FROM " + values + where + " AND t.hash=" + hashExpr + ")"
		latest = "(" + hashMatch + " OR (NOT " + match + " AND " + versionMatch + "))"
	}
	return "(COALESCE(h.agent_id,'')<>'' AND NOT (" + latest + "))"
}

// ListHosts 主机列表，支持关键字与分组过滤（?q=&app_code=&os_family=&page=&size=）。
func ListHosts(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d := hostOfflineAfter(s)
		q := r.URL.Query()
		whereSQL, args, i := hostListFilter(s, r)

		page := atoiDefault(q.Get("page"), 1)
		size := atoiDefault(q.Get("size"), 20)
		if size > 500 {
			size = 500
		}
		// 防止 page 极大时 (page-1)*size 溢出；count 之后再按实际总页数夹紧。
		if page > 10_000_000 {
			page = 10_000_000
		}

		var total int
		if err := s.DB.QueryRowContext(r.Context(),
			"SELECT COUNT(1) FROM hosts h"+whereSQL, args...).Scan(&total); err != nil {
			httpx.FailErr(w, http.StatusInternalServerError, err)
			return
		}
		pages := (total + size - 1) / size
		if pages < 1 {
			pages = 1
		}
		if page > pages {
			// 删除最后一页数据或用户直接改 URL 时，落到最后一页而不是返回空列表。
			page = pages
		}
		offset := (page - 1) * size

		listArgs := append(append([]any{}, args...), size, offset)
		rows, err := s.DB.QueryContext(r.Context(),
			`SELECT h.id, h.ip, COALESCE(h.exit_ip,''), COALESCE(h.tunnel_ip,''),
			        COALESCE(h.server_url_override,''), COALESCE(h.server_url_auto,false),
			        COALESCE(h.agent_server_url,''), COALESCE(h.agent_default_server_url,''),
			        h.tunnel_check_ok, COALESCE(h.tunnel_check_source,''), h.tunnel_check_at,
			        COALESCE(h.tunnel_check_latency_ms,0), COALESCE(h.tunnel_check_detail,''),
			        COALESCE(h.custom_fields,'{}'::jsonb),
			        h.hostname, h.os_family, h.os_type, h.arch, h.account, h.app_code,
			        h.biz_group, h.department, h.vendor, h.host_type, COALESCE(h.agent_id,''),
			        h.agent_version, COALESCE(h.agent_build_version,''), COALESCE(h.agent_build_hash,''),
			        COALESCE(h.agent_build_variant,''), h.agent_status, h.source, h.last_seen,
			        h.maintenance_until, COALESCE(h.maintenance_reason,'')
			   FROM hosts h`+whereSQL+
				" ORDER BY h.ip LIMIT $"+strconv.Itoa(i)+" OFFSET $"+strconv.Itoa(i+1), listArgs...)
		if err != nil {
			httpx.FailErr(w, http.StatusInternalServerError, err)
			return
		}
		defer rows.Close()

		list := []Host{}
		for rows.Next() {
			var h Host
			var checkOK sql.NullBool
			var checkAt sql.NullTime
			var lastSeen sql.NullTime
			var maintenanceUntil sql.NullTime
			var customRaw []byte
			if err := rows.Scan(&h.ID, &h.IP, &h.ExitIP, &h.TunnelIP, &h.ServerURLOverride,
				&h.ServerURLIsAuto, &h.AgentServerURL, &h.DefaultServerURL,
				&checkOK, &h.TunnelCheckSource, &checkAt,
				&h.TunnelCheckLatencyMS, &h.TunnelCheckDetail, &customRaw,
				&h.Hostname, &h.OSFamily, &h.OSType, &h.Arch,
				&h.Account, &h.AppCode, &h.BizGroup, &h.Department, &h.Vendor, &h.HostType,
				&h.AgentID, &h.AgentVersion, &h.AgentBuildVersion, &h.AgentBuildHash,
				&h.AgentBuildVariant, &h.AgentStatus, &h.Source, &lastSeen,
				&maintenanceUntil, &h.MaintenanceReason); err != nil {
				httpx.FailErr(w, http.StatusInternalServerError, err)
				return
			}
			// 计算有效状态：
			//   - 维护/升级租约内（maintenance_until > NOW()）不覆盖为 offline，
			//     保留 upgrading/restarting，避免升级重启窗口被误判掉线；
			//   - 无租约且 last_seen 超时（且有 agent_id）→ offline；
			//   - 没有 agent_id 的主机（来自 Consul 同步）保持 unknown。
			if maintenanceUntil.Valid {
				t := maintenanceUntil.Time
				h.MaintenanceUntil = &t
				h.Maintenance = t.After(time.Now())
			}
			if h.AgentID != "" {
				if h.Maintenance {
					if h.AgentStatus == "" {
						h.AgentStatus = "upgrading"
					}
				} else if !lastSeen.Valid || time.Since(lastSeen.Time) > d {
					h.AgentStatus = "offline"
				}
			}
			if h.AgentStatus == "" {
				h.AgentStatus = "unknown"
			}
			if checkOK.Valid {
				v := checkOK.Bool
				h.TunnelCheckOK = &v
			}
			if checkAt.Valid {
				t := checkAt.Time
				h.TunnelCheckAt = &t
			}
			if len(customRaw) > 0 {
				_ = json.Unmarshal(customRaw, &h.CustomFields)
			}
			list = append(list, h)
		}
		if err := rows.Err(); err != nil {
			httpx.FailErr(w, http.StatusInternalServerError, err)
			return
		}

		// 当前页 Agent 的最近一次自升级状态（单独查询，避免主机列表 JOIN commands 放大行数）。
		agentIDs := make([]string, 0, len(list))
		for _, h := range list {
			if h.AgentID != "" {
				agentIDs = append(agentIDs, h.AgentID)
			}
		}
		type updateInfo struct {
			Status string
			Stage  string
			Log    string
			At     time.Time
		}
		statuses := map[string]updateInfo{}
		if len(agentIDs) > 0 {
			srows, err := s.DB.QueryContext(r.Context(), `
				SELECT DISTINCT ON (agent_id) agent_id, status,
				       COALESCE(last_stage,''),
				       left(COALESCE(log,''), 4096),
				       COALESCE(finished_at, last_stage_at, created_at)
				FROM commands
				WHERE agent_id = ANY($1) AND type='self_update'
				ORDER BY agent_id, id DESC`, pq.Array(agentIDs))
			if err == nil {
				defer srows.Close()
				for srows.Next() {
					var id string
					var info updateInfo
					if err := srows.Scan(&id, &info.Status, &info.Stage, &info.Log, &info.At); err == nil {
						statuses[id] = info
					}
				}
				// 自升级状态属于附加信息，查询失败不影响主机列表返回。
				_ = srows.Err()
			}
		}
		for idx := range list {
			if v, ok := statuses[list[idx].AgentID]; ok {
				at := v.At
				list[idx].AgentUpdateStatus = v.Status
				list[idx].AgentUpdateStage = v.Stage
				list[idx].AgentUpdateLog = v.Log
				list[idx].AgentUpdateAt = &at
			}
		}

		targetVersion := s.Version
		if targetVersion == "" {
			targetVersion = "dev"
		}
		autoUpdate := false
		if s.Settings != nil {
			autoUpdate = s.Settings.Snapshot().Agent.AutoUpdate
		}
		httpx.OK(w, map[string]any{
			"total": total, "list": list, "page": page, "size": size, "pages": pages,
			"agent_target_version": targetVersion,
			"agent_auto_update":    autoUpdate,
		})
	}
}

// SyncHosts 手动触发 Consul 同步（可选依赖，未启用返回提示）。
func SyncHosts(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cli := s.Consul()
		if cli == nil {
			httpx.Fail(w, http.StatusServiceUnavailable, "Consul 未启用或不可用，可在设置页配置后重试")
			return
		}
		snap := s.Settings.Snapshot()
		res, err := s.Syncer.SyncFromConsul(r.Context(), cli,
			snap.Consul.CleanupMissing, snap.Consul.Concurrency)
		if errors.Is(err, synclogic.ErrSyncInProgress) {
			httpx.Fail(w, http.StatusConflict, "已有同步任务正在执行，请稍后重试")
			return
		}
		if err != nil {
			auditOp(s, r, audit.ActionHostSync, "host", "", "", err)
			httpx.FailErr(w, http.StatusBadGateway, fmt.Errorf("同步失败: %w", err))
			return
		}
		// 同步完成后自动合并重复主机。
		merged, mergeErr := hostmerge.AutoMergeAll(r.Context(), s.DB)
		if mergeErr != nil {
			log.Printf("⚠️ Consul 同步后自动合并重复主机失败: %v", mergeErr)
		}
		auditOpDetails(s, r, audit.ActionHostSync, "host", "", "consul", nil,
			map[string]any{
				"services": res.Services, "instances": res.Instances,
				"upserted": res.Upserted, "deleted": res.Deleted,
				"partial": res.Partial, "cleanup_skipped": res.CleanupSkipped,
			}, nil)
		httpx.OK(w, map[string]any{
			"services": res.Services, "instances": res.Instances,
			"upserted": res.Upserted, "deleted": res.Deleted,
			"partial": res.Partial, "cleanup_skipped": res.CleanupSkipped,
			"merged_hosts": merged, "duration": res.Duration.String(),
		})
	}
}

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return def
}
