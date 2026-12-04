package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// 实例组表的哨兵错误。全部由 handler 映射到 404 / 409，不解析错误文本。
var (
	// ErrDSGroupNotFound 表示实例组不存在。
	ErrDSGroupNotFound = errors.New("ds group not found")
	// ErrDSGroupNameTaken 表示组名已被占用。
	ErrDSGroupNameTaken = errors.New("ds group name already taken")
	// ErrDSGroupInUse 表示该组仍被数据源引用，不能删除。
	ErrDSGroupInUse = errors.New("ds group is still referenced")
	// ErrDSGroupType 表示要加入的数据源类型与组内已有数据源不一致。
	ErrDSGroupType = errors.New("datasource type conflicts with existing members of the group")
)

// DSGroupStore 是实例组的持久化层。
//
// 组只用于「找出同一个应用库的其他环境」，不承载任何权限：
// 组里的人能查什么，仍由各自数据源上的授权决定。
type DSGroupStore struct {
	pool *pgxpool.Pool
}

func NewDSGroupStore(pool *pgxpool.Pool) *DSGroupStore {
	return &DSGroupStore{pool: pool}
}

// List 返回全部实例组，附带数据源数量与组内类型。
//
// 类型用 array_agg(...) FILTER (WHERE d.id IS NOT NULL) 取：
// 空组必须得到空数组而不是 [NULL]，否则前端渲染出「组内类型：」后面一片空白，
// 看起来像接口坏了。同样不给每组发一次查询（N+1）。
func (s *DSGroupStore) List(ctx context.Context) ([]model.DSGroup, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT g.id, g.name, g.description, g.created_at,
		        count(d.id) AS ds_count,
		        array_agg(DISTINCT d.type) FILTER (WHERE d.id IS NOT NULL) AS types
		   FROM ds_group g
		   LEFT JOIN datasource d ON d.group_id = g.id
		  GROUP BY g.id
		  ORDER BY g.name`)
	if err != nil {
		return nil, fmt.Errorf("query ds groups: %w", err)
	}
	defer rows.Close()

	out := []model.DSGroup{}
	for rows.Next() {
		var (
			g     model.DSGroup
			types []string
		)
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.CreatedAt, &g.DatasourceCount, &types); err != nil {
			return nil, fmt.Errorf("scan ds group: %w", err)
		}
		g.Types = make([]model.DatasourceType, 0, len(types))
		for _, t := range types {
			g.Types = append(g.Types, model.DatasourceType(t))
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Get 返回单个实例组（不带计数与类型）。
func (s *DSGroupStore) Get(ctx context.Context, id int64) (*model.DSGroup, error) {
	var g model.DSGroup
	err := s.pool.QueryRow(ctx,
		`SELECT id, name, description, created_at FROM ds_group WHERE id = $1`, id,
	).Scan(&g.ID, &g.Name, &g.Description, &g.CreatedAt)
	if err != nil {
		if isNoRows(err) {
			return nil, ErrDSGroupNotFound
		}
		return nil, fmt.Errorf("query ds group: %w", err)
	}
	return &g, nil
}

// Create 新建实例组。重名返回 ErrDSGroupNameTaken。
func (s *DSGroupStore) Create(ctx context.Context, g *model.DSGroup) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO ds_group (name, description) VALUES ($1, $2) RETURNING id`,
		g.Name, g.Description,
	).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, ErrDSGroupNameTaken
		}
		return 0, fmt.Errorf("insert ds group: %w", err)
	}
	return id, nil
}

// Update 改名与改描述。组不存在返回 ErrDSGroupNotFound。
//
// 改名会同时影响组内所有数据源的 group_name（它是 JOIN 出来的，不是冗余列），
// 所以不需要批量更新数据源。
func (s *DSGroupStore) Update(ctx context.Context, id int64, name, description string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE ds_group SET name = $1, description = $2 WHERE id = $3`, name, description, id)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrDSGroupNameTaken
		}
		return fmt.Errorf("update ds group: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDSGroupNotFound
	}
	return nil
}

// Delete 删除实例组。仍被数据源引用时返回 ErrDSGroupInUse。
//
// 不靠外键 ON DELETE SET NULL 兜底：组被置空后那几个数据源会悄悄退出
// 跨环境配对，流转弹窗里少一个候选，而没有人会收到任何提示。
func (s *DSGroupStore) Delete(ctx context.Context, id int64) error {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM datasource WHERE group_id = $1`, id).Scan(&n); err != nil {
		return fmt.Errorf("count datasources by group: %w", err)
	}
	if n > 0 {
		return ErrDSGroupInUse
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM ds_group WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete ds group: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDSGroupNotFound
	}
	return nil
}
