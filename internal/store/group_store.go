package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opensourceprj/datawarden/internal/model"
)

var (
	// ErrGroupNotFound 表示组不存在。
	ErrGroupNotFound = errors.New("group not found")
	// ErrGroupNameTaken 表示组名已被占用。
	ErrGroupNameTaken = errors.New("group name already taken")
)

// uniqueViolation 是 PostgreSQL 唯一约束冲突的 SQLSTATE。
const uniqueViolation = "23505"

// foreignKeyViolation 是 PostgreSQL 外键约束冲突的 SQLSTATE。
//
// 用它而不用 pgErr.ConstraintName：约束名是迁移脚本里的字面量，改名、重建表都会变，
// 而错误码是标准。判定「被别的表引用着」只需要知道它是外键冲突。
const foreignKeyViolation = "23503"

// GroupStore 是用户组的持久化层。
//
// 组只做归类，不参与任何权限判定，所以这里没有任何和 authz 的交互。
type GroupStore struct {
	pool *pgxpool.Pool
}

func NewGroupStore(pool *pgxpool.Pool) *GroupStore {
	return &GroupStore{pool: pool}
}

// List 返回全部组，附带成员数。
//
// MemberCount 用 LEFT JOIN 一次算完，不给每组发一次 count 查询：
// 组数量会随部门增长，N+1 在本地看不出问题，上了生产就是列表页转圈。
// 统计口径排除 deleted：已删除账号不该让「组里有几个人」这个数字虚高。
func (s *GroupStore) List(ctx context.Context) ([]model.UserGroup, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT g.id, g.name, g.description, g.created_at,
		        count(u.id) FILTER (WHERE u.status <> $1) AS member_count
		   FROM user_group g
		   LEFT JOIN app_user u ON u.group_id = g.id
		  GROUP BY g.id
		  ORDER BY g.name`,
		string(model.StatusDeleted))
	if err != nil {
		return nil, fmt.Errorf("query groups: %w", err)
	}
	defer rows.Close()

	out := []model.UserGroup{}
	for rows.Next() {
		var g model.UserGroup
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.CreatedAt, &g.MemberCount); err != nil {
			return nil, fmt.Errorf("scan group: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Create 新建组。组名重复返回 ErrGroupNameTaken。
//
// 靠唯一索引判重而不是先 SELECT 再 INSERT：两步之间有人插入同样的名字时，
// 先查后插会让第二个请求以为成功，最后在 INSERT 处抛出一个原始数据库错误。
func (s *GroupStore) Create(ctx context.Context, g *model.UserGroup) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO user_group (name, description) VALUES ($1, $2) RETURNING id`,
		g.Name, g.Description,
	).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, ErrGroupNameTaken
		}
		return 0, fmt.Errorf("insert group: %w", err)
	}
	return id, nil
}

// Update 改名与改描述。组不存在返回 ErrGroupNotFound。
func (s *GroupStore) Update(ctx context.Context, id int64, name, description string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE user_group SET name = $1, description = $2 WHERE id = $3`,
		name, description, id)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrGroupNameTaken
		}
		return fmt.Errorf("update group: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrGroupNotFound
	}
	return nil
}

// Delete 删除组。组员不会被删，只会被置为未分组（靠外键 ON DELETE SET NULL）。
//
// 应用层不写 UPDATE app_user SET group_id = NULL：外键已经是这个行为，
// 再写一遍会出现两个事实来源；将来有人改了外键语义而忘了改这里，
// 就会出现「组删了、人也删了」这种最坏情况。
func (s *GroupStore) Delete(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM user_group WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete group: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrGroupNotFound
	}
	return nil
}

// isUniqueViolation 判断错误是否为唯一约束冲突。
//
// 用 SQLSTATE 而不是匹配错误文本：文本随 PG 版本与 locale 变化，
// 而 23505 是标准错误码，稳定。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == uniqueViolation
	}
	return false
}

// isForeignKeyViolation 判断错误是否为外键约束冲突（23503）。
//
// 用在「乐观删除」的地方：先 count 再 DELETE 之间存在竞态窗口，
// 计数为 0 不代表删除时仍然为 0。此时数据库替我们守住了数据完整性，
// 但裸的 23503 会让调用方回 500 并把约束名吐给用户——它其实是
// 「还有东西在引用它」这件业务事实，该翻译成哨兵错误。
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == foreignKeyViolation
	}
	return false
}

// isForeignKeyViolationOn 判断错误是否为**指定外键约束**的冲突（23503）。
//
// 与 isForeignKeyViolation 的区别：那张表上有多个外键时，只看 SQLSTATE
// 分不清是哪一个撞了，翻译出来的哨兵就可能指向错误的业务事实
// ——用户会照着错的方向去处置（「请重新选择一个环境」，而真相是别的引用）。
//
// 为什么要按约束名：约束名在库内唯一且稳定（改名需要显式 ALTER），
// 比 SQLSTATE 精确、比 TableName 可靠（分区表、视图改写时后者可能不是直觉的那张表）。
// 注意它**不是**建表时写死的常量：迁移里大多用未命名的 `REFERENCES`，
// 名字由 PG 按 `<表>_<列>_fkey` 默认生成，所以传进来的字符串必须与真实库一致；
// 本仓用 `TestDatasourceStore_EnvForeignKeyNameMatchesSchema` 这类用例把它钉住。
//
// 名字对不上时返回 false，让调用方走通用分支（500 + 日志），
// 宁可报「内部错误」也不要报一个**确定的错答案**。
func isForeignKeyViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == foreignKeyViolation && pgErr.ConstraintName == constraint
	}
	return false
}
