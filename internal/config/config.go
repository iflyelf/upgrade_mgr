// Package config 定义 upgrade-mgr 控制台配置。
//
// 分层原则：
//   - 必填：数据库、监听地址（缺失即启动失败）；
//   - 可选：Consul / Casdoor / Redis / 制品目录（缺失仅告警，功能降级，不阻塞启动）。
//
// 取值优先级：环境变量 > 配置文件默认；运行期「页面设置」(app_settings 表) 会在
// 启动加载后覆盖为最高优先级（DB 优先 / env 兜底），见 internal/setting。
package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/iflyelf/upgrade_mgr/internal/pkg/corsx"
	"github.com/iflyelf/upgrade_mgr/internal/pkg/extbin"
)

// Config 应用配置（各段指针语义：svc 持有 *Config，页面设置直接写回即时生效）。
type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	Auth     AuthConfig     `yaml:"auth"`
	Consul   ConsulConfig   `yaml:"consul"`
	Casdoor  CasdoorConfig  `yaml:"casdoor"`
	Redis    RedisConfig    `yaml:"redis"`
	Artifact ArtifactConfig `yaml:"artifact"`
	Agent    AgentConfig    `yaml:"agent"`
	Task     TaskConfig     `yaml:"task"`
	FlyIAM   FlyIAMConfig   `yaml:"flyiam"`
	// ConsulMgr 可选：从 consul_mgr 同步主机（多服务组、多套 Consul）。
	ConsulMgr ConsulMgrConfig `yaml:"consul_mgr"`
	// AI 可选：MCP 服务、AI 访问令牌、Skills 与内置 AI 助手（见 ai.go）。
	AI  AIConfig  `yaml:"ai"`
	Log LogConfig `yaml:"log"`
}

// ServerConfig 监听与前端。
type ServerConfig struct {
	Host          string   `yaml:"host"`
	Port          int      `yaml:"port"`
	WebEmbedded   bool     `yaml:"web_embedded"`
	CORSOrigins   []string `yaml:"cors_origins"`
	SessionSecret string   `yaml:"session_secret"` // 内置登录会话签名密钥，空则随机
	// CookieSecure 会话 Cookie 的 Secure 属性：auto（按 ExternalURL 是否 https 推断）/true/false。
	// 生产环境务必经 HTTPS 暴露，否则会话令牌可被明文窃取。
	CookieSecure string `yaml:"cookie_secure"`
	ExternalURL  string `yaml:"external_url"` // 对外可达地址，用于生成 Agent 安装命令
	// AutoSyncAgentURL 修改 external_url 时自动同步到已安装 Agent。
	//
	// 开启后保存 external_url 会把新地址写入所有未手工覆盖连接地址的主机，
	// Agent 在下一次心跳自动切换并触发主机侧自检；手工覆盖优先。
	// 默认关闭：external_url 可能只对浏览器/公网可达，Agent 仍走内网地址。
	AutoSyncAgentURL bool `yaml:"auto_sync_agent_url"`
	// TrustProxy 是否信任 X-Forwarded-For / X-Real-IP 头。
	//
	// 安全要点：只有请求来源命中 TrustedProxies 时才采信转发头。默认开启并只信任
	// 本机回环（127.0.0.1 / ::1），适配「Nginx 与控制在同机」的常见部署；
	// 直连客户端伪造 XFF 不会生效。反向代理在其它机器时，必须把代理 IP/CIDR
	// 加入 TrustedProxies，否则会回退为 TCP 对端地址。
	TrustProxy bool `yaml:"trust_proxy"`
	// TrustedProxies 受信代理 CIDR/IP 列表（默认本机回环）。
	// TrustProxy=true 时从 X-Forwarded-For 右侧向左跳过这些地址，取第一个非受信地址为客户端 IP；
	// 列表为空时取 XFF 最右值（即直连代理所见的对端）。
	TrustedProxies []string `yaml:"trusted_proxies"`
	// MetricsToken /metrics 的 Bearer 令牌；为空时 /metrics 回退为登录会话认证。
	MetricsToken string `yaml:"metrics_token"`
	// AuditRetentionDays 审计日志保留天数（默认 180，最小 7）。
	AuditRetentionDays int `yaml:"audit_retention_days"`
	// LoginRateLimit 每分钟每个客户端 IP 允许的登录/改密尝试次数（默认 0=关闭）。
	// 页面/环境变量可动态开启（如 20）；关闭时登录接口更易被暴力破解，
	// 请仅在可信内网或测试环境保持关闭。
	LoginRateLimit int `yaml:"login_rate_limit"`
	// AgentBinaryDir Agent 二进制目录，供 GET /api/agent/binary/{name} 下载（默认 ./dist）。
	AgentBinaryDir string `yaml:"agent_binary_dir"`
	// ExternalBinaries 允许控制台代为下载并缓存的外部文件白名单。
	//
	// 键是 /api/external/binary/{name} 中的 name，值是上游完整 URL；
	// 前缀 "script:" 表示按文本脚本处理（不做 MZ 校验），否则按可执行文件处理。
	// 典型用途：老系统（Windows Server 2008 R2 + PowerShell 2.0）不支持 TLS 1.2，
	// 无法直连 GitHub，由支持 TLS 1.2 的控制台代下载后通过 HTTP 提供给主机。
	//
	// 例：
	//   external_binaries:
	//     windows-exporter-amd64: https://.../windows_exporter-amd64.exe
	//     windows-exporter-install.ps1: script:https://.../install.ps1
	ExternalBinaries map[string]string `yaml:"external_binaries"`
	// ExternalBinaryHosts 允许代下载的上游域名白名单（逗号分隔，可含端口）。
	// 留空时使用内置默认（github.com / raw.githubusercontent.com / proxy.xiaonuo.live /
	// release-assets.githubusercontent.com 等 GitHub 资产重定向域名），
	// 防止配置被改成内网地址形成 SSRF。
	ExternalBinaryHosts []string `yaml:"external_binary_hosts"`
	// ExternalBinaryProxy 外部文件代缓存使用的加速代理地址。
	//
	// 默认 https://proxy.xiaonuo.live/proxy?url=；留空表示直连。
	// 支持以 url= 结尾、{url} 占位符，或普通代理地址（自动追加 ?url=）。
	ExternalBinaryProxy string `yaml:"external_binary_proxy"`
	// ExternalBinaryProxyHosts 走加速代理的上游域名；不在列表内（如内网镜像）直连。
	// 留空表示不使用代理；默认 GitHub/raw 及其 Release 资产域名。
	ExternalBinaryProxyHosts []string `yaml:"external_binary_proxy_hosts"`
	// ExternalBinaryTTL 缓存有效期（如 24h）；<=0 使用默认 24h。
	ExternalBinaryTTL string `yaml:"external_binary_ttl"`
	// ExternalBinaryAllowPrivate 是否允许代下载内网/环回地址。
	//
	// 默认 false（拒绝内网，防 SSRF）。内网镜像站（如 http://nexus.corp:8081）
	// 需要放开时，建议只配置 ExternalBinaryAllowCIDRs 精确放行网段；
	// 只有确实无法枚举网段时才打开本开关。
	ExternalBinaryAllowPrivate bool `yaml:"external_binary_allow_private"`
	// ExternalBinaryAllowCIDRs 允许访问的内网网段/IP（逗号分隔，如 10.0.0.0/8,192.168.1.10）。
	ExternalBinaryAllowCIDRs []string `yaml:"external_binary_allow_cidrs"`
	// ---- 可选 HTTPS / 双向 TLS ----
	//
	// 留空 TLSCert/TLSKey 时以 HTTP 提供服务（与历史行为一致）。
	// 配置后控制台直接以 HTTPS 监听；若要求 Agent 持客户端证书，再配置
	// TLSClientCA + TLSClientAuth=require，即构成双向 TLS（mTLS）。
	TLSCert string `yaml:"tls_cert"` // 服务端证书 PEM
	TLSKey  string `yaml:"tls_key"`  // 服务端私钥 PEM
	// TLSClientCA 客户端 CA（PEM）；启用双向 TLS 时用于校验 Agent 客户端证书。
	TLSClientCA string `yaml:"tls_client_ca"`
	// TLSClientAuth 客户端证书策略：none（默认）/ request（可选校验）/ require（强制）。
	TLSClientAuth string `yaml:"tls_client_auth"`
	// ---- 服务端自升级（后台静默，默认关闭） ----
	// AutoUpdate 后台检查 version.json，发现新版本自动下载/校验/替换并重启。
	// 默认开启；可在设置页/环境变量关闭。单机为短暂重启；多副本通过数据库锁
	// 按 RestartInterval 逐台滚动；容器/K8s 自动跳过进程内替换。
	AutoUpdate bool `yaml:"auto_update"`
	// UpdateManifestURL 版本清单地址；默认 GitHub latest release 的 version.json。
	UpdateManifestURL string `yaml:"update_manifest_url"`
	// UpdateProxy 清单/二进制下载代理；默认 proxy.xiaonuo.live。
	UpdateProxy string `yaml:"update_proxy"`
	// UpdateCheckInterval 检查间隔（如 1h）。
	UpdateCheckInterval string `yaml:"update_check_interval"`
	// UpdateRestartInterval 多副本滚动时两台实例重启的最小间隔（如 2m）。
	UpdateRestartInterval string `yaml:"update_restart_interval"`
	// UpdateDrainDelay 重启前 /ready 置 503 后等待负载均衡摘流的时间（如 10s）。
	UpdateDrainDelay string `yaml:"update_drain_delay"`
	// UpdateService systemd 服务名（默认 upgrade-mgr）；为空则使用 syscall.Exec 兜底。
	UpdateService string `yaml:"update_service"`
	// UpdatePublicKey version.json 的 Ed25519 公钥（base64，32 字节）。
	// 配置后拒绝未签名/签名不匹配的清单；留空兼容未签名清单（不校验）。
	UpdatePublicKey string `yaml:"update_public_key"`
}

// DatabaseConfig PostgreSQL（必填）。
type DatabaseConfig struct {
	DSN             string `yaml:"dsn"`
	Host            string `yaml:"host"`
	Port            int    `yaml:"port"`
	User            string `yaml:"user"`
	Password        string `yaml:"password"`
	DBName          string `yaml:"dbname"`
	SSLMode         string `yaml:"sslmode"`
	MaxOpenConns    int    `yaml:"max_open_conns"`
	MaxIdleConns    int    `yaml:"max_idle_conns"`
	ConnMaxLifetime int    `yaml:"conn_max_lifetime"` // 秒
}

// AuthConfig 认证方式选择。
type AuthConfig struct {
	// Provider: builtin（内置 bcrypt 账号） / casdoor（FlyIAM SSO）
	Provider string `yaml:"provider"`
	// 内置管理员（provider=builtin 时使用）
	AdminUsername string `yaml:"admin_username"`
	AdminPassword string `yaml:"admin_password"` // 明文或 $2 开头 bcrypt 哈希
}

// ConsulConfig 可选：主机与业务分组数据源。
type ConsulConfig struct {
	Enabled      bool   `yaml:"enabled"`
	Address      string `yaml:"address"`
	Token        string `yaml:"token"`
	Datacenter   string `yaml:"datacenter"`
	Timeout      int    `yaml:"timeout"`     // 秒
	Concurrency  int    `yaml:"concurrency"` // 批量查询并发
	SyncOnStart  bool   `yaml:"sync_on_start"`
	SyncInterval string `yaml:"sync_interval"` // 如 5m/1h，空则不定时
	// CleanupMissing 同步后清理已从 Consul 移除的纯 Consul 主机。
	// 只删除 source=consul、未装 Agent、无未完成任务/指令的主机。
	CleanupMissing bool `yaml:"cleanup_missing"`
}

// CasdoorConfig 可选：FlyIAM/Casdoor SSO。
type CasdoorConfig struct {
	Endpoint         string `yaml:"endpoint"`
	PublicEndpoint   string `yaml:"public_endpoint"`
	ClientId         string `yaml:"client_id"`
	ClientSecret     string `yaml:"client_secret"`
	Certificate      string `yaml:"certificate"`
	OrganizationName string `yaml:"organization"`
	ApplicationName  string `yaml:"application"`
	// RedirectURI OAuth2 回调地址，须与 Casdoor 应用中配置的一致。
	// 留空则由 server.external_url + /api/auth/callback 推导。
	RedirectURI string `yaml:"redirect_uri"`
}

// RedisConfig 可选：缓存（单点 / 集群 / 哨兵）。
//
// Mode：
//   - single（默认）：Host:Port；
//   - cluster：Addrs 或 Hosts（逗号分隔）为种子节点，由客户端自动发现；
//   - sentinel：Addrs/Hosts 为哨兵地址，MasterName 必填。
//
// 所有模式共享 Password / DB / TTL / Prefix。Redis 不可用时自动降级为不缓存，
// 不影响主流程（与 consul_mgr 的 cache 包设计一致）。
type RedisConfig struct {
	Enabled bool   `yaml:"enabled"`
	Mode    string `yaml:"mode"` // single / cluster / sentinel
	Host    string `yaml:"host"`
	Port    int    `yaml:"port"`
	// Hosts 多节点地址（host:port 或 host，逗号分隔）；为空时由 Host/Port 推导。
	Hosts      []string `yaml:"hosts"`
	MasterName string   `yaml:"master_name"`
	Password   string   `yaml:"password"`
	DB         int      `yaml:"db"`
	// TTL 只读列表缓存秒数（默认 10，上限 30）。
	TTL int `yaml:"ttl"`
	// HostsTTL 主机列表 /api/hosts 单独的缓存秒数（0=沿用 TTL，上限 300）。
	//
	// 几万台规模时该查询最重；主机数据只由页面写操作改变，而写请求会立即
	// 清空缓存，所以可以放到分钟级而不影响「改完立刻看到」的体验。
	HostsTTL int `yaml:"hosts_ttl"`
	// Prefix 键前缀，默认 upgrade_mgr:。
	Prefix string `yaml:"prefix"`
}

// ArtifactConfig 制品本地磁盘存储。
type ArtifactConfig struct {
	Dir         string `yaml:"dir"`          // 制品落盘目录（type=local）
	MaxSize     int64  `yaml:"max_size"`     // 单文件上限（字节），0=不限
	StorageType string `yaml:"storage_type"` // local/s3/oss
	// MaxConcurrentUploads 本实例并发上传上限（默认 4，范围 1-64）。
	//
	// 每个上传会持有一条 PostgreSQL advisory lock 连接，连接池下限会
	// 自动按“并发上传数 + 4 条常规查询余量”抬高。
	MaxConcurrentUploads int `yaml:"max_concurrent_uploads"`
	// LockWait 等待跨副本制品锁的最长时间（默认 30m，范围 1s-24h）。
	LockWait     string `yaml:"lock_wait"`
	S3Endpoint   string `yaml:"s3_endpoint"`
	S3Region     string `yaml:"s3_region"`
	S3Bucket     string `yaml:"s3_bucket"`
	S3AccessKey  string `yaml:"s3_access_key"`
	S3SecretKey  string `yaml:"s3_secret_key"`
	S3UseSSL     bool   `yaml:"s3_use_ssl"`
	OSSEndpoint  string `yaml:"oss_endpoint"`
	OSSBucket    string `yaml:"oss_bucket"`
	OSSAccessKey string `yaml:"oss_access_key"`
	OSSSecretKey string `yaml:"oss_secret_key"`
}

// AgentConfig 与 Agent 通信/指令相关。
type AgentConfig struct {
	// PollHold 长轮询挂起时长（秒）；应显著小于任何前置代理的空闲超时。
	PollHold int `yaml:"poll_hold"`
	// LeaseMax 升级维护窗口全局上限（如 1h）。
	LeaseMax string `yaml:"lease_max"`
	// ClockSkew 指令时间戳允许偏移（如 5m）。
	ClockSkew string `yaml:"clock_skew"`
	// EnrollTokenTTL 一次性注册令牌有效期（如 15m）。
	EnrollTokenTTL string `yaml:"enroll_token_ttl"`
	// RequireEnrollToken 注册是否强制要求 enroll token（默认 true，内网可信可改 false）。
	RequireEnrollToken bool `yaml:"require_enroll_token"`
	// AllowExecMode 是否允许下发 exec/replace_exec/script 模式以及执行命令任务。
	// 默认开启：平台核心场景就需要执行安装/卸载脚本；如仅做二进制替换，
	// 可在设置页或配置文件中关闭以收紧权限。
	AllowExecMode bool `yaml:"allow_exec_mode"`
	// AutoUpdate 是否在 Agent 心跳发现旧版本时自动下发自升级（默认 false）。
	// 开启后 Agent 会下载新二进制并重启，建议确认 dist 目录已放置目标版本再开启。
	AutoUpdate bool `yaml:"auto_update"`
	// AutoUpdatePercent 自升级灰度比例（0-100，默认 100）。
	// 按 agent_id 的稳定哈希选择，同一 Agent 多次心跳结果一致。
	AutoUpdatePercent int `yaml:"auto_update_percent"`
	// TaskOwnerOnly 为 true 时，非管理员只能操作自己创建的任务（启动/暂停/推进/
	// 取消/重试/删除）。默认 false（保持既有协作行为）。
	TaskOwnerOnly bool `yaml:"task_owner_only"`
	// OfflineAfter Agent 心跳超时阈值（如 1m）：last_seen 超过此时长视为离线。
	// 默认 1m（允许 2 次心跳周期 30s 丢失），最小 30s、最大 30m。
	OfflineAfter string `yaml:"offline_after"`
}

// TaskConfig 任务创建相关。
type TaskConfig struct {
	// HostSelectorFields 任务创建时可选的主机筛选字段（逗号分隔），如 app_code,biz_group,os_family。
	// 为空时禁用字段筛选（仅保留 IP 段），前端不显示分组下拉。
	HostSelectorFields string `yaml:"host_selector_fields"`
}

// FlyIAMConfig FlyIAM 服务间集成（与 consul_mgr 复用同一部署）。
type FlyIAMConfig struct {
	// Endpoint FlyIAM 后端地址（服务端可达），如 http://flyiam.internal:8000
	Endpoint string `yaml:"endpoint"`
	// ServiceToken 服务间令牌，通过 X-Service-Token 发送。
	ServiceToken string `yaml:"service_token"`
}

// ConsulMgrConfig 可选：从 consul_mgr 同步主机清单。
//
// 与直连 Consul 的区别：consul_mgr 管理多个服务组，每组各有独立的
// Consul 地址与令牌，一次调用即可拿到所有组的主机，并带上服务组归属。
// 需要在 consul_mgr 的「设置 → 服务间 API」配置同一个令牌。
type ConsulMgrConfig struct {
	// Endpoint consul_mgr 后端地址（服务端可达），如 http://consul-mgr.internal:8888
	Endpoint string `yaml:"endpoint"`
	// ServiceToken 服务间令牌，通过 X-Service-Token 发送。
	ServiceToken string `yaml:"service_token"`
	// Timeout 请求超时秒数（默认 30）；主机多时适当放大。
	Timeout int `yaml:"timeout"`
	// CleanupMissing 同步后清理该服务组已不存在的主机（默认 true）。
	// 只删除 source=consul_mgr 且 source_group=当前 group_id 的主机，
	// 并保留有 Agent、有未完成任务/指令、维护中的主机；manual/import 主机不受影响。
	CleanupMissing bool `yaml:"cleanup_missing"`
	// 服务组不在此配置：同步时由页面下拉选择（候选来自 consul_mgr 的
	// /api/service/groups），避免配置写死后与页面选择产生歧义。
}

// LogConfig 日志。
type LogConfig struct {
	Level string `yaml:"level"`
}

// Default 返回内置默认配置（纯环境变量/无配置文件部署时的基线）。
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Host: "0.0.0.0", Port: 8090, WebEmbedded: true, AgentBinaryDir: "./dist",
			AutoUpdate: true,
			// 默认信任本机回环代理（Nginx 与控制在同机），直连客户端不会命中受信列表，
			// 因此伪造 XFF 不会生效。反向代理在其它机器时需在页面/配置中追加代理 IP。
			TrustProxy:               true,
			TrustedProxies:           []string{"127.0.0.1", "::1"},
			AuditRetentionDays:       180,
			LoginRateLimit:           0,
			ExternalBinaryProxy:      extbin.DefaultProxyBase,
			ExternalBinaryProxyHosts: extbin.DefaultProxyHosts(),
			UpdateManifestURL:        "https://github.com/iflyelf/upgrade_mgr/releases/latest/download/version.json",
			UpdateProxy:              extbin.DefaultProxyBase,
			UpdateCheckInterval:      "1h",
			UpdateRestartInterval:    "2m",
			UpdateDrainDelay:         "10s",
			UpdateService:            "upgrade-mgr",
		},
		Database: DatabaseConfig{
			Host: "localhost", Port: 5432, User: "postgres", DBName: "upgrade_mgr",
			SSLMode: "disable", MaxOpenConns: 50, MaxIdleConns: 10, ConnMaxLifetime: 3600,
		},
		Auth:   AuthConfig{Provider: "builtin", AdminUsername: "admin"},
		Consul: ConsulConfig{Timeout: 10, Concurrency: 16, CleanupMissing: true},
		Redis: RedisConfig{
			Enabled: false, Mode: "single", Host: "localhost", Port: 6379,
			TTL: 10, Prefix: "upgrade_mgr:",
		},
		ConsulMgr: ConsulMgrConfig{Timeout: 30, CleanupMissing: true},
		Artifact: ArtifactConfig{
			Dir:                  "/var/lib/upgrade_mgr/artifacts",
			MaxConcurrentUploads: 4, LockWait: "30m",
		},
		Agent: AgentConfig{
			PollHold: 20, LeaseMax: "1h", ClockSkew: "5m",
			EnrollTokenTTL: "15m", RequireEnrollToken: true, AllowExecMode: true,
			// 默认开启任务 owner 校验：非管理员只能操作自己创建的任务。
			// 管理员不受影响；团队可用 owner_only=off 在团队内放开。
			TaskOwnerOnly: true,
			// 默认全量，保持既有行为；做灰度时改为 5/10/50 等。
			AutoUpdatePercent: 100,
			// 离线判定阈值：心跳周期 30s，默认 1m 允许 2 次丢失。
			OfflineAfter: "1m",
		},
		Task: TaskConfig{
			// 默认提供常用字段；为空则禁用（仅保留 IP 段选择）。
			HostSelectorFields: "app_code,biz_group,os_family,account",
		},
		AI:  defaultAI(),
		Log: LogConfig{Level: "info"},
	}
}

// Load 从 YAML 文件加载配置；path 为空或文件不存在时用默认值。随后应用环境变量覆盖。
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			if err := yaml.Unmarshal(data, c); err != nil {
				return nil, fmt.Errorf("解析配置文件失败: %w", err)
			}
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("读取配置文件失败: %w", err)
		}
	}
	c.applyEnv()
	origins, err := corsx.NormalizeOrigins(c.Server.CORSOrigins)
	if err != nil {
		return nil, fmt.Errorf("cors_origins 配置错误: %w", err)
	}
	c.Server.CORSOrigins = origins
	if c.Consul.Concurrency < 1 || c.Consul.Concurrency > 128 {
		return nil, fmt.Errorf("consul.concurrency 应为 1-128")
	}
	if c.Consul.Timeout < 1 || c.Consul.Timeout > 300 {
		return nil, fmt.Errorf("consul.timeout 应为 1-300 秒")
	}
	skew, err := time.ParseDuration(strings.TrimSpace(c.Agent.ClockSkew))
	if err != nil || skew < 30*time.Second || skew > 30*time.Minute {
		return nil, fmt.Errorf("agent.clock_skew 应为 30s-30m（建议 5m）")
	}
	offAfter, err := time.ParseDuration(strings.TrimSpace(c.Agent.OfflineAfter))
	if err != nil || offAfter < 30*time.Second || offAfter > 30*time.Minute {
		return nil, fmt.Errorf("agent.offline_after 应为 30s-30m（建议 1m）")
	}
	// 统一去掉结尾斜杠，避免拼接出 //api/... 导致 404。
	c.Server.ExternalURL = strings.TrimRight(c.Server.ExternalURL, "/")
	// 启动时校验白名单：配置写错（非法名称/地址、非白名单域名）直接报错，
	// 避免运行期才发现下载全部失败。
	if len(c.Server.ExternalBinaries) > 0 {
		if err := extbin.ValidateConfig(c.Server.ExternalBinaries, c.Server.ExternalBinaryHosts); err != nil {
			return nil, fmt.Errorf("external_binaries 配置错误: %w", err)
		}
	}
	if err := extbin.ValidateCIDRs(c.Server.ExternalBinaryAllowCIDRs); err != nil {
		return nil, fmt.Errorf("external_binary_allow_cidrs 配置错误: %w", err)
	}
	if proxy := strings.TrimSpace(c.Server.ExternalBinaryProxy); proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("external_binary_proxy 必须是 http/https 地址")
		}
	}
	if c.Artifact.MaxConcurrentUploads <= 0 {
		c.Artifact.MaxConcurrentUploads = 4
	}
	if c.Artifact.MaxConcurrentUploads > 64 {
		return nil, fmt.Errorf("artifact.max_concurrent_uploads 应为 1-64（每个上传占用一条 advisory lock 连接）")
	}
	if strings.TrimSpace(c.Artifact.LockWait) == "" {
		c.Artifact.LockWait = "30m"
	}
	lockWait, err := time.ParseDuration(strings.TrimSpace(c.Artifact.LockWait))
	if err != nil || lockWait < time.Second || lockWait > 24*time.Hour {
		return nil, fmt.Errorf("artifact.lock_wait 应为 1s-24h（示例 30m / 1h）")
	}
	if err := c.AI.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// applyEnv 用环境变量覆盖配置。
func (c *Config) applyEnv() {
	setStr(&c.Server.Host, "SERVER_HOST")
	setInt(&c.Server.Port, "SERVER_PORT")
	setInt(&c.Server.AuditRetentionDays, "SERVER_AUDIT_RETENTION_DAYS")
	setInt(&c.Server.LoginRateLimit, "SERVER_LOGIN_RATE_LIMIT")
	setStr(&c.Server.SessionSecret, "SESSION_SECRET")
	setStr(&c.Server.ExternalURL, "SERVER_EXTERNAL_URL")
	setBool(&c.Server.AutoSyncAgentURL, "SERVER_AUTO_SYNC_AGENT_URL")
	setBool(&c.Server.TrustProxy, "TRUST_PROXY")
	setStr(&c.Server.CookieSecure, "COOKIE_SECURE")
	if v := os.Getenv("CORS_ALLOWED_ORIGINS"); v != "" {
		c.Server.CORSOrigins = splitTrim(v)
	}
	if v := os.Getenv("TRUSTED_PROXIES"); v != "" {
		c.Server.TrustedProxies = splitTrim(v)
	}
	setStr(&c.Server.MetricsToken, "METRICS_TOKEN")
	setStr(&c.Server.AgentBinaryDir, "AGENT_BINARY_DIR")
	if c.Server.AgentBinaryDir == "" {
		c.Server.AgentBinaryDir = "./dist"
	}
	// 白名单也可用环境变量提供，格式 name=url,name2=script:url2。
	if v := os.Getenv("EXTERNAL_BINARIES"); v != "" {
		if m, err := ParseExternalBinaries(v); err == nil {
			if c.Server.ExternalBinaries == nil {
				c.Server.ExternalBinaries = map[string]string{}
			}
			for k, u := range m {
				c.Server.ExternalBinaries[k] = u
			}
		}
	}
	if v := os.Getenv("EXTERNAL_BINARY_HOSTS"); v != "" {
		c.Server.ExternalBinaryHosts = splitTrim(v)
	}
	setStr(&c.Server.ExternalBinaryProxy, "EXTERNAL_BINARY_PROXY")
	if v := os.Getenv("EXTERNAL_BINARY_PROXY_HOSTS"); v != "" {
		c.Server.ExternalBinaryProxyHosts = splitTrim(v)
	}
	setBool(&c.Server.AutoUpdate, "SERVER_AUTO_UPDATE")
	setStr(&c.Server.UpdateManifestURL, "SERVER_UPDATE_MANIFEST_URL")
	setStr(&c.Server.UpdateProxy, "SERVER_UPDATE_PROXY")
	setStr(&c.Server.UpdateCheckInterval, "SERVER_UPDATE_CHECK_INTERVAL")
	setStr(&c.Server.UpdateRestartInterval, "SERVER_UPDATE_RESTART_INTERVAL")
	setStr(&c.Server.UpdateDrainDelay, "SERVER_UPDATE_DRAIN_DELAY")
	setStr(&c.Server.UpdateService, "SERVER_UPDATE_SERVICE")
	setStr(&c.Server.UpdatePublicKey, "SERVER_UPDATE_PUBLIC_KEY")
	setStr(&c.Server.ExternalBinaryTTL, "EXTERNAL_BINARY_TTL")
	setBool(&c.Server.ExternalBinaryAllowPrivate, "EXTERNAL_BINARY_ALLOW_PRIVATE")
	if v := os.Getenv("EXTERNAL_BINARY_ALLOW_CIDRS"); v != "" {
		c.Server.ExternalBinaryAllowCIDRs = splitTrim(v)
	}

	setStr(&c.Database.DSN, "DATABASE_URL")
	setStr(&c.Database.Host, "DB_HOST")
	setInt(&c.Database.Port, "DB_PORT")
	setStr(&c.Database.User, "DB_USER")
	setStr(&c.Database.Password, "DB_PASSWORD")
	setStr(&c.Database.DBName, "DB_NAME")
	setStr(&c.Database.SSLMode, "DB_SSLMODE")

	setStr(&c.Auth.Provider, "AUTH_PROVIDER")
	setStr(&c.Auth.AdminUsername, "ADMIN_USERNAME")
	setStr(&c.Auth.AdminPassword, "ADMIN_PASSWORD")

	setBool(&c.Consul.Enabled, "CONSUL_ENABLED")
	setStr(&c.Consul.Address, "CONSUL_ADDRESS")
	setStr(&c.Consul.Token, "CONSUL_TOKEN")
	setStr(&c.Consul.Datacenter, "CONSUL_DATACENTER")
	setInt(&c.Consul.Timeout, "CONSUL_TIMEOUT")
	setInt(&c.Consul.Concurrency, "CONSUL_CONCURRENCY")
	setBool(&c.Consul.SyncOnStart, "CONSUL_SYNC_ON_START")
	setStr(&c.Consul.SyncInterval, "CONSUL_SYNC_INTERVAL")
	setBool(&c.Consul.CleanupMissing, "CONSUL_CLEANUP_MISSING")

	setStr(&c.Casdoor.Endpoint, "CASDOOR_ENDPOINT")
	setStr(&c.Casdoor.PublicEndpoint, "CASDOOR_PUBLIC_ENDPOINT")
	setStr(&c.Casdoor.ClientId, "CASDOOR_CLIENT_ID")
	setStr(&c.Casdoor.ClientSecret, "CASDOOR_CLIENT_SECRET")
	setStr(&c.Casdoor.Certificate, "CASDOOR_CERTIFICATE")
	setStr(&c.Casdoor.OrganizationName, "CASDOOR_ORGANIZATION")
	setStr(&c.Casdoor.ApplicationName, "CASDOOR_APPLICATION")

	setBool(&c.Redis.Enabled, "REDIS_ENABLED")
	setStr(&c.Redis.Mode, "REDIS_MODE")
	setStr(&c.Redis.Host, "REDIS_HOST")
	setInt(&c.Redis.Port, "REDIS_PORT")
	setStr(&c.Redis.MasterName, "REDIS_MASTER_NAME")
	setStr(&c.Redis.Prefix, "REDIS_PREFIX")
	setInt(&c.Redis.DB, "REDIS_DB")
	setInt(&c.Redis.TTL, "REDIS_CACHE_TTL")
	setInt(&c.Redis.HostsTTL, "REDIS_HOSTS_CACHE_TTL")
	setStr(&c.Redis.Password, "REDIS_PASSWORD")
	if v := os.Getenv("REDIS_ADDRS"); v != "" {
		c.Redis.Hosts = splitTrim(v)
	}

	setStr(&c.Artifact.Dir, "ARTIFACT_DIR")
	setInt(&c.Artifact.MaxConcurrentUploads, "ARTIFACT_MAX_CONCURRENT_UPLOADS")
	setStr(&c.Artifact.LockWait, "ARTIFACT_LOCK_WAIT")
	setStr(&c.Artifact.StorageType, "ARTIFACT_STORAGE_TYPE")
	setStr(&c.Artifact.S3Endpoint, "ARTIFACT_S3_ENDPOINT")
	setStr(&c.Artifact.S3Region, "ARTIFACT_S3_REGION")
	setStr(&c.Artifact.S3Bucket, "ARTIFACT_S3_BUCKET")
	setStr(&c.Artifact.S3AccessKey, "ARTIFACT_S3_ACCESS_KEY")
	setStr(&c.Artifact.S3SecretKey, "ARTIFACT_S3_SECRET_KEY")
	setBool(&c.Artifact.S3UseSSL, "ARTIFACT_S3_USE_SSL")
	setStr(&c.Artifact.OSSEndpoint, "ARTIFACT_OSS_ENDPOINT")
	setStr(&c.Artifact.OSSBucket, "ARTIFACT_OSS_BUCKET")
	setStr(&c.Artifact.OSSAccessKey, "ARTIFACT_OSS_ACCESS_KEY")
	setStr(&c.Artifact.OSSSecretKey, "ARTIFACT_OSS_SECRET_KEY")
	setBool(&c.Agent.AutoUpdate, "AGENT_AUTO_UPDATE")
	setBool(&c.Agent.TaskOwnerOnly, "AGENT_TASK_OWNER_ONLY")
	setInt(&c.Agent.AutoUpdatePercent, "AGENT_AUTO_UPDATE_PERCENT")
	setStr(&c.Agent.ClockSkew, "AGENT_CLOCK_SKEW")
	setStr(&c.Agent.OfflineAfter, "AGENT_OFFLINE_AFTER")
	setStr(&c.Task.HostSelectorFields, "TASK_HOST_SELECTOR_FIELDS")
	setStr(&c.FlyIAM.Endpoint, "FLYIAM_ENDPOINT")
	setStr(&c.FlyIAM.ServiceToken, "FLYIAM_SERVICE_TOKEN")
	setStr(&c.ConsulMgr.Endpoint, "CONSUL_MGR_ENDPOINT")
	setStr(&c.ConsulMgr.ServiceToken, "CONSUL_MGR_SERVICE_TOKEN")
	setInt(&c.ConsulMgr.Timeout, "CONSUL_MGR_TIMEOUT")
	setBool(&c.ConsulMgr.CleanupMissing, "CONSUL_MGR_CLEANUP_MISSING")
	setStr(&c.Log.Level, "LOG_LEVEL")
	c.AI.applyEnv()

	if c.Server.Host == "" {
		c.Server.Host = "0.0.0.0"
	}
	if c.Server.Port == 0 {
		c.Server.Port = 8090
	}
	setStr(&c.Server.TLSCert, "SERVER_TLS_CERT")
	setStr(&c.Server.TLSKey, "SERVER_TLS_KEY")
	setStr(&c.Server.TLSClientCA, "SERVER_TLS_CLIENT_CA")
	setStr(&c.Server.TLSClientAuth, "SERVER_TLS_CLIENT_AUTH")
	if c.Server.TLSClientAuth == "" {
		c.Server.TLSClientAuth = "none"
	}
}

// DSN 返回数据库连接串（优先 DATABASE_URL，否则分项拼装）。
func (c *Config) DSN() string {
	if c.Database.DSN != "" {
		return c.Database.DSN
	}
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		c.Database.Host, c.Database.Port, c.Database.User,
		c.Database.Password, c.Database.DBName, c.Database.SSLMode)
}

// ValidateRequired 校验必填项（不含可选依赖）。
func (c *Config) ValidateRequired() error {
	if c.DSN() == "" || (c.Database.DSN == "" && c.Database.Host == "") {
		return fmt.Errorf("数据库未配置：请设置 DATABASE_URL 或 DB_HOST 等")
	}
	switch c.Auth.Provider {
	case "builtin", "casdoor":
	default:
		return fmt.Errorf("未知认证方式 %q（应为 builtin 或 casdoor）", c.Auth.Provider)
	}
	if (c.Server.TLSCert == "") != (c.Server.TLSKey == "") {
		return fmt.Errorf("tls_cert 与 tls_key 必须同时配置")
	}
	switch c.Server.TLSClientAuth {
	case "", "none":
	case "request", "require":
		if c.Server.TLSClientCA == "" {
			return fmt.Errorf("tls_client_auth=%s 时需配置 tls_client_ca", c.Server.TLSClientAuth)
		}
	default:
		return fmt.Errorf("tls_client_auth 只能是 none/request/require")
	}
	return nil
}

func setStr(dst *string, env string) {
	if v := os.Getenv(env); v != "" {
		*dst = v
	}
}

func setInt(dst *int, env string) {
	if v := os.Getenv(env); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*dst = n
		}
	}
}

func setBool(dst *bool, env string) {
	if v := os.Getenv(env); v != "" {
		*dst = v == "true" || v == "1"
	}
}

// ParseExternalBinaries 解析 "name=url,name2=script:url2" 形式的白名单。
//
// 用于环境变量 EXTERNAL_BINARIES；name 只允许字母数字、点、下划线、短横线。
func ParseExternalBinaries(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("白名单项 %q 缺少 =", pair)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !validExternalName(k) {
			return nil, fmt.Errorf("白名单名称 %q 非法（仅允许字母数字、点、下划线、短横线）", k)
		}
		if v == "" {
			return nil, fmt.Errorf("白名单 %s 缺少地址", k)
		}
		out[k] = v
	}
	return out, nil
}

// validExternalName 校验白名单名称，避免路径分隔符与控制字符。
func validExternalName(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	return regexpExternalName.MatchString(s)
}

var regexpExternalName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// regexpEnvName 合法环境变量名。
var regexpEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func splitTrim(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}
