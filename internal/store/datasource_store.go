package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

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
		    apply_enabled, max_apply_days, apply_scopes, description, env_id, group_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15) RETURNING id`,
		ds.Name, string(ds.Type), ds.Host, ds.Port, ds.Database,
		ds.Username, ds.Password, ds.AuthSource, orEmptyOptions(ds.Options),
		ds.ApplyEnabled, orDefaultInt(ds.MaxApplyDays, 7), scopes, ds.Description,
		ds.EnvID, ds.GroupID,
	).Scan(&id)
	if err != nil {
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
		   env_id = $14, group_id = $15
		 WHERE id = $16`,
		ds.Name, string(ds.Type), ds.Host, ds.Port, ds.Database,
		ds.Username, ds.Password,
		ds.ApplyEnabled, orDefaultInt(ds.MaxApplyDays, 7), scopes, ds.Description,
		ds.AuthSource, orEmptyOptions(ds.Options), ds.EnvID, ds.GroupID, ds.ID)
	if err != nil {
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
		return fmt.Errorf("delete datasource: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("datasource %d not found", id)
	}
	return nil
}

// datasourceSelect 联表带出环境名与实例组名。
//
// 环境名与组名不做冗余列，靠 JOIN 取：改环境名 / 组名只需改一处，
// 不必回头批量更新数据源（那样一定会漏掉某些行，且无法验证补全）。
// 代价是每次查数据源多两个 LEFT JOIN，两张表都是几十行的配置表，可忽略。
//
// ⚠ 因为加了表别名 d，所有拼接本常量的地方 WHERE / ORDER BY 都必须写 d.xxx——
// 裸列名在这里不再是唯一的，PostgreSQL 会直接报 ambiguous column。
const datasourceSelect = `
	SELECT d.id, d.name, d.type, d.host, d.port, d.db_name, d.username, d.password,
	       d.auth_source, d.options, d.created_at, d.apply_enabled, d.max_apply_days,
	       d.apply_scopes, d.description, d.env_id, COALESCE(e.name, ''), d.group_id, COALESCE(g.name, '')
	FROM datasource d
	LEFT JOIN datasource_env e ON e.id = d.env_id
	LEFT JOIN ds_group g ON g.id = d.group_id`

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
		&d.EnvID, &d.EnvName, &d.GroupID, &d.GroupName)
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
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("datasource %d not found", id)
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

// CheckGroupType 校验「把一条 typ 类型的数据源放进 groupID 这个实例组」是否成立。
//
// 为什么在 store 而不是 handler：它是一条「同一组内 type 必须一致」的领域约束，
// 将来 MCP 或脚本入口写数据源时也必须成立。handler 只是第一个调用者。
//
// selfID 非 0 时排除自己（更新已有数据源的场景）：否则改一个已在组内的数据源的
// 描述，会被自己这条记录判成类型冲突。
//
// groupID 为 nil 表示不参与配对，直接通过。
func (s *DatasourceStore) CheckGroupType(ctx context.Context, groupID *int64, typ model.DatasourceType, selfID int64) error {
	if groupID == nil {
		return nil
	}
	var conflict string
	err := s.pool.QueryRow(ctx,
		`SELECT type FROM datasource
		  WHERE group_id = $1 AND type <> $2 AND id <> $3
		  LIMIT 1`, *groupID, string(typ), selfID).Scan(&conflict)
	if err != nil {
		if isNoRows(err) {
			return nil
		}
		return fmt.Errorf("check ds group type: %w", err)
	}
	return fmt.Errorf("%w: 组内已有 %s 类型的数据源", ErrDSGroupType, conflict)
}
