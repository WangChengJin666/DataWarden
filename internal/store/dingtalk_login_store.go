package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

// dingtalkSettingsRow 是 dingtalk_login_settings 的行 id。单行表，写死常量。
const dingtalkSettingsRow int16 = 1

// oauthStateTTL 是扫码 state 的有效期。
//
// 5 分钟足够扫码 + 在手机上点确认；再长就给了别人捡二维码的时间。
const oauthStateTTL = 5 * time.Minute

// oauthStateBytes 是 state 的随机字节数。32 字节足够不可猜。
const oauthStateBytes = 32

// ErrDingTalkSettingsRowMissing 表示单行配置行不存在（被手工删掉 / 迁移没跑成）。
//
// 读路径容忍它（返回全关闭的默认值），写路径必须报出来：
// 否则「保存成功」是假的——页面显示已保存，重启后配置消失。
var ErrDingTalkSettingsRowMissing = errors.New("dingtalk_login_settings 配置行不存在")

// DingTalkLoginStore 负责钉钉登录的配置、OAuth state 与账号绑定。
//
// 账号相关的读写都落在这一个 store 而不是塞进 UserStore：
// 「按 unionId 查 / 按手机号绑定 / 自动建号」是一组需要**同事务**的原子操作，
// 拆到两个 store 就得靠调用方自己开事务，漏一处就是半绑定状态。
type DingTalkLoginStore struct {
	pool *pgxpool.Pool
}

func NewDingTalkLoginStore(pool *pgxpool.Pool) *DingTalkLoginStore {
	return &DingTalkLoginStore{pool: pool}
}

// GetSettings 读取配置（含凭据明文，供换取身份使用）。
//
// 行不存在时返回「全关闭」的默认值而不是错误：走到这条分支说明有人手工删了行，
// 此时「不显示二维码」比「启动失败」更合适。写路径命中 0 行必须报
// ErrDingTalkSettingsRowMissing，不能让「保存成功」变成一句空话。
func (s *DingTalkLoginStore) GetSettings(ctx context.Context) (*model.DingTalkLoginSettings, error) {
	var out model.DingTalkLoginSettings
	err := s.pool.QueryRow(ctx,
		`SELECT enabled, app_key, app_secret, redirect_uri, sync_enabled, sync_hour,
		        last_sync_at, last_sync_count, updated_at, updated_by
		   FROM dingtalk_login_settings WHERE id = $1`, dingtalkSettingsRow,
	).Scan(&out.Enabled, &out.AppKey, &out.AppSecret, &out.RedirectURI,
		&out.SyncEnabled, &out.SyncHour, &out.LastSyncAt, &out.LastSyncCount,
		&out.UpdatedAt, &out.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return &model.DingTalkLoginSettings{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get dingtalk settings: %w", err)
	}
	return &out, nil
}

// UpdateSettings 整体保存配置。
//
// app_key / app_secret 为空表示「不修改」（与 notify_settings 同一约定）：
// 凭据不回显给前端，页面上永远是空的，若把空值当「清空」写库，
// 管理员只改一下回调地址就会把凭据抹掉。真正的清空走 ClearCredentials。
func (s *DingTalkLoginStore) UpdateSettings(ctx context.Context, cfg *model.DingTalkLoginSettings, by int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings SET
		   enabled       = $1,
		   app_key       = CASE WHEN $2 = '' THEN app_key    ELSE $2 END,
		   app_secret    = CASE WHEN $3 = '' THEN app_secret ELSE $3 END,
		   redirect_uri  = $4,
		   sync_enabled  = $5,
		   sync_hour     = $6,
		   updated_at    = now(),
		   updated_by    = $7
		 WHERE id = $8`,
		cfg.Enabled, cfg.AppKey, cfg.AppSecret, cfg.RedirectURI,
		cfg.SyncEnabled, cfg.SyncHour, by, dingtalkSettingsRow,
	)
	if err != nil {
		return fmt.Errorf("update dingtalk settings: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDingTalkSettingsRowMissing
	}
	return nil
}

// ClearCredentials 清空凭据、关闭登录，并把同一次请求里的非凭据字段一起落库。
//
// 单独一个方法而不是「Update 传空」：Update 里空值表示不修改，
// 两个语义不能挤在同一个参数上。
//
// **cfg 必须一起传**：页面上「清空凭据」发的是一个完整表单（回调地址、
// 同步开关、同步小时都在里面）。早先的签名只收 by，这些字段会被静默丢弃
// 却回 200——管理员改过的回调地址凭空回滚，没有任何提示。
// 放在同一条 UPDATE 里而不是「先清空再 Update」：两条语句之间失败会留下
// 「凭据没了、配置还是旧的」这种半状态，而清空凭据是不可逆的。
//
// enabled 恒为 FALSE：清空凭据后扫码登录必然不可用，留着 TRUE 只会让
// 登录页继续显示一个必然失败的入口。
func (s *DingTalkLoginStore) ClearCredentials(ctx context.Context, cfg *model.DingTalkLoginSettings, by int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings SET
		   app_key = '', app_secret = '', enabled = FALSE,
		   redirect_uri = $1, sync_enabled = $2, sync_hour = $3,
		   updated_at = now(), updated_by = $4
		 WHERE id = $5`,
		cfg.RedirectURI, cfg.SyncEnabled, cfg.SyncHour, by, dingtalkSettingsRow,
	)
	if err != nil {
		return fmt.Errorf("clear dingtalk credentials: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDingTalkSettingsRowMissing
	}
	return nil
}

// SaveSyncResult 记录一次**成功**同步的时间与在职人数。
//
// last_sync_count 是「名单骤降」fail-safe 的判据：下一次同步要拿它比。
// 只有成功才写——失败的那次一个账号都没改，把它记成「上次同步」会污染判据。
//
// **刻意不写 updated_at / updated_by**：那两列回答的是「这份配置最后是谁在什么时候改的」，
// 而同步是系统在跑、不是管理员在改。写进去会让配置页的「最后更新时间」在每天
// 凌晨自己往前跳，管理员据此判断「配置有没有被人动过」就失效了。
func (s *DingTalkLoginStore) SaveSyncResult(ctx context.Context, at time.Time, count int) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings
		    SET last_sync_at = $1, last_sync_count = $2
		  WHERE id = $3`,
		at, count, dingtalkSettingsRow,
	)
	if err != nil {
		return fmt.Errorf("save dingtalk sync result: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDingTalkSettingsRowMissing
	}
	return nil
}

// ErrDingTalkBaselineMissing 表示没有可重置的基线（从未成功同步过）。
//
// 判定必须**下推到这条 UPDATE 的 WHERE 里**，不能只靠 handler 的前置检查：
// handler 是在锁外读 before 再决定的，读到 nil 之后、返回 409 之前，一轮同步
// 刚好写入了基线——管理员看到「当前没有同步基线，无需重置」，而实际需要重置、
// 同步仍永久停摆。
var ErrDingTalkBaselineMissing = errors.New("dingtalk sync baseline not set")

// ResetSyncBaseline 清空「上次同步」判据，让下一轮重新建立基线。
//
// 这是「判据失效 / 名单骤降被拦下」之后**唯一受支持的恢复路径**。
// 没有它，同步会永久停摆：SaveSyncResult 只在成功时写，而这两条路径永远不成功，
// 管理员只能手工连库 UPDATE 才知道要改什么。
//
// 置成 NULL（= 从未同步过）而不是 0：run() 的 fail-safe 3 会把下一轮当成
// 「首次同步」，只记录在职名单、一个账号都不停用——这正是「我不知道基线对不对」
// 时唯一安全的行为。重置本身不做任何停用。
//
// 与 SaveSyncResult 相反，这里**要**写 updated_at / updated_by：
// 重置是管理员的一次显式操作，「最后更新时间」必须如实反映。
func (s *DingTalkLoginStore) ResetSyncBaseline(ctx context.Context, by int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE dingtalk_login_settings
		    SET last_sync_at = NULL, last_sync_count = 0,
		        updated_at = now(), updated_by = $1
		  WHERE id = $2 AND last_sync_at IS NOT NULL`,
		by, dingtalkSettingsRow,
	)
	if err != nil {
		return fmt.Errorf("reset dingtalk sync baseline: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// 命中 0 行只有两种可能：种子行不存在，或本来就没有基线。
		// **必须分开报**：种子行缺失是「迁移没跑完整」，管理员要去查迁移；
		// 回「没有基线，无需重置」会让他以为一切正常，而实际上配置行根本不在，
		// 之后的保存与同步都会失败。
		// 探针只有这一处实现（SettingsRowExists）：同一条 SQL 抄两遍的话，
		// 将来改表名 / 改行 id 时必然只改一处，而两处都不会有测试能发现。
		exists, err := s.SettingsRowExists(ctx)
		if err != nil {
			return err
		}
		if !exists {
			return ErrDingTalkSettingsRowMissing
		}
		return ErrDingTalkBaselineMissing
	}
	return nil
}

// SettingsRowExists 回答「配置种子行在不在」。
//
// 读路径（GetSettings）对缺失的行是**容忍**的（回全关闭的默认值），因此调用方
// 拿不到「行不存在」这个事实；而写路径必须区分它——把「迁移没跑完整」报成
// 「没有同步基线，无需重置」会让管理员以为一切正常。
func (s *DingTalkLoginStore) SettingsRowExists(ctx context.Context) (bool, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM dingtalk_login_settings WHERE id = $1)`,
		dingtalkSettingsRow,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("probe dingtalk settings row: %w", err)
	}
	return exists, nil
}

// NewState 生成一个一次性 state 并落库，顺带清掉已过期的行。
//
// **清理必须挂在这里**：state 表唯一的另一个清理入口在离职同步的 tick 里，
// 而那条路径要求「开了同步 + 到了同步小时 + 今天还没同步过」。
// 管理员完全可以只开扫码登录、不开离职同步——那时过期行永远没人清，
// 而 /auth/dingtalk/config 是**公开无鉴权**接口，未登录循环调用就能把表撑爆。
// 放在这条语句里成本可忽略（一条 DELETE，走 expires_at 索引）。
func (s *DingTalkLoginStore) NewState(ctx context.Context) (string, error) {
	buf := make([]byte, oauthStateBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}
	state := hex.EncodeToString(buf)
	// 过期时间用**数据库的 now()** 算，而不是应用时钟：ConsumeState / 清理都拿
	// 数据库的 now() 比，两端时钟偏差超过 5 分钟时，用应用时钟写的 state 会
	// 刚生成就「已过期」，表现为用户扫码必然失败且没有任何线索。
	_, err := s.pool.Exec(ctx,
		`WITH purge AS (
		   DELETE FROM dingtalk_oauth_state WHERE expires_at <= now()
		 )
		 INSERT INTO dingtalk_oauth_state (state, expires_at)
		 VALUES ($1, now() + make_interval(secs => $2))`,
		state, int(oauthStateTTL.Seconds()),
	)
	if err != nil {
		return "", fmt.Errorf("insert oauth state: %w", err)
	}
	return state, nil
}

// ConsumeState 消费一个 state。无效、过期、已被消费都返回 ErrOAuthStateInvalid。
//
// 一次性由「删除即消费」保证，不靠「先查后删」：后者在并发下两个请求都能查到。
func (s *DingTalkLoginStore) ConsumeState(ctx context.Context, state string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM dingtalk_oauth_state WHERE state = $1 AND expires_at > now()`, state)
	if err != nil {
		return fmt.Errorf("consume oauth state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return model.ErrOAuthStateInvalid
	}
	return nil
}

// PurgeExpiredStates 清理过期 state，顺带在同步任务里调一次。
func (s *DingTalkLoginStore) PurgeExpiredStates(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM dingtalk_oauth_state WHERE expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("purge oauth states: %w", err)
	}
	return tag.RowsAffected(), nil
}

// DingTalkLoginResult 是一次扫码登录在账号侧的结果。
type DingTalkLoginResult struct {
	UserID   int64
	Username string
	Role     string
	// Created 表示这次登录新建了账号。
	Created bool
	// Bound 表示这次登录把钉钉身份绑到了一个已有账号上。
	Bound bool
	// PasswordSet 为 false 时前端要引导首次设置密码。
	PasswordSet bool
}

// ResolveLogin 按绑定规则把钉钉身份落到平台账号上。
//
// 三条分支（顺序不能变）：
//  1. unionId 已绑定 → 直接登录
//  2. 手机号命中一个**从未绑定过钉钉**的账号 → 绑定它
//  3. 都没命中 → 新建 developer 账号，username = 手机号，密码置哨兵
//
// 全部在同一个事务里完成：半绑定状态（写了 unionId 却没建号、或者建了号却
// 没写 unionId）会让人下次扫码重新走一遍分支 2/3，行为不可预期。
//
// 并发：两个人同时用同一身份扫码，会同时落到分支 3，唯一索引让其中一个失败。
// 这里捕获唯一冲突后**整体重试一次**——重试时分支 1 就能命中。
func (s *DingTalkLoginStore) ResolveLogin(ctx context.Context, id model.DingTalkIdentity) (*DingTalkLoginResult, error) {
	unionID := strings.TrimSpace(id.UnionID)
	mobile := strings.TrimSpace(id.Mobile)
	name := trimDisplayName(id.Name)
	if unionID == "" {
		return nil, model.ErrDingTalkUnionIDRequired
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		res, err := s.resolveOnce(ctx, unionID, mobile, name)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if errors.Is(err, errBindRaced) {
			// 分支 2 的绑定被并发抢先了：重试一次，让它落到「已绑别人 → 拒绝」。
			continue
		}
		if !isUniqueViolation(err) {
			return nil, err
		}
		// 唯一冲突分两种，绝不能一律重试、也绝不能把裸 pgx 错误抛给上层：
		//   - 撞 unionId 唯一索引：同一身份被并发插入，重试即可命中分支 1。
		//   - 撞 username 唯一索引：另一个 unionId 抢先用这个手机号建了号。
		//     按绑定规则这就是「该手机号已绑定另一个钉钉身份」，要翻译成业务哨兵，
		//     否则用户看到的是一句 500「登录服务暂时不可用」，而不是「请联系管理员」。
		//     （顺带说明：pgx 的 PgError.Error() 只输出 Severity + Message + SQLSTATE，
		//     **不含 DETAIL**，所以 `%v` 不会把手机号打进日志——见
		//     TestPgErrorFormat_OmitsDetailAndWhere。不外传裸错误是口径问题，不是防泄漏。）
		if uniqueViolationOn(err, dingtalkUnionIDIndex) {
			continue
		}
		if uniqueViolationOn(err, appUserUsernameIndex) {
			return nil, model.ErrDingTalkMobileBoundToOther
		}
		// 认不出撞的是哪个索引（将来加了新的唯一约束就会走到这里）：
		// 不把裸 pgx 错误抛给上层——返回固定的 errResolveConflict，
		// 让上层一眼知道「这是并发冲突」而不是某个看不懂的数据库错误；
		// 原始错误（含约束名）只留在下面这条日志里。
		log.Printf("dingtalk resolve login: unknown unique violation: %v", err)
		return nil, errResolveConflict
	}
	// 重试耗尽：不要把内部哨兵（errBindRaced）或裸 pgx 错误原样抛给上层——
	// handler 认不出它们，只会落进 default 分支回一句「登录服务暂时不可用」，
	// 对排查毫无增量。这里统一成 errResolveConflict，
	// 真实原因（并发竞争 / 唯一冲突）留给下面这条日志。
	log.Printf("dingtalk resolve login: retries exhausted: %v", lastErr)
	return nil, errResolveConflict
}

// errResolveConflict 是「并发冲突 / 认不出撞了哪个唯一约束」时对外的统一错误。
//
// **刻意不 wrap 原始 pgx 错误**：handler 的 default 分支只回一句固定文案，
// 带上去也没有任何信息增量；日志里必须留原文，所以调用点在返回之前先
// log.Printf 一次。
var errResolveConflict = errors.New("resolve dingtalk login: 登录状态冲突，请重试")

// 唯一约束名。用来区分「撞的是哪个索引」，见 ResolveLogin 的分流。
const (
	dingtalkUnionIDIndex = "idx_app_user_dingtalk_unionid"
	appUserUsernameIndex = "app_user_username_key"
)

// uniqueViolationOn 判断错误是否为撞上指定唯一索引的 23505。
func uniqueViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == uniqueViolation && pgErr.ConstraintName == constraint
}

// dingtalkBlankChars 是与 Go strings.TrimSpace / unicode.IsSpace **完全一致**的
// 空白字符集，供 SQL 的 btrim 使用。
//
// 为什么不能用默认的 `btrim(x)`：它只裁 ASCII 空格，而 Go 的 TrimSpace 还会裁
// \t \n \v \f \r U+0085 U+00A0 U+1680 U+2000..U+200A U+2028 U+2029 U+202F
// U+205F U+3000。两边不等价时，只含这些字符的 unionId 会在读（Go）与写 / 索引
// （SQL）之间分叉：Go 判「从未绑定」→ 继续 UPDATE → SQL 守卫判「已绑定」→ 命中
// 0 行 → 三次重试同样失败 → 永久 500，且提示与真实原因无关。
//
// 判「是否绑定」的 SQL 一共**五处**，必须全部用这一份字面量，改一处漏一处就是
// 新的分叉：
//   1. resolveOnce 分支 1 的查询（带上它才能用上 0030 的部分索引）；
//   2. resolveOnce 分支 2 的 UPDATE 守卫（dingtalkUnboundPredicate）；
//   3. BoundActiveUsers；
//   4. DisableByUnionID；
//   5. 迁移 0030 的索引谓词。
//
// 另有 resolveOnce 分支 2 的 **Go 判据** `strings.TrimSpace(*bound) != ""`，
// 用的也是同一份空白集口径——与上面五处 SQL **合起来六处**，与迁移 0034 / 0035
// 写进 pg_description 的那条注释一致（0035 是最终写入者，每次启动覆盖 0034 那条）。
// 两个数字（这里是「SQL 五处」、那里是「六处」）定义不同、都不算错，
// 但改字面量时两处都要看。
//
// ⚠ **要改这个字面量，必须新增一个迁移**（不能就地改 0030）：
//   0030 的形状判据只比对 `btrim(dingtalk_unionid, ` 这个**前缀**，刻意不比对空白集
//   内容（比对的话，任何对空白集的合法调整都会让索引每次启动重建一次）。所以改完
//   字面量之后，已经建好的索引**不会**被重建，老谓词会一直留在库里——又是一次
//   「读（Go）与写 / 索引（SQL）分叉」，而且要到有人写入那个新空白字符才会炸。
//   迁移只增不改，所以这条说明写在这里而不是 0030 的注释里。
const dingtalkBlankChars = `U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000'`

// dingtalkUnboundPredicate / dingtalkBoundPredicate 是「是否绑定」的 SQL 判据。
const (
	dingtalkUnboundPredicate = "btrim(dingtalk_unionid, " + dingtalkBlankChars + ") = ''"
	dingtalkBoundPredicate   = "btrim(dingtalk_unionid, " + dingtalkBlankChars + ") <> ''"
)

// errBindRaced 表示分支 2 的绑定 UPDATE 命中 0 行：另一个事务抢先绑上了。
//
// 内部哨兵，不出包：外层据此重试，重试时 SELECT 会看到「已绑别人」并按规则拒绝。
var errBindRaced = errors.New("dingtalk bind raced")

// trimDisplayName 归一钉钉昵称：去首尾空白，并按 rune 截断到上限。
//
// 截断而不是拒绝：昵称长度由钉钉决定，为了一个展示字段把人的登录拒掉
// 是本末倒置。账号管理接口走的是另一条路（超长直接 400），两条口径不同
// 但都收在 model.MaxDisplayNameLen 这一个常量上。
//
// **截断之后必须再 trim 一次**：先 trim 再截断，截断点可能正好落在一个
// 「原本在中间」的空白上，把它变成尾随空白——`"名"×63 + " " + "字"×10`
// 截到 64 个 rune 就是 `"名"×63 + " "`，写进库里的姓名带一个看不见的尾空格。
// 后果不是显示难看而已：审计页按姓名精确匹配（`u.display_name = $n`），
// 照着屏幕上的名字搜会搜不到。
func trimDisplayName(name string) string {
	name = strings.TrimSpace(name)
	if r := []rune(name); len(r) > model.MaxDisplayNameLen {
		return strings.TrimSpace(string(r[:model.MaxDisplayNameLen]))
	}
	return name
}

func (s *DingTalkLoginStore) resolveOnce(ctx context.Context, unionID, mobile, name string) (*DingTalkLoginResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 分支 1：unionId 已绑定。
	var (
		uid      int64
		username string
		role     string
		status   string
		hash     string
	)
	// 带上索引谓词里的 `btrim(...) <> ''`：0030 建的是**部分索引**，规划器无法证明
	// 参数 $1 满足谓词，缺了这个条件就用不上索引，每次扫码登录都要全表扫 app_user。
	// 语义上它恒真（unionID 进来前已 TrimSpace 且非空），只是把「能用索引」这件事
	// 变成规划器看得懂的形状。
	err = tx.QueryRow(ctx,
		`SELECT id, username, role, status, password_hash
		   FROM app_user WHERE dingtalk_unionid = $1 AND `+dingtalkBoundPredicate, unionID,
	).Scan(&uid, &username, &role, &status, &hash)
	if err == nil {
		if model.UserStatus(status) != model.StatusActive {
			return nil, model.ErrLoginAccountInactive
		}
		// 姓名为空才补写：超管在账号管理页手填的姓名优先，
		// 每次扫码都覆盖等于让管理员改的名字活不过一次登录。
		if err := backfillDisplayName(ctx, tx, uid, name); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
		return &DingTalkLoginResult{
			UserID: uid, Username: username, Role: role,
			PasswordSet: auth.IsPasswordSet(hash),
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("query by unionid: %w", err)
	}

	// 没手机号就没法建号、也没法匹配已有账号：直接拒，不造无名账号。
	if mobile == "" {
		return nil, model.ErrDingTalkMobileRequired
	}

	// 分支 2：手机号命中已有账号。
	var bound *string
	// FOR UPDATE：两个不同 unionId 同时扫到同一个未绑定手机号时，
	// 必须让其中一个先拿到行锁。少了它，两条 UPDATE 都会成功（第二次等锁后
	// 照写），后登录的人会**静默覆盖**先登录者的绑定——先登录者下次扫码
	// 撞「已绑别人」被永久锁死，后登录者白得一个不属于自己 unionId 的账号。
	err = tx.QueryRow(ctx,
		`SELECT id, username, role, status, password_hash, dingtalk_unionid
		   FROM app_user WHERE username = $1 FOR UPDATE`, mobile,
	).Scan(&uid, &username, &role, &status, &hash, &bound)
	if err == nil {
		// 状态先判：停用账号连「它绑没绑过钉钉」都不该对外说，
		// 设计表里停用统一回 401（让用户去找管理员），而不是 409。
		if model.UserStatus(status) != model.StatusActive {
			return nil, model.ErrLoginAccountInactive
		}
		if bound != nil && strings.TrimSpace(*bound) != "" {
			// 这个手机号曾经属于另一个人（号码二次放号）。自动绑定等于送账号。
			return nil, model.ErrDingTalkMobileBoundToOther
		}
		// 守卫条件与 FOR UPDATE 是两道：行锁挡住同事务路径的竞争，
		// `IS NULL OR = ''` 挡住「读到的值在等锁期间已经变了」——
		// 命中 0 行说明被抢先了，交外层重试（重试会落到上面的拒绝分支）。
		//
		// **空串必须与 NULL 同等对待**：分支 2 上面的判据把 '' 当「从未绑定」，
		// 守卫若只认 NULL，一个被手工写成 '' 的账号会命中 0 行 → errBindRaced →
		// 三次重试全部同样失败 → 500，也就是永久绑不上。唯一索引的谓词
		// （迁移 0030）同样把空串排除在外，两边口径一致。
		tag, err := tx.Exec(ctx,
			`UPDATE app_user SET dingtalk_unionid = $1, dingtalk_bound_at = now()
			  WHERE id = $2 AND (dingtalk_unionid IS NULL OR `+dingtalkUnboundPredicate+`)`,
			unionID, uid)
		if err != nil {
			return nil, fmt.Errorf("bind unionid: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil, errBindRaced
		}
		// 绑定成功后再补姓名（同样只在为空时写），与建号走同一份判据。
		if err := backfillDisplayName(ctx, tx, uid, name); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
		return &DingTalkLoginResult{
			UserID: uid, Username: username, Role: role, Bound: true,
			PasswordSet: auth.IsPasswordSet(hash),
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("query by mobile: %w", err)
	}

	// 分支 3：新建账号。role 固定 developer、status 固定 active、
	// 密码置哨兵（本人首次设置前无法用密码登录）。
	// display_name 取钉钉昵称（可能为空：通讯录权限没开全时钉钉不返回）。
	if err := tx.QueryRow(ctx,
		`INSERT INTO app_user (username, display_name, email, password_hash, role, status,
		                       dingtalk_unionid, dingtalk_bound_at)
		 VALUES ($1, $2, '', $3, $4, $5, $6, now()) RETURNING id`,
		mobile, name, auth.PasswordNotSetSentinel, string(model.RoleDeveloper),
		string(model.StatusActive), unionID,
	).Scan(&uid); err != nil {
		// 唯一冲突交给外层重试：可能是并发插入同一 unionId。
		if isUniqueViolation(err) {
			return nil, err
		}
		return nil, fmt.Errorf("insert dingtalk user: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return &DingTalkLoginResult{
		UserID: uid, Username: mobile, Role: string(model.RoleDeveloper),
		Created: true, PasswordSet: false,
	}, nil
}

// backfillDisplayName 在姓名为空时写入钉钉昵称。
//
// 「只在为空时写」是硬要求：超管在账号管理页手填的姓名优先，
// 每次扫码都覆盖等于让管理员改的名字活不过一次登录。
// 条件放在 SQL 的 WHERE 里而不是先读后写：分支 1 没有锁行，
// 先读后写会与管理员的编辑互相覆盖。
//
// **空白集必须与 Go 侧同口径**（用 dingtalkBlankChars 而不是默认的 `btrim(x)`）：
// 判「姓名是否为空」在 Go 里是 `strings.TrimSpace`，它认 25 个空白字符；
// 默认 `btrim(x)` 只裁 ASCII 空格。分叉时：库里存着 `\u3000`（全角空格）
// 这类「只含非 ASCII 空白」的姓名，Go 认为它是空的、SQL 认为它不是，
// 于是永远补不上昵称——账号一直显示一个看不见的姓名，扫码多少次都一样。
// 这与 dingtalk_unionid 那六处同口径是同一个坑（见 dingtalkBlankChars 的注释）。
//
// **失败就阻断登录，不要改成「记日志后继续」**：两个调用点都在事务里，
// 而这条 UPDATE 一旦报错，事务就进了 aborted 状态——PostgreSQL 会接受随后的
// COMMIT 但把它当 ROLLBACK 处理，pgx 的 `Commit()` 返回 `ErrTxCommitRollback`
// （v5 `tx.go`：「commit unexpectedly resulted in rollback」）。
// 也就是说「忽略错误继续登录」做不到：账号这次能登进去，绑定的 unionId /
// 新建的账号却都没落库，下次扫码分支全变，问题从一次报错变成静默的
// 「绑定丢了」或「每次扫码都新建账号」。报错阻断反而是更诚实的口径。
func backfillDisplayName(ctx context.Context, tx pgx.Tx, uid int64, name string) error {
	if name == "" {
		return nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE app_user SET display_name = $1 WHERE id = $2 AND btrim(display_name, `+dingtalkBlankChars+`) = ''`,
		name, uid); err != nil {
		return fmt.Errorf("backfill display name: %w", err)
	}
	return nil
}

// BoundUser 是一个已绑定钉钉且仍可登录的账号。
type BoundUser struct {
	UserID   int64
	Username string
	UnionID  string
}

// BoundActiveUsers 返回所有「绑定了钉钉且 active」的账号。
//
// WHERE 里的 `dingtalk_unionid IS NOT NULL` 是硬性要求：
// 同步前就存在的密码账号没有钉钉标识，绝不能被当成离职处理。
// 少了这个条件，一次同步会把所有老账号停用。
//
// 顺带排除空串与纯空白串：分支 2 把它们当「从未绑定」，这里若把它们当已绑定，
// 一个被手工写空串的账号会每晚进名单、又因为 members[""] 查不到而被反复停用。
// 唯一索引的谓词（迁移 0030）同样排除空串，读、写、索引三处口径一致。
func (s *DingTalkLoginStore) BoundActiveUsers(ctx context.Context) ([]BoundUser, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, username, dingtalk_unionid
		   FROM app_user
		  WHERE dingtalk_unionid IS NOT NULL AND `+dingtalkBoundPredicate+`
		    AND status = 'active'`)
	if err != nil {
		return nil, fmt.Errorf("query bound users: %w", err)
	}
	defer rows.Close()

	var out []BoundUser
	for rows.Next() {
		var u BoundUser
		if err := rows.Scan(&u.UserID, &u.Username, &u.UnionID); err != nil {
			return nil, fmt.Errorf("scan bound user: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// DisableByUnionID 把一个已绑定的账号置为停用，返回是否真的改了行。
//
// 只改 active：disabled 是可恢复的，deleted 会改写用户名且不可逆——
// 同步任务没有资格做不可逆的事。
func (s *DingTalkLoginStore) DisableByUnionID(ctx context.Context, unionID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE app_user SET status = $1
		  WHERE dingtalk_unionid = $2 AND `+dingtalkBoundPredicate+`
		    AND status = $3`,
		string(model.StatusDisabled), unionID, string(model.StatusActive),
	)
	if err != nil {
		return false, fmt.Errorf("disable by unionid: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SetInitialPassword 给「尚未设置密码」的账号写入密码哈希。
//
// WHERE 里带着哨兵条件：这是一次性入口，已经有密码的账号不能通过它覆盖密码
// （那等于绕过「校验旧密码」直接改密）。命中 0 行由调用方判定。
func (s *DingTalkLoginStore) SetInitialPassword(ctx context.Context, userID int64, hash string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE app_user SET password_hash = $1
		  WHERE id = $2 AND password_hash = $3 AND status = $4`,
		hash, userID, auth.PasswordNotSetSentinel, string(model.StatusActive),
	)
	if err != nil {
		return false, fmt.Errorf("set initial password: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
