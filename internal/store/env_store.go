package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

// 环境表的哨兵错误。handler 靠它们映射状态码，不解析错误文本。
//
// ErrEnvNameTaken 必须映射到 409 而不是 500：名字上的 UNIQUE 冲突是用户的输入问题，
// 报成 500 会让运维去查数据库日志。这与 GroupStore 的 ErrGroupNameTaken 同一口径。
var (
	// ErrEnvNotFound 表示环境不存在。
	ErrEnvNotFound = errors.New("datasource env not found")
	// ErrEnvNameTaken 表示环境名已被占用。
	ErrEnvNameTaken = errors.New("datasource env name already taken")
	// ErrEnvInUse 表示该环境仍被数据源引用，不能删除。
	ErrEnvInUse = errors.New("datasource env is still referenced")
	// ErrEnvBuiltin 表示内置环境（未分类）不可改名、不可删除。
	ErrEnvBuiltin = errors.New("builtin datasource env cannot be renamed or deleted")
)

// EnvStore 是数据源环境标签的持久化层。
//
// 环境只是一个标签，不参与权限判定，也不进 Casbin。
type EnvStore struct {
	pool *pgxpool.Pool
}

func NewEnvStore(pool *pgxpool.Pool) *EnvStore {
	return &EnvStore{pool: pool}
}

// List 返回全部环境，按 sort, id 排序，附带各自的数据源数量。
//
// 计数用 LEFT JOIN + GROUP BY 一次算完：环境数量会随团队习惯增长，
// N+1 在本地看不出问题，上了生产就是列表页转圈（与 GroupStore.List 同一取舍）。
func (s *EnvStore) List(ctx context.Context) ([]model.DatasourceEnv, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT e.id, e.name, e.sort, e.builtin, e.created_at, count(d.id) AS ds_count
		   FROM datasource_env e
		   LEFT JOIN datasource d ON d.env_id = e.id
		  GROUP BY e.id
		  ORDER BY e.sort, e.id`)
	if err != nil {
		return nil, fmt.Errorf("query datasource envs: %w", err)
	}
	defer rows.Close()

	out := []model.DatasourceEnv{}
	for rows.Next() {
		var e model.DatasourceEnv
		if err := rows.Scan(&e.ID, &e.Name, &e.Sort, &e.Builtin, &e.CreatedAt, &e.DatasourceCount); err != nil {
			return nil, fmt.Errorf("scan datasource env: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Get 返回单个环境（不带计数）。
func (s *EnvStore) Get(ctx context.Context, id int64) (*model.DatasourceEnv, error) {
	var e model.DatasourceEnv
	err := s.pool.QueryRow(ctx,
		`SELECT id, name, sort, builtin, created_at FROM datasource_env WHERE id = $1`, id,
	).Scan(&e.ID, &e.Name, &e.Sort, &e.Builtin, &e.CreatedAt)
	if err != nil {
		if isNoRows(err) {
			return nil, ErrEnvNotFound
		}
		return nil, fmt.Errorf("query datasource env: %w", err)
	}
	return &e, nil
}

// Create 新建环境。重名返回 ErrEnvNameTaken。
//
// 靠唯一索引判重而不是先 SELECT 再 INSERT：两步之间有人插入同样的名字时，
// 先查后插会让第二个请求以为成功，最后在 INSERT 处抛出一个原始数据库错误。
func (s *EnvStore) Create(ctx context.Context, e *model.DatasourceEnv) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO datasource_env (name, sort) VALUES ($1, $2) RETURNING id`,
		e.Name, e.Sort,
	).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, ErrEnvNameTaken
		}
		return 0, fmt.Errorf("insert datasource env: %w", err)
	}
	return id, nil
}

// Update 改名与改排序。内置行拒绝改名（ErrEnvBuiltin），但允许改排序——
// 它只是显示序号，把「未分类」挪到最后是合理需求。
func (s *EnvStore) Update(ctx context.Context, id int64, name string, sort int) error {
	cur, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if cur.Builtin && cur.Name != name {
		return ErrEnvBuiltin
	}

	tag, err := s.pool.Exec(ctx,
		`UPDATE datasource_env SET name = $1, sort = $2 WHERE id = $3`, name, sort, id)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrEnvNameTaken
		}
		return fmt.Errorf("update datasource env: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrEnvNotFound
	}
	return nil
}

// Delete 删除环境。
//
// 两条拒绝：内置行（对存量数据的兜底承诺），以及仍被数据源引用的行。
// 后者不能靠外键 ON DELETE SET NULL 兜底：置空之后，迁移里那条
// 「env_id IS NULL 就回填未分类」的 UPDATE 会在下次重启时把它们塞回未分类，
// 用户看到的是「我删了环境，数据源自己跑到未分类去了」——比直接拒绝糟得多。
func (s *EnvStore) Delete(ctx context.Context, id int64) error {
	cur, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if cur.Builtin {
		return ErrEnvBuiltin
	}

	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM datasource WHERE env_id = $1`, id).Scan(&n); err != nil {
		return fmt.Errorf("count datasources by env: %w", err)
	}
	if n > 0 {
		return ErrEnvInUse
	}

	tag, err := s.pool.Exec(ctx, `DELETE FROM datasource_env WHERE id = $1`, id)
	if err != nil {
		// 计数之后、DELETE 之前有人新建了指向本环境的数据源，或者有人把
		// 某条数据源改回本环境：上面的 count 是 0，外键却会拦住这次删除。
		//
		// 不翻译的话，用户看到的是一条 500 加原始的
		// `violates foreign key constraint "datasource_env_id_fkey"`——
		// 而真相是「还有东西在引用这个环境」，与上面 ErrEnvInUse 完全同一件事，
		// 处置也是同一个（先把引用它的东西改走）。让同一种业务事实只有一种出口。
		//
		// 注意上面那个 count **只统计 datasource**，而引用 datasource_env 的
		// 还有 change_ticket_promotion.from_env_id / to_env_id（迁移 0025）：
		// 只要存在一条流转记录指着本环境，count 就是 0、DELETE 却撞外键。
		// 所以这条分支**不需要并发就能命中**，handler 那句「还有数据源在用」
		// 也就可能名不副实——env_handler.go 的 writeEnvStoreError 已把文案改成
		// 「还有数据源或流转记录在用这个环境，请先把它们改到别的环境」，不点名是哪一种。
		// 这里刻意不按约束名分流成两条文案：无论谁在引用，用户要做的事都是
		// 「找出引用方并改走」，而平台目前也没有提供按环境反查流转记录的界面。
		if isForeignKeyViolation(err) {
			return ErrEnvInUse
		}
		return fmt.Errorf("delete datasource env: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrEnvNotFound
	}
	return nil
}

// isNoRows 判断是否为「查不到行」。
//
// 抽出来是为了让「查不到」与「真出错」在每个 store 方法里都分得干净：
// 直接写 errors.Is(err, pgx.ErrNoRows) 不算错，但漏写一处就变成
// 「环境不存在」返回 500。
func isNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}
