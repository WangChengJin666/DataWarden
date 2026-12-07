package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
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

type DatasourceStore struct {
	pool *pgxpool.Pool
}

func NewDatasourceStore(pool *pgxpool.Pool) *DatasourceStore {
	return &DatasourceStore{pool: pool}
}

// Create 插入数据源。
// 密码按明文写入，本层不做任何加解密。
func (s *DatasourceStore) Create(ctx context.Context, ds *model.Datasource) (int64, error) {
	scopes, err := json.Marshal(orEmptyScopes(ds.ApplyScopes))
	if err != nil {
		return 0, fmt.Errorf("marshal apply scopes: %w", err)
	}

	var id int64
	err = s.pool.QueryRow(ctx,
		`INSERT INTO datasource
		   (name, type, host, port, db_name, username, password, auth_source, options,
		    apply_enabled, max_apply_days, apply_scopes, description, env_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) RETURNING id`,
		ds.Name, string(ds.Type), ds.Host, ds.Port, ds.Database,
		ds.Username, ds.Password, ds.AuthSource, orEmptyOptions(ds.Options),
		ds.ApplyEnabled, orDefaultInt(ds.MaxApplyDays, 7), scopes, ds.Description,
		ds.EnvID,
	).Scan(&id)
	if err != nil {
		// 两类冲突都要翻译：重名是用户输入问题；env_id 指向不存在的环境
		// （或被并发删掉）同样要在 handler 层变成 409 + 中文，而不是 500。
		if isUniqueViolation(err) {
			return 0, ErrDatasourceNameTaken
		}
		if isForeignKeyViolation(err) {
			return 0, ErrEnvNotFound
		}
		return 0, fmt.Errorf("insert datasource: %w", err)
	}
	return id, nil
}

// Update 更新数据源。名称唯一冲突会返回错误。
//
// 密码为空时表示「不修改密码」——即前端编辑时没重填密码，
// 就保留数据库里原有的值，避免把已设置的密码意外清空。
func (s *DatasourceStore) Update(ctx context.Context, ds *model.Datasource) error {
	scopes, err := json.Marshal(orEmptyScopes(ds.ApplyScopes))
	if err != nil {
		return fmt.Errorf("marshal apply scopes: %w", err)
	}

	tag, err := s.pool.Exec(ctx,
		`UPDATE datasource SET
		   name = $1, type = $2, host = $3, port = $4, db_name = $5,
		   username = $6,
		   password = CASE WHEN $7 = '' THEN password ELSE $7 END,
		   apply_enabled = $8, max_apply_days = $9, apply_scopes = $10,
		   description = $11, auth_source = $12, options = $13,
		   env_id = $14
		 WHERE id = $15`,
		ds.Name, string(ds.Type), ds.Host, ds.Port, ds.Database,
		ds.Username, ds.Password,
		ds.ApplyEnabled, orDefaultInt(ds.MaxApplyDays, 7), scopes, ds.Description,
		ds.AuthSource, orEmptyOptions(ds.Options), ds.EnvID, ds.ID)
	if err != nil {
		// 与 Create 同口径：重名与「环境不在了」都是用户能改的输入问题。
		// Update 撞外键的路径更真实——编辑弹窗打开后环境被别人删掉，
		// 表单里带回的仍是旧 env_id。
		if isUniqueViolation(err) {
			return ErrDatasourceNameTaken
		}
		if isForeignKeyViolation(err) {
			return ErrEnvNotFound
		}
		return fmt.Errorf("update datasource: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("datasource %d not found", ds.ID)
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
	       d.auth_source, d.options, d.created_at, d.apply_enabled, d.max_apply_days,
	       d.apply_scopes, d.description, d.env_id, COALESCE(e.name, '')
	FROM datasource d
	LEFT JOIN datasource_env e ON e.id = d.env_id`

func scanDatasource(row interface {
	Scan(dest ...any) error
}) (*model.Datasource, error) {
	var (
		d       model.Datasource
		typ     string
		scopes  []byte
		optsRaw []byte
	)
	err := row.Scan(&d.ID, &d.Name, &typ, &d.Host, &d.Port, &d.Database,
		&d.Username, &d.Password, &d.AuthSource, &optsRaw,
		&d.CreatedAt, &d.ApplyEnabled, &d.MaxApplyDays, &scopes, &d.Description,
		&d.EnvID, &d.EnvName)
	if err != nil {
		return nil, err
	}
	d.Type = model.DatasourceType(typ)
	d.HasPassword = d.Password != ""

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
		d, err := scanDatasource(rows)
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
		d, err := scanDatasource(rows)
		if err != nil {
			return nil, fmt.Errorf("scan datasource: %w", err)
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *DatasourceStore) Get(ctx context.Context, id int64) (*model.Datasource, error) {
	row := s.pool.QueryRow(ctx, datasourceSelect+` WHERE d.id = $1`, id)
	d, err := scanDatasource(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("datasource %d: %w", id, ErrDatasourceNotFound)
		}
		return nil, fmt.Errorf("query datasource: %w", err)
	}
	return d, nil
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
