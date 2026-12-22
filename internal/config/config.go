package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/opensourceprj/datawarden/internal/secret"
)

// Config 是全应用唯一的配置来源。所有模块只接受 Config，不直接读环境变量。
type Config struct {
	HTTPAddr         string
	DatabaseURL      string
	JWTSecret        string
	// MasterKey 是数据源连接密码的主密钥（32 字节），由 DATAWARDEN_MASTER_KEY
	// 解 base64 得到。**必填**：缺它就无法解密任何已存凭据，
	// 与其让服务带着「所有数据源都连不上」跑起来，不如启动直接失败。
	//
	// 只在内存里保存解析后的字节；日志、错误信息里一律不回显它的值。
	MasterKey []byte
	QueryTimeoutSec  int
	RedisScanMaxKeys int
	QueryRowLimit    int
	// AuthzRefreshSec 是 Casbin 策略的重建间隔（秒）。
	//
	// 授权记录带 expires_at，但 Casbin 的策略在内存里：
	// 只在启动和「审批通过」两个时刻重建的话，一条过期授权会一直生效到下次重启，
	// 这是真实的越权窗口。所以必须定时把数据库现状刷回内存。
	AuthzRefreshSec int
	// ChangeExecTimeoutSec 是数据更新工单单条语句的执行上限（秒）。
	//
	// 默认 300：给一张大表加索引、批量改历史数据都是正常工单，
	// 查询那套 30 秒会让它们全部失败。
	ChangeExecTimeoutSec int
	// ChangeSnapshotMaxRows 是数据更新工单**单条语句**可自动回滚的最大命中行数。
	//
	// 执行前平台会把将被改动的行整行取出来存成快照（JSONB），回滚语句也逐行生成，
	// 所以这个数直接决定单张工单的落库大小与回滚耗时。默认 50000（见
	// DefaultChangeSnapshotMaxRows）：超过上限的批量改动在提交时被拒绝并提示缩小范围，
	// 而不是执行了却撤不回来。配 0 或负数按默认处理。
	ChangeSnapshotMaxRows int
	// ChangeScheduleSec 是定时工单的调度轮询间隔（秒）。
	//
	// 30 秒意味着最坏情况比计划时间晚 30 秒执行：用户填的是分钟级，
	// 更密没有意义，更疏会让「凌晨 2:00」变成「2:05」。
	//
	// **不提供关闭开关**：关掉调度却留着定时单，等于所有定时单永远停在
	// approved，比没有这个功能更糟。
	ChangeScheduleSec int

	// DingTalkWebhook / DingTalkSecret 是钉钉群机器人的凭据，**只用于首次导入**。
	//
	// 通知配置已经改为在页面上维护，存在元数据库的 notify_settings 表里
	// （保存后经 notify.Hub 热替换即时生效，不需要重启）。启动时如果库里的
	// 配置从未初始化过，这三个值会被导入一次，避免老部署升级后通知静默消失。
	//
	// 也就是说：**运行时以库为准，env 不是权威来源**。
	// 管理员在页面上改过之后，env 里的值不再起作用；清空配置也不会被 env 复活
	// （判断依据是 notify_settings.seeded_at，见迁移 0020）。
	//
	// 凭据在库里是明文存放，与 datasource.password 同一口径，理由见迁移 0019。
	DingTalkWebhook string
	DingTalkSecret  string

	// NotifyBaseURL 是平台对外地址（如 https://datawarden.example.com），
	// 用于拼通知里的跳转链接。空表示链接留空——宁可不带链接，
	// 也不要发出一个 http://localhost:5173/... 这种只有本机点得开的地址。
	// 同样只用于首次导入，之后以页面上的设置为准。
	NotifyBaseURL string

	// MCPEnabled 控制 /api/v1/mcp 是否注册。关闭时路由直接返回 404，
	// 不是 403：MCP 客户端遇到 403 会当成「配置错了」反复重试，
	// 404 才会让它停下来报告「地址不存在」。
	MCPEnabled bool
	// MCPMaxRows 是 MCP 查询工具返回行数的硬上限。
	// 与网页的 QUERY_ROW_LIMIT 分开：模型不需要 500 行，行数越多越贵，
	// 也越容易把敏感数据带进对话。
	MCPMaxRows int

	// TrustedProxies 是被信任的反向代理网段（CIDR 或 IP，逗号分隔）。
	//
	// **默认为空 = 不信任任何代理**：gin 出厂默认信任所有代理，ClientIP() 会
	// 无条件采信 X-Forwarded-For，任何人都能伪造来源 IP——审计里记的是假 IP，
	// 公开接口的 per-IP 限流被「每个请求换一个头」绕开。
	// 只有真的部署在 nginx / LB 后面时，才把那一跳的网段填进来。
	TrustedProxies []string
}

// DefaultChangeSnapshotMaxRows 是 CHANGE_SNAPSHOT_MAX_ROWS 缺省时的值，
// 与 changesvc.DefaultMaxSnapshotRows 必须一致（config_test 守着）。
const DefaultChangeSnapshotMaxRows = 50000

// Load 从 getenv 读取配置。getenv 可注入，便于测试。
func Load(getenv func(string) string) (*Config, error) {
	cfg := &Config{
		HTTPAddr:              orDefault(getenv("HTTP_ADDR"), ":8080"),
		DatabaseURL:           getenv("DATABASE_URL"),
		JWTSecret:             getenv("JWT_SECRET"),
		QueryTimeoutSec:       orDefaultInt(getenv("QUERY_TIMEOUT_SEC"), 30),
		RedisScanMaxKeys:      orDefaultInt(getenv("REDIS_SCAN_MAX_KEYS"), 200),
		QueryRowLimit:         orDefaultInt(getenv("QUERY_ROW_LIMIT"), 500),
		AuthzRefreshSec:       orDefaultInt(getenv("AUTHZ_REFRESH_SEC"), 60),
		ChangeExecTimeoutSec:  orDefaultInt(getenv("CHANGE_EXEC_TIMEOUT_SEC"), 300),
		ChangeSnapshotMaxRows: positiveOrDefault(getenv("CHANGE_SNAPSHOT_MAX_ROWS"), DefaultChangeSnapshotMaxRows),
		ChangeScheduleSec:     atLeastOrDefault(getenv("CHANGE_SCHEDULE_SEC"), 30, minChangeScheduleSec),
		DingTalkWebhook:       strings.TrimSpace(getenv("DINGTALK_WEBHOOK")),
		DingTalkSecret:        strings.TrimSpace(getenv("DINGTALK_SECRET")),
		NotifyBaseURL:         strings.TrimRight(strings.TrimSpace(getenv("NOTIFY_BASE_URL")), "/"),
		MCPEnabled:            orDefaultBool(getenv("MCP_ENABLED"), true),
		MCPMaxRows:            orDefaultInt(getenv("MCP_MAX_ROWS"), 200),
		TrustedProxies:        splitCSV(getenv("TRUSTED_PROXIES")),
	}

	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	// 主密钥解析失败必须启动失败：长度不对 / 不是 base64 / 根本没配，
	// 三种都会让已加密的凭据永远解不开。错误信息只说「哪里不对」，
	// 不回显变量值（它本身就是密钥）。
	masterKey, err := secret.ParseKey(getenv("DATAWARDEN_MASTER_KEY"))
	if err != nil {
		return nil, fmt.Errorf("DATAWARDEN_MASTER_KEY 无效：%w", err)
	}
	cfg.MasterKey = masterKey
	if cfg.DingTalkWebhook != "" {
		if err := checkHTTPURL("DINGTALK_WEBHOOK", cfg.DingTalkWebhook); err != nil {
			return nil, err
		}
	}
	if cfg.NotifyBaseURL != "" {
		if err := checkHTTPURL("NOTIFY_BASE_URL", cfg.NotifyBaseURL); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// checkHTTPURL 校验配置里的对外地址只能是 http / https。
//
// 这两项都是**最容易填错又最难发现**的配置：漏了协议头、写错 scheme 的时候，
// 静默忽略的结果是「上线一周后才发现一条通知都没收到」；而启动直接失败
// 一眼就能看到。错误信息里只报变量名，不回显值——webhook 的 query 里带着
// access_token，它会被打进启动日志。
func checkHTTPURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s 不是合法 URL", name)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s 必须以 http:// 或 https:// 开头", name)
	}
	if u.Host == "" {
		return fmt.Errorf("%s 缺少主机名", name)
	}
	return nil
}

// LoadFromOS 是 Load 的生产入口。
//
// 启动时会尝试加载 .env.local / .env 文件，这样在 LiteIDE、VS Code 等
// 直接运行二进制的场景下也能拿到配置，不必再手动 `source .env.local`。
//
// 查找顺序（找到第一个就停）：
//  1. 环境变量 DATAWARDEN_ENV_FILE 指定的路径（最高优先级，便于特殊部署）
//  2. 当前工作目录及其各级父目录
//  3. 可执行文件所在目录及其各级父目录
//
// 第 3 步是为 IDE 场景准备的：LiteIDE 运行 build 出来的二进制时，
// 工作目录常常是 IDE 自身目录而非项目根，靠可执行文件位置才能定位到项目。
//
// 文件缺失不算错误（可能配置来自真实的进程环境或服务管理器）；
// 只有文件存在却读取失败（权限、编码等）才向上报告。
func LoadFromOS() (*Config, error) {
	if p := os.Getenv(envFileOverride); p != "" {
		if err := loadSingleEnvFile(p); err != nil {
			return nil, fmt.Errorf("load %s: %w", p, err)
		}
		return Load(os.Getenv)
	}

	roots := searchRoots()
	if err := loadFirstEnvFile(roots); err != nil {
		return nil, err
	}
	return Load(os.Getenv)
}

const envFileOverride = "DATAWARDEN_ENV_FILE"

// dotEnvCandidates 按优先级排列，先出现的先加载（先到先得，不覆盖已有值）。
var dotEnvCandidates = []string{".env.local", ".env"}

// searchRoots 返回按优先级排列的查找起始目录。
func searchRoots() []string {
	var roots []string
	if wd, err := os.Getwd(); err == nil {
		roots = append(roots, wd)
	}
	if exe, err := os.Executable(); err == nil {
		// 解析符号链接，得到真实路径。
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		roots = append(roots, filepath.Dir(exe))
	}
	return roots
}

// loadFirstEnvFile 依次尝试各起始目录，在找到的第一个配置文件处停止。
func loadFirstEnvFile(roots []string) error {
	for _, root := range roots {
		loaded, err := loadFromDirChain(root)
		if err != nil {
			return err
		}
		if loaded {
			return nil
		}
	}
	return nil
}

// loadFromDirChain 从 dir 开始逐级向上查找配置文件。
// 返回是否找到并加载了文件。
func loadFromDirChain(dir string) (bool, error) {
	for {
		for _, name := range dotEnvCandidates {
			p := filepath.Join(dir, name)
			err := LoadDotEnv(p)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return false, fmt.Errorf("load %s: %w", p, err)
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil
		}
		dir = parent
	}
}

// loadSingleEnvFile 加载显式指定的文件，文件不存在时报错而非静默忽略。
func loadSingleEnvFile(path string) error {
	if err := LoadDotEnv(path); err != nil {
		return err
	}
	return nil
}

// splitCSV 把逗号分隔的环境变量拆成去空白的非空片段。
//
// 空串返回 nil（不是空切片）：调用方用 len() 判「有没有配」，两者等价，
// 但 nil 在传给 gin.SetTrustedProxies 时语义更明确。
func splitCSV(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// positiveOrDefault 解析正整数；缺失、非法、非正数一律回落到默认值。
//
// 用于「0 没有意义」的配置（可回滚行数上限）：0 会让所有工单都提交不了，
// 与其让人排查为什么，不如按默认值跑。
func positiveOrDefault(v string, def int) int {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// minChangeScheduleSec 是调度轮询间隔的下限（秒）。
//
// 为什么不能只做「正数就收」：一轮 tick 是**串行**跑完整批单（最多 5 张，
// 一张可能跑几分钟），间隔配成 1 秒等于几乎不停地连库查询，而这些查询
// 全是「有没有到点的单」——绝大多数时候答案是没有。给一个下限，
// 让「手滑写成 1」变成 5，而不是变成一台空转的机器。
//
// 5 秒仍然远小于业务需要的精度：计划时间是分钟级的。
const minChangeScheduleSec = 5

// atLeastOrDefault 读一个整数配置，非法或低于下限时回退到 def。
//
// 低于下限不报错而是**抬到下限**：配置写错不该让服务起不来，
// 但也不该原样生效。
func atLeastOrDefault(v string, def, min int) int {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	if n < min {
		return min
	}
	return n
}

func orDefaultInt(v string, def int) int {
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// orDefaultBool 解析布尔型环境变量。只认 true/1/yes/on 与 false/0/no/off
// （大小写不敏感），其余一律取默认值并**不报错**——
// 这是开关类配置，写错一个词让整个服务起不来不值得。
func orDefaultBool(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	return def
}
