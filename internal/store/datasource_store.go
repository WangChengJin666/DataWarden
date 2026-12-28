package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/secret"
)

// ErrDatasourceNotFound 是「这行真的不存在」的哨兵。
//
// 在此之前 Get 的两种失败都只是一个普通 error：查不到（pgx.ErrNoRows）与
// 查询本身失败（连接断了、平台库重启）。调用方一律 `err != nil` 就当不存在，
// 于是**平台库瞬断会被报成「数据源不存在」**——用户看到的是「你选的那台库
// 被删了」，实际是数据库连不上，按提示去重建数据源只会把事情做错
// （第 12 轮复核 High）。
//
// 现在只有这一种情况回这个哨兵，其余错误都是包装过的底层错误，
// 调用方用 errors.Is(err, store.ErrDatasourceNotFound) 区分：
// 是它就回「不存在」，不是就必须回 5xx。
var ErrDatasourceNotFound = errors.New("datasource not found")

// ErrDatasourceNameTaken 表示数据源名已被占用。
//
// 名称上的唯一约束是用户输入问题（换一个名字即可），不是故障：
// 不翻译成哨兵，handler 只能看到包装后的 23505 文本，
// 于是「名字重复」被报成 500，运维还会被叫去查数据库日志。
var ErrDatasourceNameTaken = errors.New("datasource name already taken")

// ErrDatasourceInUse 表示数据源仍被授权或申请引用，不能删除。
//
// 数据库会用外键拦住这次删除（grant_record / grant_request 都引用 datasource）。
// 那本质上是一条业务拒绝：处置是「先撤销相关授权、处理未完成的申请」。
// 让它在 store 层就变成一个语义明确的错误，handler 才不用去解析 SQLSTATE，
// 也不会把约束名吐给用户。
var ErrDatasourceInUse = errors.New("datasource is still referenced")

// envIDForeignKey 是 datasource.env_id 的外键约束名（见迁移 0025）。
//
// 翻译 ErrEnvNotFound 时必须带上它：datasource 表上现在只有一个外键，
// 但「只有 23503 就够」是个**会过期的假设**——将来给这张表加第二个外键，
// 或者某张引用它的表改成 ON DELETE CASCADE / RESTRICT，同一个 SQLSTATE
// 就会被翻译成「请重新选择一个环境」，把用户引向错误的处置方向。
// 对不上就返回通用错误（500 + 日志），宁可报「内部错误」也不要报一个确定的错答案。
//
// 注意这个名字**不是**建表时写死的：迁移 0025 用的是未命名的
// `ADD COLUMN ... REFERENCES datasource_env(id)`，名字由 PG 按
// `<表>_<列>_fkey` 默认生成。所以本常量与真实约束名的一致性由
// `TestDatasourceStore_EnvForeignKeyNameMatchesSchema` 守着——将来若有人
// 显式命名或删除重建该外键，那条用例会先红，改常量即可。
const envIDForeignKey = "datasource_env_id_fkey"

type DatasourceStore struct {
	pool *pgxpool.Pool
	// cipher 负责密码的加解密。**必须非 nil**：没有它就无法把密文还原成
	// 驱动可用的明文，也不敢再往库里写明文（那正是本次要消灭的东西）。
	cipher *secret.Cipher
}

// NewDatasourceStore 构造数据源 store。cipher 必填。
//
// 刻意不做「cipher 为 nil 就退化成明文」的兼容：那种构造函数一旦存在，
// 装配时漏传参数就会静默地把明文写回库里，而所有测试仍然全绿。
func NewDatasourceStore(pool *pgxpool.Pool, cipher *secret.Cipher) *DatasourceStore {
	if cipher == nil {
		panic("store: NewDatasourceStore 需要非 nil 的 secret.Cipher")
	}
	return &DatasourceStore{pool: pool, cipher: cipher}
}

// Create 插入数据源。
//
// 密码写进 password_enc（AES-256-GCM 密文），password 明文列一律写空串——
// 「不再写明文」是硬要求，不能因为某条路径忘了加密就漏出去。
func (s *DatasourceStore) Create(ctx context.Context, ds *model.Datasource) (int64, error) {
	scopes, err := json.Marshal(orEmptyScopes(ds.ApplyScopes))
	if err != nil {
		return 0, fmt.Errorf("marshal apply scopes: %w", err)
	}

	var id int64
	encPassword, err := s.cipher.Seal(ds.Password)
	if err != nil {
		return 0, fmt.Errorf("seal datasource password: %w", err)
	}

	err = s.pool.QueryRow(ctx,
		`INSERT INTO datasource
		   (name, type, host, port, db_name, username, password, password_enc, auth_source, options,
		    apply_enabled, max_apply_days, apply_scopes, description, env_id, open_query, db_whitelist)
		 VALUES ($1, $2, $3, $4, $5, $6, '', $7, $8, $9, $10, $11, $12, $13, $14, $15, $16) RETURNING id`,
		ds.Name, string(ds.Type), ds.Host, ds.Port, ds.Database,
		ds.Username, encPassword, ds.AuthSource, orEmptyOptions(ds.Options),
		ds.ApplyEnabled, orDefaultInt(ds.MaxApplyDays, 7), scopes, ds.Description,
		ds.EnvID, ds.OpenQuery, orEmptyStrings(ds.Databases),
	).Scan(&id)
	if err != nil {
		// 两类冲突都要翻译：重名是用户输入问题；env_id 指向不存在的环境
		// （或被并发删掉）同样要在 handler 层变成 409 + 中文，而不是 500。
		// 外键那一支认**约束名**：这张表若将来多出别的外键，不该再被说成
		// 「环境不存在」。
		if isUniqueViolation(err) {
			return 0, ErrDatasourceNameTaken
		}
		if isForeignKeyViolationOn(err, envIDForeignKey) {
			return 0, ErrEnvNotFound
		}
		return 0, fmt.Errorf("insert datasource: %w", err)
	}
	return id, nil
}

// Update 更新数据源。名称唯一冲突会返回错误。
//
// 两处「缺省表示不改」的字段，语义刻意一致：
//   - 密码为空 → 保留原值。前端编辑时没重填密码，不能把已设置的密码清空。
//     落到 SQL 上是「password_enc 与 password 两列都原样不动」：
//     遗留明文可能还没被回填（BackfillPasswords 尚未跑过），一并清空会丢密码。
//     传了新密码则写密文并**清空明文列**——新值必须只有一份事实。
//   - EnvID 为 nil → 保留原值。**不能**把 nil 写成 NULL：迁移 0025 之后
//     库里的 env_id 靠启动时的回填 UPDATE 维持在未分类，**列上并没有
//     NOT NULL 约束**（那是运行时软约束）。写进 NULL 要么被下次启动的回填
//     悄悄改回未分类、要么（若将来放开可空）留下一条没有环境的数据源。
//     转成 nil 的路径是存在的——客户端不带 env_id 字段发 PUT。
//     想真正清空环境，只能由 DBA 手工操作，不是本接口的语义。
//     等哪天 0025 补了 SET NOT NULL，这里的 COALESCE 会从「防语义漂移」
//     升级成「防约束冲突」，语义不变。
func (s *DatasourceStore) Update(ctx context.Context, ds *model.Datasource) error {
	scopes, err := json.Marshal(orEmptyScopes(ds.ApplyScopes))
	if err != nil {
		return fmt.Errorf("marshal apply scopes: %w", err)
	}

	encPassword, err := s.cipher.Seal(ds.Password)
	if err != nil {
		return fmt.Errorf("seal datasource password: %w", err)
	}

	tag, err := s.pool.Exec(ctx,
		`UPDATE datasource SET
		   name = $1, type = $2, host = $3, port = $4, db_name = $5,
		   username = $6,
		   password = CASE WHEN $7 = '' THEN password ELSE '' END,
		   password_enc = CASE WHEN $7 = '' THEN password_enc ELSE $7 END,
		   apply_enabled = $8, max_apply_days = $9, apply_scopes = $10,
		   description = $11, auth_source = $12, options = $13,
		   env_id = COALESCE($14, env_id),
		   open_query = $15,
		   db_whitelist = $16
		 WHERE id = $17`,
		ds.Name, string(ds.Type), ds.Host, ds.Port, ds.Database,
		ds.Username, encPassword,
		ds.ApplyEnabled, orDefaultInt(ds.MaxApplyDays, 7), scopes, ds.Description,
		ds.AuthSource, orEmptyOptions(ds.Options), ds.EnvID, ds.OpenQuery,
		orEmptyStrings(ds.Databases), ds.ID)
	if err != nil {
		// 与 Create 同口径：重名与「环境不在了」都是用户能改的输入问题。
		// Update 撞外键的路径更真实——编辑弹窗打开后环境被别人删掉，
		// 表单里带回的仍是旧 env_id。
		if isUniqueViolation(err) {
			return ErrDatasourceNameTaken
		}
		if isForeignKeyViolationOn(err, envIDForeignKey) {
			return ErrEnvNotFound
		}
		return fmt.Errorf("update datasource: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// 用哨兵而不是普通 error：handler 的 Update 现在会先 Get 再写，
		// 两者之间被并发删除时必须回 404（与「读不到」区分开），而不是 500。
		//
		// 这条**没有变异哨兵**：并发窗口构造不出稳定的红用例（handler 已先 Get，
		// 单测里走不到「Get 成功、Update 命中 0 行」）。它靠类型与哨兵语义保证。
		return ErrDatasourceNotFound
	}
	return nil
}

// Delete 删除数据源。若存在关联申请或授权，数据库外键会拒绝。
func (s *DatasourceStore) Delete(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM datasource WHERE id = $1`, id)
	if err != nil {
		// 被 grant_record / grant_request 引用时数据库会拒绝删除。
		// 那是业务拒绝（先撤销授权、处理未完成的申请），不是故障。
		if isForeignKeyViolation(err) {
			return ErrDatasourceInUse
		}
		return fmt.Errorf("delete datasource: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("datasource %d not found", id)
	}
	return nil
}

// datasourceSelect 联表带出环境名。
//
// 环境名不做冗余列，靠 JOIN 取：改环境名只需改一处，
// 不必回头批量更新数据源（那样一定会漏掉某些行，且无法验证补全）。
// 代价是每次查数据源多一个 LEFT JOIN，环境表是几十行的配置表，可忽略。
//
// ⚠ 因为加了表别名 d，所有拼接本常量的地方 WHERE / ORDER BY 都必须写 d.xxx——
// 裸列名在这里不再是唯一的，PostgreSQL 会直接报 ambiguous column。
const datasourceSelect = `
	SELECT d.id, d.name, d.type, d.host, d.port, d.db_name, d.username, d.password,
	       d.password_enc,
	       d.auth_source, d.options, d.created_at, d.apply_enabled, d.max_apply_days,
	       d.apply_scopes, d.description, d.env_id, COALESCE(e.name, ''),
	       d.open_query, d.db_whitelist
	FROM datasource d
	LEFT JOIN datasource_env e ON e.id = d.env_id`

// scanDatasource 是**严格**扫描：解密失败直接报错。
// 用于执行路径（Get），调用方要拿真密码去连目标库，绝不能拿到空串。
func (s *DatasourceStore) scanDatasource(row interface {
	Scan(dest ...any) error
}) (*model.Datasource, error) {
	return s.scanDatasourceWith(row, false)
}

// scanDatasourceLenient 是**容忍**扫描：解密失败不报错，而是把该行标记成
// PasswordUndecryptable、密码留空。
//
// 只用于管理与展示路径（List / ListApplyable / GetForEdit）。理由是恢复能力：
// 换错主密钥后若列表与编辑都 500，DBA 无法「在界面上逐个重填密码」，
// 一次误配就等于所有数据源永久不可用，只能手工改库。
func (s *DatasourceStore) scanDatasourceLenient(row interface {
	Scan(dest ...any) error
}) (*model.Datasource, error) {
	return s.scanDatasourceWith(row, true)
}

func (s *DatasourceStore) scanDatasourceWith(row interface {
	Scan(dest ...any) error
}, tolerateUndecryptable bool) (*model.Datasource, error) {
	var (
		d       model.Datasource
		typ     string
		scopes  []byte
		optsRaw []byte
		// plainLegacy 是迁移 0041 之前的明文列，只在回填完成前有值。
		plainLegacy string
		enc         string
	)
	err := row.Scan(&d.ID, &d.Name, &typ, &d.Host, &d.Port, &d.Database,
		&d.Username, &plainLegacy, &enc, &d.AuthSource, &optsRaw,
		&d.CreatedAt, &d.ApplyEnabled, &d.MaxApplyDays, &scopes, &d.Description,
		&d.EnvID, &d.EnvName, &d.OpenQuery, &d.Databases)
	if err != nil {
		return nil, err
	}
	d.Type = model.DatasourceType(typ)

	// HasPassword 按**存储形态**判，不按解密结果判：
	// 解密失败时本函数会直接返回错误，不会走到这里；
	// 而「库里存着东西」与「解出来是空」是两回事（空密码不会被加密）。
	d.HasPassword = enc != "" || plainLegacy != ""

	// 密文优先；只有密文列为空时才回落遗留明文（混合期）。
	if enc != "" {
		plain, err := s.cipher.Open(enc)
		switch {
		case err == nil:
			d.Password = plain
		case tolerateUndecryptable:
			// 管理/展示路径：标记出来，密码留空，让 DBA 能看见并重填。
			// **不要**在这里 log：List 会逐行扫，日志会被刷爆；
			// 启动时打印主密钥 kid 已经足够定位「密钥配错」。
			d.PasswordUndecryptable = true
		default:
			// 执行路径：解不开必须报错，绝不能退化成空密码：
			// 那样表现为「账号或密码错误」，管理员会去改目标库的密码。
			return nil, fmt.Errorf("datasource %d: decrypt password: %w", d.ID, err)
		}
	} else {
		d.Password = plainLegacy
	}

	var parsed []model.ApplyScope
	if len(scopes) > 0 {
		if err := json.Unmarshal(scopes, &parsed); err != nil {
			return nil, fmt.Errorf("unmarshal apply scopes: %w", err)
		}
	}
	d.ApplyScopes = orEmptyScopes(parsed)
	d.Options = parseOptions(optsRaw)
	return &d, nil
}

// parseOptions 解析 options 列的 JSON 对象。
//
// 解析失败不报错而是退回空 map：老数据、手工改坏的列都不该让整个列表页挂掉，
// 缺少高级参数最多是连不上，而不是「数据源管理打不开」。
func parseOptions(raw []byte) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]string{}
	}
	return out
}

// orEmptyStrings 保证传给 TEXT[] 列的是空数组而不是 NULL。
//
// db_whitelist 上有 NOT NULL：pgx 把 nil 切片写成 SQL NULL，会直接撞约束。
// 语义上 nil 与空切片都是「留空 = 自动发现」，所以归一成空数组。
func orEmptyStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// orEmptyOptions 保证传给数据库的是合法 JSON 对象，不是 nil。
// pgx 会把 nil map 写成 SQL NULL，与列上的 NOT NULL 冲突。
func orEmptyOptions(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func (s *DatasourceStore) List(ctx context.Context) ([]model.Datasource, error) {
	rows, err := s.pool.Query(ctx, datasourceSelect+` ORDER BY d.id`)
	if err != nil {
		return nil, fmt.Errorf("query datasources: %w", err)
	}
	defer rows.Close()

	out := []model.Datasource{}
	for rows.Next() {
		// 容忍单行解不开：列表页必须能打开，DBA 才能看见哪一条要重填密码。
		d, err := s.scanDatasourceLenient(rows)
		if err != nil {
			return nil, fmt.Errorf("scan datasource: %w", err)
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// ListApplyable 返回对开发者开放申请的数据源，供申请页使用。
func (s *DatasourceStore) ListApplyable(ctx context.Context) ([]model.Datasource, error) {
	rows, err := s.pool.Query(ctx,
		datasourceSelect+` WHERE d.apply_enabled = true ORDER BY d.id`)
	if err != nil {
		return nil, fmt.Errorf("query applyable datasources: %w", err)
	}
	defer rows.Close()

	out := []model.Datasource{}
	for rows.Next() {
		// 申请页对**所有登录用户**开放，绝不能因一行坏密文整体 500
		// ——那会让全体开发者连申请页都打不开。
		d, err := s.scanDatasourceLenient(rows)
		if err != nil {
			return nil, fmt.Errorf("scan datasource: %w", err)
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// OpenDatasourceIDs 返回开启了「免申请查询」的数据源 ID（迁移 0040）。
//
// 供 Casbin 策略重建使用：每条这样的数据源会为 developer 角色生成一条
// 整源策略（ds:<id>:*:*），效果与「该用户拿到整源授权」等价。
//
// 查不到就是空切片，不是错误：没有任何数据源开开关是正常状态。
// 查询本身失败必须报错——策略重建把故障当成「没有开放的数据源」，
// 方向上是 fail-closed（开发者退回需要申请），但那会让 DBA 以为
// 「开关没生效」而去查配置，实际是平台库连不上。
func (s *DatasourceStore) OpenDatasourceIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM datasource WHERE open_query = true ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query open datasources: %w", err)
	}
	defer rows.Close()

	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan open datasource: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Get 读取单个数据源，**解密失败会报错**（执行路径专用：查询 / 工单 /
// 测试连接 / MCP 都要拿真密码去连库）。
//
// 管理路径（详情弹窗、Update 前置读）必须用 GetForEdit——否则换错主密钥后
// DBA 打不开编辑弹窗，也就无法按文档「在界面上重填密码」自救。
func (s *DatasourceStore) Get(ctx context.Context, id int64) (*model.Datasource, error) {
	row := s.pool.QueryRow(ctx, datasourceSelect+` WHERE d.id = $1`, id)
	d, err := s.scanDatasource(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("datasource %d: %w", id, ErrDatasourceNotFound)
		}
		return nil, fmt.Errorf("query datasource: %w", err)
	}
	return d, nil
}

// GetForEdit 读取单个数据源用于**管理与编辑**，解密失败不报错，
// 而是标记 PasswordUndecryptable 并把密码留空。
//
// 「查不到」仍然是错误（哨兵 ErrDatasourceNotFound），与 Get 同语义——
// 容忍的只有「密文解不开」，不是「读不出来」。
func (s *DatasourceStore) GetForEdit(ctx context.Context, id int64) (*model.Datasource, error) {
	row := s.pool.QueryRow(ctx, datasourceSelect+` WHERE d.id = $1`, id)
	d, err := s.scanDatasourceLenient(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("datasource %d: %w", id, ErrDatasourceNotFound)
		}
		return nil, fmt.Errorf("query datasource: %w", err)
	}
	return d, nil
}

// BackfillPasswords 把遗留明文密码加密写入 password_enc 并清空明文列。
//
// 迁移 0041 只新增 password_enc 列、不动 password 列（迁移只增不改），
// 因此升级后库里会同时存在「明文列有值、密文列为空」的老行。
// 本方法在启动时（迁移之后、路由就绪之前）跑一次，把它们收敛成单一事实。
//
// 幂等与可重跑：
//   - 只处理 password <> '' 且 password_enc = '' 的行，已迁移的行天然被跳过；
//   - UPDATE 的 WHERE 带上「明文列仍等于读到的值」的条件，
//     中途崩溃后重跑不会把已被别人改过密码的行覆盖掉；
//   - 逐行提交，不开大事务：数据源数量是几十条的量级，
//     而一个跨多行的事务在中断时会留下一半锁。
//
// ⚠ 关于变异哨兵：SELECT 的 `password_enc = ''` 与 UPDATE 的
// `password_enc = ''` 是**互为冗余的两道守卫**，去掉任意一道行为不变
// （另一道仍会拦住），因此**没有单点变异哨兵**——实测去掉 SELECT 那道后
// 第二次回填仍返回 0 行（UPDATE 守卫挡住）。这是刻意的纵深防御：
// 单独去掉任一道都不该造成「已迁移的密文被明文重新覆盖」。
// UPDATE 里 `password = $3` 那一道同理（并发改密码保护），构造不出稳定红用例。
//
// 返回处理成功的行数。**任何失败都必须让启动失败**：留着明文继续跑，
// 等于这次加密白做，而且没有人会记得去补。
func (s *DatasourceStore) BackfillPasswords(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, password FROM datasource
		  WHERE password <> '' AND password_enc = ''
		  ORDER BY id`)
	if err != nil {
		return 0, fmt.Errorf("query legacy plaintext passwords: %w", err)
	}
	type pending struct {
		id    int64
		plain string
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.plain); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan legacy password: %w", err)
		}
		todo = append(todo, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate legacy passwords: %w", err)
	}
	rows.Close()

	n := 0
	for _, p := range todo {
		enc, err := s.cipher.Seal(p.plain)
		if err != nil {
			return n, fmt.Errorf("seal datasource %d password: %w", p.id, err)
		}
		tag, err := s.pool.Exec(ctx,
			`UPDATE datasource
			    SET password_enc = $1, password = ''
			  WHERE id = $2 AND password = $3 AND password_enc = ''`,
			enc, p.id, p.plain)
		if err != nil {
			return n, fmt.Errorf("backfill datasource %d password: %w", p.id, err)
		}
		if tag.RowsAffected() == 1 {
			n++
		}
	}
	return n, nil
}

// CountUndecryptable 统计「库里存着密文、但当前主密钥解不开」的数据源条数。
//
// 启动时调用一次并打告警：lenient 路径刻意不逐行 log（列表会把日志刷爆），
// 执行路径又只在那台数据源真的被用到时才 500——没有这条启动告警，
// 「换错了主密钥」要等到有人去查那台库才会被发现。
//
// 只返回条数，**不回显任何密文、密钥或指纹**。查询本身失败必须报错，
// 不能当成「0 条解不开」——那会让告警静默消失。
func (s *DatasourceStore) CountUndecryptable(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT password_enc FROM datasource WHERE password_enc <> ''`)
	if err != nil {
		return 0, fmt.Errorf("query encrypted passwords: %w", err)
	}
	defer rows.Close()

	n := 0
	for rows.Next() {
		var enc string
		if err := rows.Scan(&enc); err != nil {
			return 0, fmt.Errorf("scan encrypted password: %w", err)
		}
		if _, err := s.cipher.Open(enc); err != nil {
			n++
		}
	}
	return n, rows.Err()
}

func orEmptyScopes(s []model.ApplyScope) []model.ApplyScope {
	if s == nil {
		return []model.ApplyScope{}
	}
	return s
}

func orDefaultInt(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
