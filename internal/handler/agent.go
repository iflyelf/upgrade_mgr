// Agent 网关 handlers：注册、心跳、长轮询取件、ack、stage、report。
package handler

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iflyelf/upgrade_mgr/internal/auth"
	"github.com/iflyelf/upgrade_mgr/internal/logic/agentgw"
	"github.com/iflyelf/upgrade_mgr/internal/logic/hostmerge"
	"github.com/iflyelf/upgrade_mgr/internal/middleware"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/audit"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/hostnet"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/httpx"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/netutil"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/safepath"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/tunnelprobe"
	"github.com/iflyelf/upgrade_mgr/internal/protocol"
	"github.com/iflyelf/upgrade_mgr/internal/svc"
)

// AgentRegister Agent 注册（换取 token + secret）。
func AgentRegister(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RegisterRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.Fail(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		arch := strings.ToLower(strings.TrimSpace(req.Arch))
		// 架构白名单：amd64/arm64/arm/386，可带 -legacy 后缀
		if !isValidArch(arch) {
			httpx.Fail(w, http.StatusBadRequest, "不支持的架构")
			return
		}
		// 安全：绝不信任请求体中的 req.IP。
		// 否则攻击者可传入他人 IP，借 hosts 表 ON CONFLICT(ip) DO UPDATE
		// 改写该主机的 agent_id，从而劫持并接收本应发往该主机的升级指令。
		// 出口 IP（req.ExitIP）仅用于匹配存量主机（多网卡身份），
		// 且需通过来源 IP / 主机名交叉校验；真正的认证仍是一次性 enroll token。
		ip := clientIP(s, r)

		snap := s.ConfigSnapshot()
		hostname := cleanAgentText(req.Hostname, 255)
		// 注册来源排查：远程地址、XFF、X-Real-IP 与最终采用的 IP 一起记录。
		// 若 resolved 仍是 127.0.0.1，检查 Nginx 是否传递 XFF 以及受信代理列表。
		log.Printf("Agent 注册来源: host=%q remote=%s resolved=%s xff=%q x_real_ip=%q trust_proxy=%v trusted=%v",
			hostname, r.RemoteAddr, ip,
			r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Real-IP"),
			snap.Server.TrustProxy, snap.Server.TrustedProxies)
		osName := strings.ToLower(cleanAgentText(req.OS, 64))
		osVersion := cleanAgentText(req.OSVersion, 64)
		kernel := cleanAgentText(req.Kernel, 128)
		supervisor := cleanAgentText(req.Supervisor, 32)
		agentVersion := cleanAgentText(req.AgentVersion, 64)

		// 未上报签名能力的旧 Agent 默认 id，保持“服务端升级不要求重装 Agent”。
		signatureModes := protocol.NormalizeSignatureModes(req.SignatureModes)
		if len(signatureModes) == 0 {
			signatureModes = []string{protocol.SignatureModeID}
		}
		capabilities := protocol.NormalizeCapabilities(req.Capabilities)
		buildVersion, buildHash, buildVariant := normalizeAgentBuild(req.BuildVersion, req.BuildHash, req.BuildVariant)
		buildVersion = cleanAgentText(buildVersion, 128)

		agentID := randHex(16)
		token := randHex(32)
		secret := randHex(32)

		// 注册的多次写入必须原子化：
		//   - 一次性令牌消费、主机绑定、Agent 创建要么全部成功、要么全部回滚；
		//   - 避免失败时留下孤儿 Agent 或白白消耗令牌；
		//   - hosts.ip 全局唯一，跨租户注册必须被拒绝，防止 NAT 后的同 IP
		//     用其他租户令牌劫持本租户主机的 agent_id。
		ctx := r.Context()
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
			httpx.Fail(w, http.StatusInternalServerError, "注册失败")
			return
		}
		defer tx.Rollback()

		// 出口 IP 由 Agent 按路由探测上报。多网卡主机以出口 IP 作为匹配存量
		// 主机的优先身份，避免不同网卡/路由导致来源 IP 变化时重复建档；
		// 来源 IP 与主机名仅作为兜底与防误合并校验。
		exitIP := hostnet.NormalizeExitIP(req.ExitIP)

		tenantID := int64(1)
		// 同一 IP 的注册串行化：避免并发重复注册为同一主机写入多个 Agent。
		// 事务级 advisory lock 在 commit/rollback 时自动释放。
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, ip); err != nil {
			auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
			httpx.Fail(w, http.StatusInternalServerError, "注册失败")
			return
		}
		// 出口 IP 也可能被用来匹配存量主机，同样串行化，避免并发重复建档。
		if exitIP != "" && exitIP != ip {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, exitIP); err != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
		}
		// 校验并消费一次性/自动化注册令牌（默认要求；内网可信可关闭）。
		if snap.Agent.RequireEnrollToken {
			tid, ok := consumeEnrollTokenTx(ctx, tx, req.EnrollToken, ip)
			if !ok {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip,
					fmt.Errorf("无效、已过期或已失效的注册令牌"))
				httpx.Fail(w, http.StatusUnauthorized, "无效、已过期或已失效的注册令牌")
				return
			}
			tenantID = tid
		}

		// 查找现有主机：手工隧道 IP 优先（管理员显式身份），其次出口 IP
		// （多网卡场景下的稳定地址），再其次来源 IP，最后主机名
		// （仅未绑定 Agent 的唯一主机）。命中后更新原主机（保留原 ip），
		// 而不是新建重复行。
		var hostID, hostTenant int64

		// 0) 手工隧道 IP 优先：管理员显式填写的 tunnel_ip 是强身份，
		//    来源 IP 或出口 IP 命中它时直接绑定该主机（保留手工值）。
		if ip != "" || exitIP != "" {
			rows, qerr := tx.QueryContext(ctx, `
				SELECT id, tenant_id, COALESCE(hostname,''), (tunnel_ip=$1) AS exact
				FROM hosts
				WHERE tunnel_ip <> ''
				  AND (tunnel_ip=$1 OR ($2 <> '' AND tunnel_ip=$2))
				ORDER BY exact DESC, id
				FOR UPDATE`, ip, exitIP)
			if qerr != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, qerr)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
			var ids, tenants []int64
			var candHostnames []string
			for rows.Next() {
				var id, tenant int64
				var hn string
				var isExact bool
				if scanErr := rows.Scan(&id, &tenant, &hn, &isExact); scanErr != nil {
					rows.Close()
					auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, scanErr)
					httpx.Fail(w, http.StatusInternalServerError, "注册失败")
					return
				}
				ids = append(ids, id)
				tenants = append(tenants, tenant)
				candHostnames = append(candHostnames, hn)
				if isExact {
					hostID, hostTenant = id, tenant
				}
			}
			rows.Close()
			if rowsErr := rows.Err(); rowsErr != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, rowsErr)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
			if hostID == 0 && len(ids) == 1 {
				hostID, hostTenant = ids[0], tenants[0]
			}
			if hostID == 0 && len(ids) > 1 {
				// 隧道 IP 是唯一地址：自动合并重复记录后继续注册。
				target, tenant, mergeErr := mergeRegisterCandidates(ctx, tx, ids, exitIP)
				if mergeErr != nil {
					auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, mergeErr)
					httpx.Fail(w, http.StatusInternalServerError, "合并重复主机失败")
					return
				}
				hostID, hostTenant = target, tenant
			}
			_ = candHostnames
		}

		// 1) 出口 IP 优先。
		if hostID == 0 && exitIP != "" {
			rows, qerr := tx.QueryContext(ctx, `
				SELECT id, tenant_id, COALESCE(hostname,''), (ip=$1) AS exact
				FROM hosts
				WHERE (ip=$1 OR exit_ip=$1)
				  AND (ip=$1 OR COALESCE(agent_id,'')='' OR hostname=$2)
				ORDER BY exact DESC, id
				FOR UPDATE`, exitIP, hostname)
			if qerr != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, qerr)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
			var ids, tenants []int64
			var candHostnames []string
			for rows.Next() {
				var id, tenant int64
				var hn string
				var isExact bool
				if scanErr := rows.Scan(&id, &tenant, &hn, &isExact); scanErr != nil {
					rows.Close()
					auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, scanErr)
					httpx.Fail(w, http.StatusInternalServerError, "注册失败")
					return
				}
				ids = append(ids, id)
				tenants = append(tenants, tenant)
				candHostnames = append(candHostnames, hn)
				if isExact {
					hostID, hostTenant = id, tenant
				}
			}
			rows.Close()
			if rowsErr := rows.Err(); rowsErr != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, rowsErr)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
			if hostID == 0 && len(ids) == 1 {
				hostID, hostTenant = ids[0], tenants[0]
			}
			if hostID == 0 && len(ids) > 1 {
				// 出口 IP 可能被 NAT 后的多台机器共享：只有所有候选主机名
				// 都与本次注册一致时才自动合并，避免把不同机器合并。
				sameHost := hostname != ""
				for _, hn := range candHostnames {
					if !strings.EqualFold(strings.TrimSpace(hn), hostname) {
						sameHost = false
						break
					}
				}
				if !sameHost {
					auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip,
						fmt.Errorf("出口 IP %s 匹配到 %d 台主机且主机名不一致", exitIP, len(ids)))
					httpx.Fail(w, http.StatusConflict,
						"存在多台主机使用同一出口 IP 且主机名不一致，请先清理重复记录后再接入")
					return
				}
				target, tenant, mergeErr := mergeRegisterCandidates(ctx, tx, ids, exitIP)
				if mergeErr != nil {
					auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, mergeErr)
					httpx.Fail(w, http.StatusInternalServerError, "合并重复主机失败")
					return
				}
				hostID, hostTenant = target, tenant
			}
		}

		// 2) 来源 IP 兜底（旧 Agent 未上报出口 IP，或清单里还没有出口地址）。
		if hostID == 0 {
			err := tx.QueryRowContext(ctx,
				`SELECT id, tenant_id FROM hosts WHERE ip=$1 FOR UPDATE`, ip).
				Scan(&hostID, &hostTenant)
			if err != nil && err != sql.ErrNoRows {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
		}

		// 3) 主机名兜底：仅匹配「尚未绑定 Agent」的唯一主机，避免把不同机器合并。
		if hostID == 0 && hostname != "" {
			rows, qerr := tx.QueryContext(ctx, `
				SELECT id, tenant_id FROM hosts
				WHERE hostname=$1 AND COALESCE(agent_id,'')=''
				ORDER BY id LIMIT 2
				FOR UPDATE`, hostname)
			if qerr != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, qerr)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
			var ids, tenants []int64
			for rows.Next() {
				var id, tenant int64
				if scanErr := rows.Scan(&id, &tenant); scanErr != nil {
					rows.Close()
					auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, scanErr)
					httpx.Fail(w, http.StatusInternalServerError, "注册失败")
					return
				}
				ids = append(ids, id)
				tenants = append(tenants, tenant)
			}
			rows.Close()
			if rowsErr := rows.Err(); rowsErr != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, rowsErr)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
			if len(ids) == 1 {
				hostID, hostTenant = ids[0], tenants[0]
			}
		}

		if hostID > 0 {
			if hostTenant != tenantID {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip,
					fmt.Errorf("主机属于其他租户"))
				httpx.Fail(w, http.StatusConflict, "该 IP 已属于其他租户，拒绝注册")
				return
			}
			// 更新现有主机：保留原 ip（清单地址），只绑定 Agent 与运行信息。
			// 主机名以 Consul/consul_mgr 数据为准：已有清单主机名时不被 Agent 覆盖；
			// 清单主机名为空时才用上报值补齐。source 也保留清单来源，避免合并时丢优先级。
			if _, err = tx.ExecContext(ctx, `UPDATE hosts SET
					hostname=CASE
						WHEN (COALESCE(source,'') IN ('consul','consul_mgr') OR COALESCE(consul_node,'') <> '')
						     AND COALESCE(hostname,'') <> '' THEN hostname
						ELSE $2 END,
					os_family=COALESCE(NULLIF($3::text,''),os_family::text),
					os_type=CASE
						WHEN LOWER(COALESCE(NULLIF($3::text,''),os_family))='windows' THEN 'windows'
						WHEN COALESCE(NULLIF($3::text,''),os_family)<>'' THEN 'linux'
						ELSE os_type END,
					os_version=COALESCE(NULLIF($4,''),os_version),
					arch=COALESCE(NULLIF($5,''),arch),
					kernel=COALESCE(NULLIF($6,''),kernel),
					agent_id=$7,
					agent_version=$8,
					agent_build_version=$9,
					agent_build_hash=$10,
					agent_build_variant=$11,
					exit_ip=CASE WHEN $12<>'' THEN $12 ELSE exit_ip END,
					agent_status='online',
					supervisor=$13,
					source=CASE WHEN COALESCE(source,'') IN ('','agent') THEN 'agent' ELSE source END,
					last_seen=NOW()
				WHERE id=$1`,
				hostID, hostname, osName, osVersion, arch, kernel, agentID, agentVersion,
				buildVersion, buildHash, buildVariant, exitIP, supervisor); err != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
		} else {
			// 未找到现有主机：按来源 IP 新建（并发时 ON CONFLICT 兜底）。
			err = tx.QueryRowContext(ctx, `INSERT INTO hosts (ip, hostname, os_family, os_type, os_version, arch, kernel, agent_id, agent_version,
					agent_build_version, agent_build_hash, agent_build_variant, exit_ip, agent_status, supervisor, source, last_seen, tenant_id)
				VALUES ($1,$2,$3::text,
				        CASE WHEN LOWER($3::text)='windows' THEN 'windows' WHEN COALESCE($3::text,'')<>'' THEN 'linux' ELSE '' END,
				        $4,$5,$6,$7,$8,$9,$10,$11,$12,'online',$13,'agent',NOW(),$14)
				ON CONFLICT (ip) DO UPDATE SET
					hostname=CASE
						WHEN (COALESCE(hosts.source,'') IN ('consul','consul_mgr') OR COALESCE(hosts.consul_node,'') <> '')
						     AND COALESCE(hosts.hostname,'') <> '' THEN hosts.hostname
						ELSE EXCLUDED.hostname END,
					os_family=COALESCE(NULLIF(EXCLUDED.os_family,''),hosts.os_family),
					os_type=CASE
						WHEN LOWER(COALESCE(EXCLUDED.os_family,''))='windows' THEN 'windows'
						WHEN COALESCE(EXCLUDED.os_family,'')<>'' THEN 'linux'
						ELSE hosts.os_type END,
					arch=COALESCE(NULLIF(EXCLUDED.arch,''),hosts.arch), agent_id=EXCLUDED.agent_id,
					agent_version=EXCLUDED.agent_version,
					agent_build_version=EXCLUDED.agent_build_version,
					agent_build_hash=EXCLUDED.agent_build_hash,
					agent_build_variant=EXCLUDED.agent_build_variant,
					exit_ip=CASE WHEN EXCLUDED.exit_ip<>'' THEN EXCLUDED.exit_ip ELSE hosts.exit_ip END,
					agent_status='online', supervisor=EXCLUDED.supervisor,
					source=CASE WHEN COALESCE(hosts.source,'') IN ('','agent') THEN 'agent' ELSE hosts.source END,
					last_seen=NOW()
				WHERE hosts.tenant_id = EXCLUDED.tenant_id
				RETURNING id`,
				ip, hostname, osName, osVersion, arch, kernel, agentID, agentVersion,
				buildVersion, buildHash, buildVariant, exitIP, supervisor, tenantID).Scan(&hostID)
			if err == sql.ErrNoRows {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip,
					fmt.Errorf("IP 已属于其他租户"))
				httpx.Fail(w, http.StatusConflict, "该 IP 已属于其他租户，拒绝注册")
				return
			}
			if err != nil {
				auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
				httpx.Fail(w, http.StatusInternalServerError, "注册失败")
				return
			}
		}

		// 注册即视为重新接入：撤销同 IP / 同主机上的旧 Agent 凭据，避免重装/换机后
		// 旧 token 仍然有效。放在主机 upsert 之后，保持 hosts -> agents 的
		// 加锁顺序（与 HostDelete/心跳一致），避免并发时死锁。
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM agents WHERE ip=$1 OR host_id=$2`, ip, hostID); err != nil {
			auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
			httpx.Fail(w, http.StatusInternalServerError, "注册失败")
			return
		}

		// 安全：token 仅存哈希（SHA-256，token 为 256bit 随机，抗爆破）；明文只回给 Agent 一次。
		_, err = tx.ExecContext(ctx, `INSERT INTO agents (agent_id, host_id, ip, token_hash, secret, arch, os, agent_version, supervisor, signature_modes, capabilities, build_version, build_hash, build_variant, status, last_heartbeat_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'online',NOW())`,
			agentID, hostID, ip, agentgw.HashToken(token), secret, arch, osName, agentVersion, supervisor,
			strings.Join(signatureModes, ","), strings.Join(capabilities, ","), buildVersion, buildHash, buildVariant)
		if err != nil {
			auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
			httpx.Fail(w, http.StatusInternalServerError, "注册失败")
			return
		}
		if err := tx.Commit(); err != nil {
			auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", ip, err)
			httpx.Fail(w, http.StatusInternalServerError, "注册失败")
			return
		}

		auditAnon(s, r, audit.ActionAgentRegister, hostname, "agent", agentID, nil)
		maybeAutoUpdateAgent(s, r, agentID)
		httpx.OK(w, protocol.RegisterResponse{AgentID: agentID, Token: token, Secret: secret})
	}
}

// AgentHeartbeat 心跳（需认证，agentID 从认证上下文获取，防伪造）。
func AgentHeartbeat(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		agentID := middleware.GetAgentID(r)
		if agentID == "" {
			httpx.Fail(w, http.StatusUnauthorized, "未认证")
			return
		}
		var req protocol.HeartbeatRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.Fail(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		status := normalizeAgentStatus(req.Status)
		// 签名能力与功能能力：只在本次上报非空时更新，旧 Agent 不覆盖数据库值。
		modes, caps := "", ""
		if len(req.SignatureModes) > 0 {
			if m := protocol.NormalizeSignatureModes(req.SignatureModes); len(m) > 0 {
				modes = strings.Join(m, ",")
			}
		}
		if len(req.Capabilities) > 0 {
			if c := protocol.NormalizeCapabilities(req.Capabilities); len(c) > 0 {
				caps = strings.Join(c, ",")
			}
		}
		buildVersion, buildHash, buildVariant := normalizeAgentBuild(req.BuildVersion, req.BuildHash, req.BuildVariant)
		// 维护窗口内不覆盖 upgrading 状态；RETURNING server_url_override 顺便取出
		// 该主机的连接地址覆盖，避免每次心跳多一次查询。
		//
		// 先更新 hosts、再更新 agents：与 Agent 注册/HostDelete 的
		// hosts -> agents 加锁顺序一致，避免与注册并发时形成死锁环。
		var (
			serverURLOverride string
			checkRequested    sql.NullTime
		)
		_ = s.DB.QueryRowContext(r.Context(), `UPDATE hosts SET last_seen=NOW(),
			agent_status=CASE WHEN maintenance_until IS NOT NULL AND maintenance_until>NOW() THEN agent_status ELSE $2 END,
			agent_version=CASE WHEN $3<>'' THEN $3 ELSE agent_version END,
			agent_build_version=CASE WHEN $3<>'' THEN $3 ELSE agent_build_version END,
			agent_build_hash=CASE WHEN $4<>'' THEN $4 ELSE agent_build_hash END,
			agent_build_variant=CASE WHEN $3<>'' THEN $5 ELSE agent_build_variant END,
			exit_ip=CASE WHEN $6<>'' THEN $6 ELSE exit_ip END,
			agent_server_url=CASE WHEN $7<>'' THEN $7 ELSE agent_server_url END,
			agent_default_server_url=CASE WHEN $8<>'' THEN $8 ELSE agent_default_server_url END
			WHERE agent_id=$1
			RETURNING COALESCE(server_url_override,''), tunnel_check_requested_at`, agentID, status, buildVersion, buildHash, buildVariant,
			hostnet.NormalizeExitIP(req.ExitIP),
			normalizeServerURL(req.AgentServerURL), normalizeServerURL(req.AgentDefaultServerURL)).
			Scan(&serverURLOverride, &checkRequested)
		// 旧 Agent 不上报 build_hash：不能用空值覆盖已有构建信息。
		// 新 Agent 上报 build_hash 后，即使 variant 为空也会写回（普通构建）。
		_, _ = s.DB.ExecContext(r.Context(), `UPDATE agents SET last_heartbeat_at=NOW(), status=$2,
			agent_version=CASE WHEN $3<>'' THEN $3 ELSE agent_version END,
			host_id=COALESCE(host_id,(SELECT id FROM hosts WHERE agent_id=$1 ORDER BY id LIMIT 1)),
			signature_modes=CASE WHEN $6<>'' THEN $6 ELSE signature_modes END,
			capabilities=CASE WHEN $7<>'' THEN $7 ELSE capabilities END,
			build_version=CASE WHEN $3<>'' THEN $3 ELSE build_version END,
			build_hash=CASE WHEN $4<>'' THEN $4 ELSE build_hash END,
			build_variant=CASE WHEN $4<>'' THEN $5 ELSE build_variant END
			WHERE agent_id=$1`, agentID, status, buildVersion, buildHash, buildVariant, modes, caps)
		// 历史数据修正：旧版本经 Nginx 注册时 hosts.ip 可能被写成 127.0.0.1。
		// 若本次心跳已能解析出真实来源 IP，自动把该主机的注册来源迁移过去，
		// 无需删除主机后重新注册。
		migrateLoopbackHostIP(r.Context(), s.DB, agentID, clientIP(s, r))
		// 自升级命令在 Agent 退出前无法上报 success，由新版本心跳按目标 SHA256 确认。
		if buildHash != "" {
			markSelfUpdateSuccess(r.Context(), s.DB, agentID, buildHash)
		}
		maybeAutoUpdateAgent(s, r, agentID)
		// 主机侧回连自检：Agent 在上一轮被要求拨测后，本轮心跳带回结果。
		if req.TunnelCheck != nil && req.TunnelCheck.URL != "" {
			saveAgentTunnelCheck(r.Context(), s.DB, agentID, protocolTunnelCheck(*req.TunnelCheck))
		}
		// 隧道地址：管理员为该主机配置过则在响应中下发，Agent 自动切换。
		// 每次心跳下发 clock_skew：设置页修改后，Agent 最迟一个心跳周期内生效。
		snap := s.Settings.Snapshot()
		resp := protocol.HeartbeatResponse{
			ServerURL: resolveServerURLOverride(s, r, serverURLOverride,
				normalizeServerURL(req.AgentDefaultServerURL)),
			ClockSkew: strings.TrimSpace(snap.Agent.ClockSkew),
		}
		if checkRequested.Valid {
			if time.Since(checkRequested.Time) < agentCheckWindow && resp.ServerURL != "" {
				// 仍在校验窗口内：继续下发待测地址，直到 Agent 回报结果。
				resp.TunnelCheckURL = resp.ServerURL
			} else {
				// 超时未回报（主机离线/旧 Agent 不支持）：清除标记，保留平台侧结论。
				_, _ = s.DB.ExecContext(r.Context(),
					`UPDATE hosts SET tunnel_check_requested_at=NULL WHERE agent_id=$1`, agentID)
			}
		}
		httpx.OK(w, resp)
	}
}

// resolveServerURLOverride 返回该主机应切换到的连接地址（未配置返回空串）。
//
// 该地址只是 Agent 的连接入口覆盖，与隧道建立无关。允许只填 IP 或 IP:端口，
// 此时按 Agent 上报的默认地址补齐协议与端口；Agent 未上报默认地址时
// 退化为设置页的 external_url。
func resolveServerURLOverride(s *svc.ServiceContext, r *http.Request, override, agentDefault string) string {
	raw := strings.TrimSpace(override)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		return hostnet.ResolveServerURL(raw, "")
	}
	fallback := agentDefault
	if fallback == "" && s.Settings != nil {
		snap := s.Settings.Snapshot()
		fallback = strings.TrimRight(strings.TrimSpace(snap.Server.ExternalURL), "/")
	}
	return hostnet.ResolveServerURL(raw, fallback)
}

// protocolTunnelCheck 把 Agent 上报的自检结果转成拨测结果（用于统一落库）。
func protocolTunnelCheck(r protocol.TunnelCheckResult) tunnelprobe.Result {
	res := tunnelprobe.Result{Target: r.URL, OK: r.OK, LatencyMS: r.LatencyMS}
	if !r.OK {
		res.Hint = r.Detail
	}
	return res
}

// normalizeServerURL 校验 Agent 上报的服务端地址（只允许 http/https 绝对地址）。
func normalizeServerURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 512 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.TrimRight(raw, "/")
}

// AgentPoll 长轮询取指令（需认证，原子取件；无指令则挂起至 poll_hold 秒或 ctx 取消）。
func AgentPoll(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		agentID := middleware.GetAgentID(r)
		if agentID == "" {
			httpx.Fail(w, http.StatusUnauthorized, "未认证")
			return
		}
		var req protocol.PollRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.Fail(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		hold := s.ConfigSnapshot().Agent.PollHold
		if hold <= 0 {
			hold = 20
		}
		deadline := time.Now().Add(time.Duration(hold) * time.Second)
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			cmd, err := s.AgentGW.Dequeue(r.Context(), agentID)
			if err != nil {
				httpx.FailErr(w, http.StatusInternalServerError, err)
				return
			}
			if cmd != nil {
				httpx.OK(w, protocol.PollResponse{HasCommand: true, Command: cmd})
				return
			}
			if time.Now().After(deadline) {
				httpx.OK(w, protocol.PollResponse{HasCommand: false})
				return
			}
			select {
			case <-r.Context().Done():
				httpx.OK(w, protocol.PollResponse{HasCommand: false})
				return
			case <-ticker.C:
			}
		}
	}
}

// AgentCommandAck 指令确认（需认证）。
func AgentCommandAck(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		agentID := middleware.GetAgentID(r)
		if agentID == "" {
			httpx.Fail(w, http.StatusUnauthorized, "未认证")
			return
		}
		var req protocol.AckRequest
		_ = httpx.DecodeJSON(r, &req)
		cmdID := r.PathValue("id")
		if err := s.AgentGW.Ack(r.Context(), agentID, cmdID, req.Status, req.Reason); err != nil {
			httpx.FailErr(w, http.StatusInternalServerError, err)
			return
		}
		httpx.OK(w, nil)
	}
}

// AgentCommandStage 阶段上报（需认证，enter_maintenance 申请维护租约）。
func AgentCommandStage(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		agentID := middleware.GetAgentID(r)
		if agentID == "" {
			httpx.Fail(w, http.StatusUnauthorized, "未认证")
			return
		}
		var req protocol.StageRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.Fail(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		cmdID := r.PathValue("id")
		if req.Stage == protocol.StageMaintenance {
			if err := s.AgentGW.EnterMaintenance(r.Context(), agentID, req.ExpectedSeconds, req.WillRestart); err != nil {
				httpx.FailErr(w, http.StatusInternalServerError, err)
				return
			}
		}
		// 阶段日志：进入维护窗口也记录，任务详情页能看到完整执行链路。
		if err := s.AgentGW.UpdateStage(r.Context(), agentID, cmdID, req.Stage, req.Message); err != nil {
			httpx.FailErr(w, http.StatusInternalServerError, err)
			return
		}
		httpx.OK(w, nil)
	}
}

// AgentCommandReport 结果/进度上报（需认证）。
func AgentCommandReport(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		agentID := middleware.GetAgentID(r)
		if agentID == "" {
			httpx.Fail(w, http.StatusUnauthorized, "未认证")
			return
		}
		var req protocol.ReportRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.Fail(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		cmdID := r.PathValue("id")
		if err := s.AgentGW.Report(r.Context(), agentID, cmdID, req); err != nil {
			httpx.FailErr(w, http.StatusInternalServerError, err)
			return
		}
		httpx.OK(w, nil)
	}
}

// AgentEnrollToken 生成一次性注册令牌（管理员专用，需认证）。
//
// arch 支持逗号分隔的多架构（如 amd64,arm64）：一次性令牌只能用一次，
// 因此每个架构会分别生成一个独立令牌与安装命令。
func AgentEnrollToken(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		osName := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("os")))
		if osName == "" {
			osName = "linux"
		}
		arches, err := parseEnrollArches(osName, r.URL.Query().Get("arch"))
		if err != nil {
			httpx.Fail(w, http.StatusBadRequest, err.Error())
			return
		}
		snap := s.ConfigSnapshot()
		// TTL 取配置（默认 15m），不再硬编码。
		ttl := 15 * time.Minute
		if d, e := time.ParseDuration(snap.Agent.EnrollTokenTTL); e == nil && d > 0 {
			ttl = d
		}
		expiresAt := time.Now().Add(ttl)
		// 创建者/租户取自认证上下文（此路由已被 RequireAdmin 保护），不再硬编码 "admin"。
		creator := ""
		tenantID := int64(1)
		if u, ok := auth.FromContext(r.Context()); ok && u != nil {
			creator = u.Username
			if u.TenantID > 0 {
				tenantID = u.TenantID
			}
			// superadmin 可为指定租户生成令牌；普通管理员只能用自己租户。
			if u.IsSuperAdmin() {
				if v := strings.TrimSpace(r.URL.Query().Get("tenant_id")); v != "" {
					if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
						tenantID = n
					}
				}
			}
		}
		// 使用设置页热更新后的快照，避免直接读共享 Config 产生数据竞争。
		serverURL := installBaseURL(snap.Server.ExternalURL, r, snap.Server.TrustProxy)
		// 校验 serverURL（防注入）。Linux 命令走 shell，需要额外转义单引号；
		// Windows 命令用 PowerShell 单引号字符串，转义规则不同，故取原始值。
		rawURL, err := validateURL(serverURL)
		if err != nil {
			httpx.Fail(w, http.StatusInternalServerError, "服务器 URL 配置错误")
			return
		}
		safeURL := shellEscape(rawURL)
		force := r.URL.Query().Get("force") == "1"
		// 支持通过 variant=legacy 参数生成旧内核兼容的安装命令（CentOS 6 等）
		variant := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("variant")))
		if variant != "legacy" {
			variant = ""
		}

		tx, err := s.DB.BeginTx(r.Context(), nil)
		if err != nil {
			httpx.FailErr(w, http.StatusInternalServerError, err)
			return
		}
		defer tx.Rollback()

		// 一次请求只生成一个令牌：多架构时命令会在目标机自动识别架构，
		// 一次性令牌仍然只能接入一台主机。
		token := randHex(32)
		hash := agentgw.HashToken(token)
		if _, err := tx.ExecContext(r.Context(),
			`INSERT INTO enroll_tokens (token_hash, expires_at, created_by, tenant_id) VALUES ($1, $2, $3, $4)`,
			hash, expiresAt, creator, tenantID); err != nil {
			auditOp(s, r, audit.ActionEnrollToken, "enroll_token", "", "", err)
			httpx.Fail(w, http.StatusInternalServerError, "生成令牌失败")
			return
		}
		var installCmd, cmdArch string
		if len(arches) > 1 {
			installCmd = buildAutoInstallCommand(safeURL, token, force, allLegacyArches(arches) || variant == "legacy")
			if osName == "windows" {
				installCmd = buildAutoWindowsInstallCommand(rawURL, token, force)
			}
			cmdArch = "auto"
		} else {
			installCmd = buildInstallCommand(safeURL, arches[0], token, force, variant)
			if osName == "windows" {
				installCmd = buildWindowsInstallCommand(rawURL, arches[0], token, force)
			}
			cmdArch = arches[0]
		}
		commands := []agentInstallCommand{{
			Arch: cmdArch, EnrollToken: token, InstallCommand: installCmd,
		}}
		if err := tx.Commit(); err != nil {
			auditOp(s, r, audit.ActionEnrollToken, "enroll_token", "", "", err)
			httpx.Fail(w, http.StatusInternalServerError, "生成令牌失败")
			return
		}
		auditOpDetails(s, r, audit.ActionEnrollToken, "enroll_token", "", "", nil,
			map[string]any{"arches": arches}, nil)

		first := commands[0]
		httpx.OK(w, map[string]any{
			"enroll_token":    first.EnrollToken,
			"expires_in":      int(ttl.Seconds()),
			"os":              osName,
			"arch":            first.Arch,
			"arches":          arches,
			"install_command": first.InstallCommand,
			"base_url":        serverURL,
			"commands":        commands,
		})
	}
}

// installBaseURL 决定安装命令里的服务端地址。
//
// 优先使用设置页/配置文件里的 server.external_url；留空时回退到当前请求
// 的 Host（反向代理场景按 trust_proxy 决定是否采信 X-Forwarded-Proto）。
func installBaseURL(externalURL string, r *http.Request, trustProxy bool) string {
	if v := strings.TrimRight(strings.TrimSpace(externalURL), "/"); v != "" {
		return v
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if trustProxy {
		if p := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); p == "http" || p == "https" {
			scheme = p
		}
	}
	return scheme + "://" + r.Host
}

// agentDownloadCmd 生成“下载 Agent 到 /tmp/upgrade-agent”的 shell 片段。
// 先试 curl，失败（老系统常见 curl/libcurl 版本不匹配）自动切 wget；
// urlExpr 由调用方提供 shell 引号（需要变量展开时用双引号）。
func agentDownloadCmd(urlExpr string) string {
	return "rm -f /tmp/upgrade-agent \\\n" +
		"  && { if command -v curl >/dev/null 2>&1 && curl -fL --connect-timeout 10 --retry 3 -o /tmp/upgrade-agent " + urlExpr + "; then :; " +
		"elif command -v wget >/dev/null 2>&1; then rm -f /tmp/upgrade-agent; wget -c --tries=5 --timeout=30 --waitretry=5 -O /tmp/upgrade-agent " + urlExpr + "; " +
		"else echo 'ERROR: 需要 curl 或 wget 下载 Agent，请先安装其一' >&2; false; fi; }"
}

// buildInstallCommand 生成一键安装命令。
//
// 命令会自动检测内核版本并通过 URL 参数传递给服务端，
// 服务端根据内核版本自动返回对应的二进制（2.x 内核返回 legacy 构建）。
// 下载先试 curl，失败自动切 wget，兼容 curl/libcurl 版本不匹配的老系统。
func buildInstallCommand(safeURL, arch, token string, force bool, variant string) string {
	if variant == "legacy" {
		// 强制使用 legacy 构建
		cmd := agentDownloadCmd("'"+safeURL+"/api/agent/binary/linux-"+arch+"-legacy'") + " \\\n" +
			"  && chmod +x /tmp/upgrade-agent \\\n" +
			"  && /tmp/upgrade-agent install --server '" + safeURL + "' --enroll-token '" + token + "'"
		if force {
			cmd += " --force"
		}
		return cmd
	}

	// 自动检测：先获取内核版本到变量，然后用双引号让 shell 展开变量
	cmd := "KERNEL=$(uname -r) \\\n" +
		"  && " + agentDownloadCmd("\""+safeURL+"/api/agent/binary/linux-"+arch+"?kernel=${KERNEL}\"") + " \\\n" +
		"  && chmod +x /tmp/upgrade-agent \\\n" +
		"  && /tmp/upgrade-agent install --server '" + safeURL + "' --enroll-token '" + token + "'"
	if force {
		cmd += " --force"
	}
	return cmd
}

// allLegacyArches 判断所选架构是否全部为 legacy 变体。
// 多架构自动命令据此决定是否强制使用 legacy 文件；混合选择时交给内核检测。
func allLegacyArches(arches []string) bool {
	if len(arches) == 0 {
		return false
	}
	for _, a := range arches {
		if !strings.HasSuffix(a, "-legacy") {
			return false
		}
	}
	return true
}

// buildAutoInstallCommand 生成自动识别架构的 Linux 安装命令。
// uname -m 映射到 amd64/arm64/arm/386；内核版本通过 ?kernel= 传给服务端，
// 2.x 内核会自动重定向到 *-legacy。forceLegacy 为 true 时直接使用 legacy 文件。
// 下载先试 curl，失败自动切 wget，兼容 curl/libcurl 版本不匹配的老系统。
func buildAutoInstallCommand(safeURL, token string, force, forceLegacy bool) string {
	legacy := ""
	if forceLegacy {
		legacy = "-legacy"
	}
	cmd := `ARCH=$(uname -m) \
  && case "$ARCH" in \
       x86_64|amd64) ARCH=amd64 ;; \
       aarch64|arm64) ARCH=arm64 ;; \
       armv8l|armv7l|armv7|armv6l|armv6) ARCH=arm ;; \
       i386|i486|i586|i686) ARCH=386 ;; \
       *) echo "ERROR: 不支持的架构: $ARCH" >&2; exit 1 ;; \
     esac \
  && KERNEL=$(uname -r) \
  && ` + agentDownloadCmd(`"`+safeURL+`/api/agent/binary/linux-${ARCH}`+legacy+`?kernel=${KERNEL}"`) + ` \
  && chmod +x /tmp/upgrade-agent \
  && /tmp/upgrade-agent install --server '` + safeURL + `' --enroll-token '` + token + `'`
	if force {
		cmd += " --force"
	}
	return cmd
}

// buildAutoWindowsInstallCommand 生成自动识别 amd64/arm64 的 Windows 安装命令。
// Windows 没有 legacy 变体；PROCESSOR_ARCHITEW6432 用于 32 位 PowerShell 识别 64 位系统。
func buildAutoWindowsInstallCommand(safeURL, token string, force bool) string {
	args := []string{"'install'", "'--server'", psQuote(safeURL), "'--enroll-token'", psQuote(token)}
	if force {
		args = append(args, "'--force'")
	}
	return "$ErrorActionPreference = 'Stop'\n" +
		"$arch = $env:PROCESSOR_ARCHITECTURE\n" +
		"if ($env:PROCESSOR_ARCHITEW6432) { $arch = $env:PROCESSOR_ARCHITEW6432 }\n" +
		"if ($arch -eq 'ARM64') { $arch = 'arm64' } elseif ($arch -eq 'AMD64') { $arch = 'amd64' } else { Write-Host ('不支持的 Windows 架构: ' + $arch) -ForegroundColor Red; exit 1 }\n" +
		"$exe = Join-Path $env:TEMP 'upgrade-agent.exe'\n" +
		"Remove-Item -Force -ErrorAction SilentlyContinue $exe\n" +
		"$url = " + psQuote(safeURL) + " + '/api/agent/binary/windows-' + $arch\n" +
		"try { (New-Object System.Net.WebClient).DownloadFile($url, $exe) } " +
		"catch { Write-Host ('下载失败: ' + $_.Exception.Message) -ForegroundColor Red; " +
		"Write-Host " + psQuote("请确认本机能访问 "+safeURL+"，可用 Test-NetConnection "+hostOnly(safeURL)+" -Port "+portOf(safeURL)+" 检查") + " -ForegroundColor Yellow }\n" +
		"if (Test-Path $exe) { Start-Process -FilePath $exe -ArgumentList " +
		strings.Join(args, ",") + " -Wait -NoNewWindow } " +
		"else { Write-Host '未下载到安装包，请先解决本机到平台的网络连通性' -ForegroundColor Red }"
}

// buildWindowsInstallCommand 生成 Windows 一键安装命令（PowerShell）。
//
// 兼容要求：
//   - Windows Server 2008 R2 自带 PowerShell 2.0：不能用 Invoke-WebRequest
//     （PS3+）与 DownloadFile 之外的新 API，故使用 System.Net.WebClient；
//   - 单引号字符串内的字面单引号需写成两个单引号（PowerShell 转义规则）；
//   - 先删除上次残留的 exe，避免重复接入时执行旧版本（与 Linux 命令同理）；
//   - 需在「管理员 PowerShell」中执行：注册 SCM 服务、写 Program Files 需要提权。
//   - cmd 用户可先执行 powershell -NoProfile -ExecutionPolicy Bypass 进入 PS。
func buildWindowsInstallCommand(safeURL, arch, token string, force bool) string {
	binURL := safeURL + "/api/agent/binary/windows-" + arch
	args := []string{"'install'", "'--server'", psQuote(safeURL), "'--enroll-token'", psQuote(token)}
	if force {
		args = append(args, "'--force'")
	}
	// 注意：psQuote 本身已包含两侧单引号，外层不能再加引号，
	// 否则会生成 ''http://...''，PowerShell 会报「方法调用中缺少“)”」。
	//
	// 用变量 $exe 保存临时路径，避免长表达式在控制台换行时被截断；
	// 每条语句独立成行，逐行粘贴也能执行。
	//
	// 下载失败时（目标机到平台不通）必须给出明确提示并停止，
	// 否则 Start-Process 只会报「系统找不到指定的文件」，掩盖真正的网络问题。
	// 用单行 try/catch 与 if/else：逐行粘贴时不会进入多行输入模式。
	return "$ErrorActionPreference = 'Stop'\n" +
		"$exe = Join-Path $env:TEMP 'upgrade-agent.exe'\n" +
		"Remove-Item -Force -ErrorAction SilentlyContinue $exe\n" +
		"try { (New-Object System.Net.WebClient).DownloadFile(" + psQuote(binURL) + ", $exe) } " +
		"catch { Write-Host ('下载失败: ' + $_.Exception.Message) -ForegroundColor Red; " +
		"Write-Host " + psQuote("请确认本机能访问 "+safeURL+"，可用 Test-NetConnection "+hostOnly(safeURL)+" -Port "+portOf(safeURL)+" 检查") + " -ForegroundColor Yellow }\n" +
		"if (Test-Path $exe) { Start-Process -FilePath $exe -ArgumentList " +
		strings.Join(args, ",") + " -Wait -NoNewWindow } " +
		"else { Write-Host '未下载到安装包，请先解决本机到平台的网络连通性' -ForegroundColor Red }"
}

// hostOnly 从 URL 中取出主机名（用于生成 Test-NetConnection 提示）。
func hostOnly(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "<服务器IP>"
	}
	return u.Hostname()
}

// portOf 从 URL 中取出端口，缺省按协议返回 80/443。
func portOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "8090"
	}
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// psQuote 把值包成 PowerShell 单引号字符串（内部 ' 写成 ”）。
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// splitBinaryName 拆分 {os}-{arch}[-legacy] 形式的下载名。
func splitBinaryName(name string) (osName, arch string, ok bool) {
	for _, cand := range []string{"windows", "linux"} {
		if strings.HasPrefix(name, cand+"-") {
			return cand, strings.TrimPrefix(name, cand+"-"), true
		}
	}
	return "", "", false
}

// consumeEnrollTokenTx 在校验事务内原子消费 enroll token，返回令牌所属租户。
//
// 一次性令牌（one_time）与自动化令牌（automation）共用一张表：
//   - one_time：只能消费一次，used_at 从 NULL 变为非空；
//   - automation：可重复使用，按 max_uses 原子累加 used_count，永久令牌允许
//     expires_at 为 NULL，可配置 allowed_cidrs 限制来源 IP。
//
// 使用单条 UPDATE ... RETURNING 而不是「先 SELECT 再 UPDATE」：并发注册时
// 行锁保证条件在最新版本上重新求值，不会超过 max_uses，也不会重复消费
// 一次性令牌。令牌消费与后续注册写入在同一事务中，失败会一并回滚。
func consumeEnrollTokenTx(ctx context.Context, tx *sql.Tx, token, clientIP string) (int64, bool) {
	if token == "" || tx == nil {
		return 0, false
	}
	ip := strings.TrimSpace(clientIP)
	ipForCIDR := ""
	if ip != "" {
		if parsed := net.ParseIP(ip); parsed != nil {
			ipForCIDR = parsed.String()
		}
	}
	var tenantID int64
	err := tx.QueryRowContext(ctx, `
		UPDATE enroll_tokens
		SET used_at = CASE WHEN token_type='one_time' THEN NOW() ELSE used_at END,
		    used_by_ip = CASE WHEN token_type='one_time' THEN $2 ELSE used_by_ip END,
		    used_count = CASE WHEN token_type='automation' THEN used_count+1 ELSE used_count END,
		    last_used_at = CASE WHEN token_type='automation' THEN NOW() ELSE last_used_at END,
		    last_used_ip = CASE WHEN token_type='automation' THEN $2 ELSE last_used_ip END
		WHERE token_hash=$1
		  AND enabled
		  AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > NOW())
		  AND (
		        (token_type='one_time' AND used_at IS NULL AND max_uses=1)
		     OR (token_type='automation' AND (max_uses=0 OR used_count < max_uses))
		  )
		  AND (
		        cardinality(allowed_cidrs)=0
		     OR NULLIF($3,'')::inet <<= ANY(allowed_cidrs::cidr[])
		  )
		RETURNING COALESCE(tenant_id,1)`,
		agentgw.HashToken(token), ip, ipForCIDR).Scan(&tenantID)
	if err != nil || tenantID <= 0 {
		return 0, false
	}
	return tenantID, true
}

// cleanAgentText 清洗 Agent 上报的短文本：去首尾空白、移除控制字符、
// 修正非法 UTF-8，并按数据库列宽按字节截断（不会切坏多字节字符）。
func cleanAgentText(s string, maxBytes int) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, ""))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	s = strings.TrimSpace(b.String())
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// normalizeAgentStatus 将 Agent 上报状态限制在数据库/页面认识的集合内。
//
// 不能直接落库任意字符串：agents.status 列宽有限，脏状态会让心跳失败，
// 也会让主机列表显示未知状态。未知值按 online 处理（心跳本身即在线证据）。
func normalizeAgentStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "online", "upgrading", "restarting", "crash_loop", "offline", "unknown":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "online"
	}
}

// clientIP 返回请求来源 IP。转发头是否可信由 server.trust_proxy 决定，
// 默认不信任（直接暴露时 XFF 可被任意伪造）。配置 trusted_proxies 时只信任
// 这些代理的转发头，避免直连客户端伪造 XFF。
func clientIP(s *svc.ServiceContext, r *http.Request) string {
	snap := s.ConfigSnapshot()
	if !snap.Server.TrustProxy {
		return netutil.ClientIP(r, false)
	}
	var trusted *netutil.ProxyList
	if len(snap.Server.TrustedProxies) > 0 {
		trusted, _ = netutil.ParseTrustedProxies(snap.Server.TrustedProxies)
	}
	return netutil.ClientIPWithProxies(r, true, trusted)
}

// migrateLoopbackHostIP 把历史注册来源为 127.0.0.1/::1 的主机自动迁移到真实来源 IP。
//
// 只处理「当前 ip 是回环地址、本次请求解析出非回环地址」的情况，避免影响正常主机。
// hosts.ip 有全局唯一约束：若真实 IP 已被其他记录占用，更新失败只记录日志，
// 由运维清理重复记录，不影响心跳。
func migrateLoopbackHostIP(ctx context.Context, db *sql.DB, agentID, newIP string) {
	if db == nil || agentID == "" || newIP == "" {
		return
	}
	parsed := net.ParseIP(newIP)
	if parsed == nil || parsed.IsLoopback() {
		return
	}
	res, err := db.ExecContext(ctx, `
		UPDATE hosts SET ip=$2
		WHERE agent_id=$1 AND (ip='127.0.0.1' OR ip='::1')`, agentID, newIP)
	if err != nil {
		log.Printf("⚠️ 自动修正注册来源 IP 失败 agent=%s -> %s: %v", agentID, newIP, err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("🔧 已自动修正 Agent 注册来源 IP: agent=%s -> %s", agentID, newIP)
	}
	_, _ = db.ExecContext(ctx, `
		UPDATE agents SET ip=$2
		WHERE agent_id=$1 AND (ip='127.0.0.1' OR ip='::1')`, agentID, newIP)
}

// isValidArch 校验架构白名单（防注入恶意文件名）。
func isValidArch(arch string) bool {
	switch arch {
	case "amd64", "arm64", "arm", "386",
		"amd64-legacy", "arm64-legacy", "arm-legacy", "386-legacy":
		return true
	}
	return false
}

// isValidTarget 校验 OS + 架构组合。
//
// Windows 仅支持 amd64/arm64，且没有 legacy 变体
// （Go 1.20 单套构建同时兼容 Server 2008 R2 ~ Windows 11）。
func isValidTarget(osName, arch string) bool {
	switch strings.TrimSpace(strings.ToLower(osName)) {
	case "", "linux":
		return isValidArch(arch)
	case "windows":
		return arch == "amd64" || arch == "arm64"
	default:
		return false
	}
}

// validateURL 校验 URL 合法性（http/https 绝对地址）。
func validateURL(rawURL string) (string, error) {
	if strings.ContainsAny(rawURL, "\r\n") {
		return "", fmt.Errorf("地址包含非法字符")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("不支持的协议: %s", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("缺少主机名")
	}
	return rawURL, nil
}

// shellEscape 按 POSIX 单引号规则转义（把 ' 替换为 '\”）。
func shellEscape(rawURL string) string {
	return strings.ReplaceAll(rawURL, "'", "'\\''")
}

// AgentBinaryDownload 提供 Agent 二进制下载（无鉴权，白名单文件）。
//
// 支持自动内核检测：当请求 linux-{arch} 且带有 kernel 参数时，
// 如果内核版本为 2.x，自动重定向到 linux-{arch}-legacy。
func AgentBinaryDownload(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		// 文件名白名单：{linux|windows}-{arch}[{-legacy}]
		osName, arch, ok := splitBinaryName(name)
		if !ok || !isValidTarget(osName, arch) {
			http.NotFound(w, r)
			return
		}

		// 自动内核检测：如果请求普通构建且提供了内核版本参数
		if osName == "linux" && !strings.HasSuffix(name, "-legacy") {
			kernel := strings.TrimSpace(r.URL.Query().Get("kernel"))
			if kernel != "" && strings.HasPrefix(kernel, "2.") {
				// 重定向到 legacy 版本
				legacyName := name + "-legacy"
				// 保持原有查询参数
				redirectURL := r.URL.Path[:len(r.URL.Path)-len(name)] + legacyName
				if q := r.URL.RawQuery; q != "" {
					redirectURL += "?" + q
				}
				http.Redirect(w, r, redirectURL, http.StatusFound)
				return
			}
		}

		dir := s.ConfigSnapshot().Server.AgentBinaryDir
		if dir == "" {
			dir = "./dist"
		}
		// 实际文件名：upgrade-agent-{name}[.exe]
		filename := "upgrade-agent-" + name
		if osName == "windows" {
			filename += ".exe"
		}
		fullPath := filepath.Join(dir, filename)
		// 防路径穿越：确保解析后仍在 dir 内
		if err := safepath.EnsureWithin(dir, fullPath); err != nil {
			http.NotFound(w, r)
			return
		}
		// 文件存在性检查
		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		// http.ServeContent 支持 Range、ETag、If-Modified-Since
		f, err := os.Open(fullPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment; filename="+filename)
		http.ServeContent(w, r, filename, info.ModTime(), f)
	}
}

// mergeRegisterCandidates 在注册事务内合并重复主机，返回主记录 ID 与租户。
func mergeRegisterCandidates(ctx context.Context, tx *sql.Tx, ids []int64, key string) (int64, int64, error) {
	target, err := hostmerge.PickTarget(ctx, tx, ids, key)
	if err != nil {
		return 0, 0, err
	}
	if _, err := hostmerge.MergeCandidates(ctx, tx, target, ids); err != nil {
		return 0, 0, err
	}
	var tenant int64
	if err := tx.QueryRowContext(ctx, `SELECT tenant_id FROM hosts WHERE id=$1`, target).Scan(&tenant); err != nil {
		return 0, 0, err
	}
	return target, tenant, nil
}
