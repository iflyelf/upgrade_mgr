-- Agent 上报的 os 才是权威操作系统类型；Consul/consul_mgr 的 os_type 标签
-- 可能把 Windows 主机错标为 linux。先把已有 Agent 主机按 agents.os 修正。
UPDATE hosts h
   SET os_type = s.os_type, updated_at = NOW()
  FROM (
        SELECT DISTINCT ON (h2.id) h2.id,
               CASE WHEN LOWER(a.os) = 'windows' THEN 'windows' ELSE 'linux' END AS os_type
          FROM hosts h2
          JOIN agents a ON a.host_id = h2.id OR (a.host_id IS NULL AND a.ip = h2.ip)
         WHERE COALESCE(a.os, '') <> ''
         ORDER BY h2.id
       ) s
 WHERE h.id = s.id
   AND LOWER(COALESCE(h.os_type, '')) <> s.os_type;

-- 明确的 Windows 主机（含暂无 Agent 的清单主机）也修正 os_type。
UPDATE hosts
   SET os_type = 'windows', updated_at = NOW()
 WHERE LOWER(COALESCE(os_family, '')) = 'windows'
   AND LOWER(COALESCE(os_type, '')) <> 'windows';
