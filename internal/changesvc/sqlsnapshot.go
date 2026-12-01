package changesvc

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/redisq"
)

// 自动回滚（SQL）：执行前把「将被改动的行」整行取出来，执行成功后按主键还原。
//
// 这是「不靠行镜像」又能自动回滚的唯一稳妥方式：UPDATE / DELETE 的原值只有
// 目标库里才有，平台不可能从语句本身推出来。所以流程是
//
//	解析语句 → 确定影响的行范围（WHERE）→ 执行前取这些行的原值（快照）
//	        → 按主键生成「恢复原值」的语句
//
// 取不到原值时（表没有主键 / 唯一索引、命中行数超过上限、解析不了的特殊形态）
// 如实降级为「无法生成回滚」（调用方据此拒绝提交），而不是生成一段看着像能用的猜测。

// DefaultMaxSnapshotRows 是自动回滚可覆盖的行数上限的默认值（Service.MaxSnapshotRows 为 0 时使用）。
//
// 上限由 CHANGE_SNAPSHOT_MAX_ROWS 配置：它直接决定快照落库的大小
// （每行整行原值存 JSONB）与回滚耗时（回滚语句逐行一条、在一个事务里分批发送）。
// 超过上限的批量改动在提交时被拒绝，而不是执行了却撤不回来。
const DefaultMaxSnapshotRows = 50000

// snapshotMaxRows 返回本次使用的可回滚行数上限。
func (s *Service) snapshotMaxRows() int {
	if s != nil && s.MaxSnapshotRows > 0 {
		return s.MaxSnapshotRows
	}
	return DefaultMaxSnapshotRows
}

// Snapshot 是一条变更的执行前快照，按数据源类型只填其中一部分。落库为 JSONB。
type Snapshot struct {
	// Redis 是 Redis 的前置 key 状态（Type=redis 时使用）。
	Redis []redisq.RedisSnapshot `json:"redis,omitempty"`
	// Mongo 是 MongoDB 的前置文档状态（Type=mongodb 时使用）。
	Mongo *adapter.MongoChangeSnapshot `json:"mongo,omitempty"`
	// StoredMeta 是 Meta 的可序列化副本：回滚时（另一条请求）要靠表名、主键、
	// 列名重新拼语句，而 Meta 本身不能进 JSON。
	StoredMeta *StoredTableMeta `json:"meta,omitempty"`
	// Locator 是回滚时定位一行的方式（见 locator）。
	// 有主键 / 唯一索引时是 key；没有时退化成「整行全部列值」。
	Locator string `json:"locator,omitempty"`
	// Kind 标明这条快照属于哪类数据源：sql / redis / mongodb。
	// 单独一个字段而不是靠上面哪个非空来判断——空快照（命中零行）也是有效结果，
	// 读的一方不该为此走「都为空 = 没有快照」的分支。
	Kind string `json:"kind"`

	// Meta 是表结构（列与主键），回滚生成要用。
	//
	// 不参与 JSON 序列化：adapter.TableMeta 里带着 Quote / Placeholder
	// 两个函数字段，json.Marshal 会直接报 "unsupported type: func(string) string"，
	// 结果是整条快照都落不了库。落库需要的那部分（表名、主键、列）见 storedMeta。
	Meta *adapter.TableMeta `json:"-"`
	// Rows 是原值行快照（update / delete）。列名 → SQL 字面量。
	Rows []RowSnapshot `json:"rows,omitempty"`
	// Truncated 表示命中行数超过上限，**无法自动回滚**。
	Truncated bool `json:"truncated,omitempty"`
	// Warning 是降级原因：非空表示「没有自动回滚」，内容为给用户看的说明。
	Warning string `json:"warning,omitempty"`
	// InsertedKeys 是 INSERT 执行后读回的主键值（回滚据此删行）。
	InsertedKeys []string `json:"inserted_keys,omitempty"`
	// SeqFrom 是执行前记下的自增起点（INSERT 的回滚要删 [SeqFrom, SeqTo]）。
	//
	// 用区间而不是逐个 id：INSERT ... SELECT 事先不知道插几行，
	// 而「执行前表计数器 → 执行后 LAST_INSERT_ID」这个区间对两种形态都成立。
	SeqFrom int64 `json:"seq_from,omitempty"`
	SeqTo   int64 `json:"seq_to,omitempty"`

	// Tables 是多表语句（JOIN 更新 / 多表删除）里**每张被改表**各自的快照，
	// 顺序与 plan.Modified 一致；多表删除的回滚按**逆序**重插（见 buildJoinedRollback）。
	// 只在多表语句里填；单表语句用上面的 StoredMeta / Locator / Rows。
	Tables []TableSnapshot `json:"tables,omitempty"`
}

// TableSnapshot 是多表语句里一张被改表的快照：表结构 + 行原值 + 定位方式。
type TableSnapshot struct {
	StoredMeta *StoredTableMeta `json:"meta,omitempty"`
	Locator    string           `json:"locator,omitempty"`
	Rows       []RowSnapshot    `json:"rows,omitempty"`
	// Name 是给人看的表名（提示用）。
	Name string `json:"name"`
	// SetColumns 是这张表在语句里被改的列：没主键时回滚定位行要排除它们
	// （用被改的列去找原值永远找不到，见 rowPredicate）。
	SetColumns []string `json:"set_columns,omitempty"`

	Meta *adapter.TableMeta `json:"-"`
}

// MetaFor 返回可用于生成回滚的表元数据（与 Snapshot.MetaFor 同一规则）。
func (t *TableSnapshot) MetaFor() *adapter.TableMeta {
	if t == nil {
		return nil
	}
	if t.Meta != nil {
		return t.Meta
	}
	if t.StoredMeta != nil {
		return t.StoredMeta.Restore()
	}
	return nil
}

// dialectOfTable 由表元数据反推方言：MySQL 的引号是反引号，PG 是双引号。
//
// 只用来决定「另一条请求重新拼回滚语句时用什么引号」——引错不会报错，
// 但 `"t"` 在 MySQL 里是字符串字面量，回滚语句会变成 SELECT 而不是 UPDATE。
func dialectOfTable(m *adapter.TableMeta) string {
	if m != nil && m.Quote != nil && m.Quote("x") == "`x`" {
		return "mysql"
	}
	return "postgresql"
}

// mysqlFromMeta 判断表元数据属于 MySQL（与 dialectOfTable 同一规则，只是返回 bool）。
// 时间字面量的写法随方言不同而不同，见 timeLiteral。
func mysqlFromMeta(m *adapter.TableMeta) bool { return dialectOfTable(m) == "mysql" }

// RestoreTableMeta 由落库的表结构重建 adapter.TableMeta（回滚时用）。
func (s StoredTableMeta) Restore() *adapter.TableMeta {
	quote := func(v string) string { return `"` + strings.ReplaceAll(v, `"`, `""`) + `"` }
	if s.Dialect == "mysql" {
		quote = func(v string) string { return "`" + strings.ReplaceAll(v, "`", "``") + "`" }
	}
	cols := make([]adapter.ColumnMeta, 0, len(s.Columns))
	for _, c := range s.Columns {
		cols = append(cols, adapter.ColumnMeta{Name: c})
	}
	return &adapter.TableMeta{
		Schema:    s.Schema,
		Table:     s.Table,
		Qualified: s.Qualified,
		Quote:     quote,
		Columns:   cols,
		Key:       s.Key,
	}
}

// MetaFor 返回可用于生成回滚的表元数据：优先用内存里的完整版本，
// 没有（从库里读回工单时）就用落库的副本重建。
func (s *Snapshot) MetaFor() *adapter.TableMeta {
	if s == nil {
		return nil
	}
	if s.Meta != nil {
		return s.Meta
	}
	if s.StoredMeta != nil {
		return s.StoredMeta.Restore()
	}
	return nil
}

// StoredTableMeta 是落库用的表结构（不含引号函数）。
type StoredTableMeta struct {
	Schema    string   `json:"schema"`
	Table     string   `json:"table"`
	Qualified string   `json:"qualified"`
	Key       []string `json:"key"`
	Columns   []string `json:"columns"`
	// Dialect 是生成回滚时要用的引号风格：mysql / postgresql。
	Dialect string `json:"dialect"`
}

// StoredMetaFor 返回落库形态的表结构。
//
// 提交阶段（SnapshotSQL 刚跑完）用 StoredMeta；执行阶段从库里读回工单时，
// StoredMeta 里只有落库的副本，Meta 为 nil，同样取 StoredMeta。
func (s *Snapshot) StoredMetaFor() *StoredTableMeta {
	if s == nil {
		return nil
	}
	if s.StoredMeta != nil {
		return s.StoredMeta
	}
	return nil
}

// HasTableMeta 判断快照里是否带着可用的表结构。
func (s *Snapshot) HasTableMeta() bool { return s != nil && s.MetaFor() != nil }

// storeMeta 把表元数据转成可序列化的形态。
func storeMeta(m *adapter.TableMeta, dialect string) *StoredTableMeta {
	if m == nil {
		return nil
	}
	return &StoredTableMeta{
		Schema:    m.Schema,
		Table:     m.Table,
		Qualified: m.Qualified,
		Key:       m.Key,
		Columns:   m.ColumnNames(),
		Dialect:   dialect,
	}
}

// RowSnapshot 是一行原值。Key 与 Meta.Key 一一对应，都是可直接拼进 SQL 的字面量。
type RowSnapshot struct {
	Key    []string           `json:"key"`
	Values map[string]*string `json:"values"`
}

// sqlSnapshotter 是读元数据 + 取原值所需的能力（MySQL / PostgreSQL 都实现）。
type sqlSnapshotter interface {
	adapter.TableMetaReader
	adapter.PendingQuery
}

// SnapshotSQL 采集一条 SQL 变更的执行前快照。
//
// 受支持的结构变更（ALTER TABLE 加列 / 索引 / 主键 / 约束、CREATE TABLE、CREATE INDEX）不需要行快照：
// 回滚只看语句本身（DROP COLUMN / INDEX / CONSTRAINT、DROP TABLE、DROP INDEX），这里直接返回一个空快照。
// 其余结构变更（DDL）生成不了回滚——数据库不提供「这条 ALTER 之前长什么样」的机器可读快照
// （列类型、约束、索引、默认值都在里面），猜出来的撤销语句可能毁数据，比没有更糟。
// DML 一律要能回滚：没有主键时退化成「整行全部列值」定位（见 locator）。
//
// dialect 是语句方言（MySQL 的 `#` 是注释）：决定从原文截 WHERE / FROM 片段时
// 哪些字符是代码。
func (s *Service) SnapshotSQL(ctx context.Context, ad adapter.Adapter, db, sqlText string, dialect Dialect) *Snapshot {
	p, err := parseChangeSQL(sqlText, dialect)
	if err != nil {
		return &Snapshot{Kind: "sql", Warning: err.Error()}
	}
	if isSupportedDDL(p) {
		return &Snapshot{Kind: "ddl"}
	}
	if p.DDL {
		return &Snapshot{Kind: "sql", Warning: p.Why}
	}
	if p.Why != "" {
		return &Snapshot{Kind: "sql", Warning: p.Why}
	}

	reader, ok := ad.(adapter.TableMetaReader)
	if !ok {
		return &Snapshot{Kind: "sql", Warning: "该数据源不支持读取表结构，无法自动生成回滚"}
	}
	if p.Joined {
		return s.snapshotJoin(ctx, ad, db, p, reader)
	}

	schema := p.Table.Database
	if schema == "" {
		schema = db
	}
	meta, err := reader.TableMeta(ctx, schema, p.Table.Table)
	if err != nil {
		// 读不到表结构（表不存在 / 账号看不到这张表）就没法拼回滚，也不能提交：
		// 提示里带上目标表名，用户才知道是自己写错了表名还是账号权限不够。
		return &Snapshot{Kind: "sql", Warning: fmt.Sprintf(
			"读不到表 %s 的结构（表名写错、库不对，或数据源账号看不到这张表）", qualify(schema, p.Table.Table))}
	}
	snap := &Snapshot{Kind: "sql", Meta: meta, StoredMeta: storeMeta(meta, dialectOfTable(meta))}
	snap.Locator = p.locate(meta)

	if p.Action == actInsert {
		// 插入的回滚是「删掉这次插入的行」：执行前不需要行值，
		// 只需要记下自增起点——执行后据此推出插进来的 id 区间（见 ExecuteChange）。
		if len(meta.Key) == 1 {
			if ik, ok := ad.(adapter.InsertKeys); ok {
				if seq, ok2, err := ik.AutoIncrementSeq(ctx, meta.Schema, meta.Table, meta.Key[0]); err == nil && ok2 {
					snap.SeqFrom = seq
				}
			}
		}
		return snap
	}

	// 没主键的表靠「没被改的那些列的原值」定位行（见 rowPredicate）：全部列都在 SET 里就没法定位
	if p.Action == actUpdate {
		if w := checkRowLocatable(meta, p.Columns); w != "" {
			return &Snapshot{Kind: "sql", Warning: w}
		}
	}

	if p.DeletedRows != nil {
		// DELETE ... ORDER BY ... LIMIT：按同样的顺序取前 n 行，才是被删掉的那几行。
		return s.snapshotByPrimary(ctx, ad, p, meta, snap)
	}

	selectSQL := singleTableSelect(p, meta, p.Where, "")
	var exclude []string
	if p.Action == actUpdate {
		exclude = p.Columns
	}
	return s.snapshotRows(ctx, ad, meta, snap, selectSQL, exclude)
}

// checkRowLocatable 判断没主键的表能否靠「未被修改的列」定位到行。
// 返回空串表示可以；否则是给用户看的说明。
func checkRowLocatable(meta *adapter.TableMeta, setCols []string) string {
	if len(meta.Key) > 0 {
		return ""
	}
	for _, c := range meta.Columns {
		if !containsFold(setCols, c.Name) {
			return ""
		}
	}
	return fmt.Sprintf("表 %s 没有主键，且这次更新改了全部列，回滚时无法定位到原来的行；请给表加主键，或减少要改的列", meta.Qualified)
}

func containsFold(xs []string, v string) bool {
	for _, x := range xs {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// qualify 用点号拼出 库.表 供提示使用（不引号：这是给人看的）。
func qualify(schema, table string) string {
	if schema == "" {
		return table
	}
	return schema + "." + table
}

// snapshotJoin 采集多表语句（JOIN 更新 / 多表删除 / UPDATE ... FROM、DELETE ... USING）
// 的快照：被改的每张表各一份。
//
// 快照 SELECT 直接重放语句的 FROM / JOIN 原文 + WHERE 原文，只把列清单换成
// 「被改表的全部列（带表别名限定）」：
//
//	UPDATE o JOIN c ON c.oid = o.id SET o.s = 1, c.s = 2 WHERE o.id > 10
//	→ SELECT `o`.`id`, `o`.`s` ... FROM o JOIN c ON c.oid = o.id WHERE o.id > 10
//	→ SELECT `c`.`id`, `c`.`oid`, `c`.`s` ... FROM o JOIN c ON ... WHERE o.id > 10
//
// JOIN 放大（一行 o 对多行 c）会让同一行出现多次，按行键去重——多表删除回滚是逐行
// INSERT，重复一次就撞主键。
//
// 没写表名的 SET 列按各表结构归属：恰好一张表有这一列才算，否则拒绝（见 resolveModified）。
func (s *Service) snapshotJoin(ctx context.Context, ad adapter.Adapter, db string, p *plan,
	reader adapter.TableMetaReader) *Snapshot {
	metas := make([]*adapter.TableMeta, len(p.Tables))
	for i, ref := range p.Tables {
		schema := ref.Database
		if schema == "" {
			schema = db
		}
		m, err := reader.TableMeta(ctx, schema, ref.Table)
		if err != nil {
			return &Snapshot{Kind: "sql", Warning: fmt.Sprintf(
				"读不到表 %s 的结构（表名写错、库不对，或数据源账号看不到这张表）", qualify(schema, ref.Table))}
		}
		metas[i] = m
	}
	modified, setCols, err := resolveModified(p, metas)
	if err != nil {
		return &Snapshot{Kind: "sql", Warning: err.Error()}
	}
	if p.Action == actDelete {
		// 带 JOIN 的删除一律要求被删的表有主键：快照靠 DISTINCT / GROUP BY 去掉 JOIN 放大的
		// 重复行，没有主键时按整行值区分——完全相同的两行会被并成一行，回滚少插一条。
		// 单表 DELETE（没有 JOIN）不放大，没主键也能整表拍。
		for _, idx := range modified {
			if len(metas[idx].Key) == 0 {
				return &Snapshot{Kind: "sql", Warning: fmt.Sprintf(
					"带 JOIN 的删除要求被删的表有主键，表 %s 没有，平台无法去重 JOIN 命中的行；请拆成单表 DELETE 或给表加主键", metas[idx].Qualified)}
			}
		}
	} else {
		for _, idx := range modified {
			if w := checkRowLocatable(metas[idx], setCols[idx]); w != "" {
				return &Snapshot{Kind: "sql", Warning: w}
			}
		}
	}
	snap := &Snapshot{Kind: "sql"}
	for _, idx := range modified {
		ts, w := s.snapshotJoinTable(ctx, ad, db, p, idx, metas[idx], setCols[idx])
		if w != "" {
			return &Snapshot{Kind: "sql", Warning: w}
		}
		snap.Tables = append(snap.Tables, *ts)
	}
	return snap
}

// resolveModified 决定多表 UPDATE 要改哪些表：写了表名 / 别名的 SET 列直接归属，
// 没写的按列名在**各表结构里**找——恰好一张表有才算，没有或多张都有都拒绝
// （数据库会报 ambiguous column，但平台不能等执行了才发现回滚少了哪张表）。
// 同时返回每张被改表的 SET 列（回滚定位行时要排除它们，见 rowPredicate）。
// DELETE 的被改表在解析阶段已确定，原样返回。
func resolveModified(p *plan, metas []*adapter.TableMeta) ([]int, map[int][]string, error) {
	if p.Action != actUpdate || len(p.SetColumns) == 0 {
		// DELETE 的被改表、PostgreSQL UPDATE ... FROM（只改目标表）在解析阶段已确定
		cols := map[int][]string{}
		for _, idx := range p.Modified {
			cols[idx] = p.Columns
		}
		return p.Modified, cols, nil
	}
	var out []int
	cols := map[int][]string{}
	for _, sc := range p.SetColumns {
		idx := -1
		if sc.Qualifier != "" {
			idx, _ = findTable(p.Tables, sc.Qualifier)
		} else {
			for i, m := range metas {
				if _, ok := m.Column(sc.Name); ok {
					if idx >= 0 {
						return nil, nil, fmt.Errorf("SET 列 %s 在多张表里都有，请写成 表名或别名.%s 指明改哪张表", sc.Name, sc.Name)
					}
					idx = i
				}
			}
			if idx < 0 {
				return nil, nil, fmt.Errorf("SET 列 %s 不在参与 JOIN 的任何一张表里，请检查列名", sc.Name)
			}
		}
		if idx < 0 {
			// 解析阶段已拒绝（SET 里的限定符不是参与 JOIN 的表），这里只是兜底
			return nil, nil, fmt.Errorf("SET 里的 %s 不是参与 JOIN 的表名或别名，平台不能确定要改哪张表", sc.Qualifier)
		}
		if !containsInt(out, idx) {
			out = append(out, idx)
		}
		cols[idx] = append(cols[idx], sc.Name)
	}
	return out, cols, nil
}

// snapshotJoinTable 取多表语句里一张被改表的快照。
//
// 查询在**工单目标库** db 上执行，不是表所在的库：FROM / ON / WHERE 都是语句原文，
// 里面没写库名的表按会话库解析，必须与前向语句在同一库里跑，否则拍的是另一个库的同名表。
func (s *Service) snapshotJoinTable(ctx context.Context, ad adapter.Adapter, db string, p *plan, idx int,
	meta *adapter.TableMeta, setCols []string) (*TableSnapshot, string) {
	ts := &TableSnapshot{Name: meta.Qualified, Meta: meta, StoredMeta: storeMeta(meta, dialectOfTable(meta)),
		SetColumns: setCols}
	ts.Locator = p.locate(meta)
	selectSQL := snapshotJoinSelect(p, idx, meta, false)
	if selectSQL == "" {
		return nil, "WHERE 里含子查询，执行前无法确定会被改动的行（子查询会随数据变化重新求值）"
	}
	res, err := s.querySnapshot(ctx, ad, db, selectSQL)
	if err != nil && len(meta.Key) > 0 && p.Dialect != DialectMySQL && isDistinctUnsupported(err) {
		// DISTINCT 对 PostgreSQL 的 json 列会报「没有相等操作符」（42883）：退到按主键
		// GROUP BY（PG 对主键有函数依赖，其余列不必进 GROUP BY）。不能反过来把
		// GROUP BY 当首选：它只在 PG 成立，MySQL 没有 ONLY_FULL_GROUP_BY 时会把行并掉，
		// 所以 MySQL 方言一律不退（真实 MySQL 也不会报这句，门是防误触）。
		// 只认这一种错误——别的错误（表不存在、没权限、列名拼错）换 SQL 也救不回来，
		// 退路只会把真正的原因盖掉；退路也失败时照样报 DISTINCT 的原错。
		grouped := snapshotJoinSelect(p, idx, meta, true)
		if res2, err2 := s.querySnapshot(ctx, ad, db, grouped); err2 == nil {
			res, err = res2, nil
		}
	}
	if err != nil {
		return nil, "执行前取表 " + meta.Qualified + " 的原值失败：" + err.Error()
	}
	rows := dedupRows(meta, ts.Locator, rowsToSnapshots(meta, res.Columns, res.Rows, mysqlFromMeta(meta)), p.Action == actDelete)
	if limit := s.snapshotMaxRows(); len(rows) > limit {
		return nil, fmt.Sprintf("表 %s 命中的行超过 %d 条（单条语句的可回滚上限，由 CHANGE_SNAPSHOT_MAX_ROWS 配置），"+
			"请缩小 WHERE 范围或分批提交；更大的批量改动请走备份与恢复流程", meta.Qualified, limit)
	}
	switch p.Action {
	case actUpdate:
		if w := checkRowsDistinct(meta, ts.Locator, rows, setCols); w != "" {
			return nil, w
		}
	case actDelete:
		if w := checkRowsReinsertable(meta, ts.Locator, rows); w != "" {
			return nil, w
		}
	}
	ts.Rows = rows
	return ts, ""
}

// checkRowsDistinct 判断按整行值定位的行（没有主键，或主键值是 NULL）在排除被改的列后是否还能彼此区分：
// 两行在没被改的列上取值完全相同时，回滚的两条 UPDATE 命中的是同一批行——后一条把前一条
// 覆盖掉，两行都变成第二行的原值。返回空串表示可以；否则是给用户看的说明。
//
// 只检查**快照内**的行：整行定位是「列值相等」而不是「这一行」，快照外若有同样满足谓词的行
// （如未改列取值相同的其他行）回滚会一并命中，这是 locatorRow 的固有精度，这里管不到。
// 唯一能事先识别的是「谓词里只剩 IS NULL」的行：没有任何列有确定取值，命中的就是
// 整表里这些列为 NULL 的所有行，提交时就拒。
func checkRowsDistinct(meta *adapter.TableMeta, locator string, rows []RowSnapshot, exclude []string) string {
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		// 能按键定位的行键值唯一，不用查；有键的表只有「键值是 NULL」的行会退化成整行定位（见 rowPredicate）
		if usesKeyLocator(meta, locator, r) {
			continue
		}
		where, ok := rowPredicate(meta, locatorRow, r, r.Values, exclude)
		if !ok {
			// 退化成整行定位后一列不剩：回滚语句生成不出来（BuildSQLRollback 会返回空），
			// 不能等到执行后才发现——提交时就拒
			return fmt.Sprintf("表 %s 有一行的主键值是 NULL，且回滚时没有未被修改的列能用来定位这一行"+
				"（键为 NULL 时按主键找不到它，整行定位又排除了全部被改的列）；请缩小条件避开这一行，或改成只修改部分列", meta.Qualified)
		}
		if !hasNonNullColumn(meta, r.Values, exclude, nullKeyColumns(meta, r)) {
			return fmt.Sprintf("表 %s 有一行按键定位不了（没有主键，或主键值是 NULL），且它在未被修改的列上全部是 NULL，回滚只能按「列 IS NULL」定位，"+
				"会命中表里所有这些列为 NULL 的行；请给表加非空的主键，或缩小条件避开这一行", meta.Qualified)
		}
		if len(rows) < 2 {
			continue
		}
		if _, dup := seen[where]; dup {
			return fmt.Sprintf("表 %s 有两行在未被修改的列上取值完全相同（没有主键，或主键值是 NULL），回滚时无法区分它们"+
				"（会把两行都还原成同一个原值）；请给表加主键，或把条件缩小到只命中其中一行", meta.Qualified)
		}
		seen[where] = struct{}{}
	}
	return ""
}

// checkRowsReinsertable 判断多表 DELETE 拍到的行能否按原行数重插：按键定位不了的行
// （主键值是 NULL）之间整行取值相同就分不清是 JOIN 放大还是真有两行相同——
// 重插一行会少一行、重插两行可能多一行，只能拒绝。返回空串表示可以。
func checkRowsReinsertable(meta *adapter.TableMeta, locator string, rows []RowSnapshot) string {
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		if usesKeyLocator(meta, locator, r) {
			continue
		}
		where, ok := rowPredicate(meta, locatorRow, r, r.Values, nil)
		if !ok {
			return fmt.Sprintf("表 %s 有一行全部是 NULL，主键值也是 NULL，回滚重插时无法判断 JOIN 命中的是它一次还是多次；"+
				"请缩小条件避开这一行，或给表加非空的主键", meta.Qualified)
		}
		if _, dup := seen[where]; dup {
			return fmt.Sprintf("表 %s 有多行主键值是 NULL 且整行取值完全相同，回滚重插时无法判断是 JOIN 放大还是真有多行，"+
				"不能保证还原成原来的行数；请给表加非空的主键，或拆成单表 DELETE", meta.Qualified)
		}
		seen[where] = struct{}{}
	}
	return ""
}

// snapshotJoinSelect 拼多表语句里第 idx 张表的取原值 SELECT：
// 列清单是这张表的全部列（带表 / 别名限定），FROM 是语句原文，WHERE 是语句原文。
//
// 去掉 JOIN 放大的重复行：group=false 用 DISTINCT（首选，语义就是「按整行去重」）；
// group=true 按主键 GROUP BY（只作为 DISTINCT 报错时的退路，见 snapshotJoinTable）。
// 两种写法都让 LIMIT（上限 +1）作用在去重之后——否则 JOIN 放大后「原始行超限、去重后没超」
// 会被截断漏行。
func snapshotJoinSelect(p *plan, idx int, meta *adapter.TableMeta, group bool) string {
	ref := p.Tables[idx]
	qual := ref.RawAlias
	if qual == "" {
		// PostgreSQL 经 sqlparser 解析的形态（DELETE ... USING 带 JOIN）：它丢掉了别名的引号，
		// 裸的小写别名直接用（PG 把它折成小写，重新加引号反而是另一个名字），其余按方言加引号。
		if p.Dialect != DialectMySQL && isPlainIdent(ref.Alias) {
			qual = ref.Alias
		} else {
			qual = meta.Quote(ref.Alias)
		}
	}
	cols := make([]string, 0, len(meta.Columns))
	for _, c := range meta.Columns {
		cols = append(cols, qual+"."+meta.Quote(c.Name))
	}
	mysql := p.Dialect == DialectMySQL
	if p.From == "" || (group && len(meta.Key) == 0) {
		return ""
	}
	if p.Where != "" && !hasOnlySimpleWhere(p.Where, mysql) {
		return ""
	}
	parts := []string{"SELECT DISTINCT"}
	if group {
		parts[0] = "SELECT"
	}
	parts = append(parts, strings.Join(cols, ", "), "FROM", p.From)
	if p.Where != "" {
		parts = append(parts, p.Where)
	}
	if group {
		keys := make([]string, 0, len(meta.Key))
		for _, k := range meta.Key {
			keys = append(keys, qual+"."+meta.Quote(k))
		}
		parts = append(parts, "GROUP BY", strings.Join(keys, ", "))
	}
	return strings.Join(parts, " ")
}

// dedupRows 按行键去重 JOIN 放大带来的重复行（有主键按主键，没有就按整行值）。
//
// 只按 key 去重：UPDATE 回滚重复一次是同一条语句执行两遍，无害；
// DELETE 回滚重复就是撞主键，所以必须去重。SQL 层的 GROUP BY / DISTINCT 已经去过，
// 这里是兜底（替身适配器、以及 SQL 层去重不可用的情形）。
//
// 「按键去重」与 rowPredicate 用同一判定（usesKeyLocator）：键值是 NULL 的两行 Key 都是
// ["NULL"]，按键去重会把它们并成一行、回滚少还原一行。
//
// 按键定位不了的行（没有主键，或键值是 NULL）怎么去重看动作：
//   - UPDATE：按整行值去重。两行原值完全相同时一条 UPDATE 就把它们都还原了，并成一行无害。
//   - DELETE：**不去重**，原样保留交给 checkRowsReinsertable——重插必须一行一条，
//     并掉就少插一行；而分不清「JOIN 放大」与「真有两行相同」时只能拒绝。
func dedupRows(meta *adapter.TableMeta, locator string, rows []RowSnapshot, delete bool) []RowSnapshot {
	seen := make(map[string]struct{}, len(rows))
	out := rows[:0]
	for _, r := range rows {
		var b strings.Builder
		byKey := usesKeyLocator(meta, locator, r)
		if !byKey && delete {
			out = append(out, r)
			continue
		}
		if byKey {
			for _, k := range r.Key {
				fmt.Fprintf(&b, "%d:%s;", len(k), k)
			}
		} else {
			for _, c := range meta.Columns {
				v := r.Values[c.Name]
				if v == nil {
					continue
				}
				fmt.Fprintf(&b, "%s=%d:%s;", c.Name, len(*v), *v)
			}
		}
		key := b.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, r)
	}
	return out
}

// snapshotByPrimary 按「WHERE + ORDER BY + LIMIT」取快照（DELETE ... ORDER BY ... LIMIT n 用）。
//
// 顺序必须与 DELETE 一致：没有 ORDER BY 时取到的前 n 行不保证是被删的那 n 行
// （解析阶段已拒绝无 ORDER BY 的 LIMIT，见 parseDelete）。
func (s *Service) snapshotByPrimary(ctx context.Context, ad adapter.Adapter, p *plan,
	meta *adapter.TableMeta, snap *Snapshot) *Snapshot {
	if snap.Locator != locatorKey {
		// 没有主键时只能按整行值定位：删掉的 n 行虽然能按顺序取到，回滚重插后表里若已有
		// 同值行就会多出一份——而且整个表都要拍。直接拒绝，让人拆成按主键删。
		return &Snapshot{Kind: "sql", Meta: meta, Locator: snap.Locator,
			Warning: fmt.Sprintf("表 %s 没有主键，DELETE ... LIMIT 删掉的行无法定位，平台不能保证回滚把它还原；请改成按主键条件删除或去掉 LIMIT", meta.Qualified)}
	}
	// 排序列必须正好是主键列：按非唯一列排序时取值相同的行谁在前由数据库决定，
	// 快照取到的前 n 行不保证就是被删的那 n 行。
	if !sameColumnSet(orderByColumns(p.OrderBy), meta.Key) {
		return &Snapshot{Kind: "sql", Meta: meta, Locator: snap.Locator,
			Warning: fmt.Sprintf("DELETE ... LIMIT 的 ORDER BY 只能用主键列（%s）：按其他列排序时取值相同的行顺序不确定，"+
				"平台取到的前 %d 行不保证就是被删的那几行", strings.Join(meta.Key, ", "), *p.DeletedRows)}
	}
	// 定位列不能可空：多个 NULL 之间没有顺序，拍到的也不是被删的那几行。适配器已经不会把
	// 可空唯一索引选成键（adapter.dropNullableKey），这里兜住测试替身与将来的调用方
	// （存量工单回滚时不重新跑这个函数，由 rowPredicate 的 hasNullKey 兜）。
	for _, k := range meta.Key {
		if c, ok := meta.Column(k); ok && c.Nullable {
			return &Snapshot{Kind: "sql", Meta: meta, Locator: snap.Locator,
				Warning: fmt.Sprintf("表 %s 的 %s 是可空的唯一索引而不是主键，DELETE ... LIMIT 按 NULL 值排序时顺序不确定，"+
					"平台不能保证回滚把它还原；请改成按非空的主键条件删除或去掉 LIMIT", meta.Qualified, k)}
		}
	}
	selectSQL := singleTableSelect(p, meta, strings.TrimSpace(p.Where+" "+p.OrderBy),
		fmt.Sprintf("LIMIT %d", *p.DeletedRows))
	return s.snapshotRows(ctx, ad, meta, snap, selectSQL, nil)
}

// snapshotRows 执行取原值的 SELECT 并转成行快照。exclude 是 UPDATE 被改的列（无主键时
// 用来检查各行排除它们之后是否还能彼此区分；非 UPDATE 传 nil）。
func (s *Service) snapshotRows(ctx context.Context, ad adapter.Adapter, meta *adapter.TableMeta,
	snap *Snapshot, selectSQL string, exclude []string) *Snapshot {
	if selectSQL == "" {
		return &Snapshot{Kind: "sql", Meta: meta, Locator: snap.Locator,
			Warning: "WHERE 里含子查询，执行前无法确定会被改动的行（子查询会随数据变化重新求值）"}
	}
	res, err := s.querySnapshot(ctx, ad, meta.Schema, selectSQL)
	if err != nil {
		return &Snapshot{Kind: "sql", Meta: meta, Locator: snap.Locator,
			Warning: "执行前取原值失败：" + err.Error()}
	}
	if limit := s.snapshotMaxRows(); len(res.Rows) > limit {
		return &Snapshot{Kind: "sql", Meta: meta, Locator: snap.Locator, Truncated: true,
			Warning: fmt.Sprintf("命中的行超过 %d 条（单条语句的可回滚上限，由 CHANGE_SNAPSHOT_MAX_ROWS 配置），"+
				"请缩小 WHERE 范围或分批提交；更大的批量改动请走备份与恢复流程", limit)}
	}
	snap.Rows = rowsToSnapshots(meta, res.Columns, res.Rows, mysqlFromMeta(meta))
	// 只对 UPDATE 检查（exclude 非 nil）：DELETE 的回滚是重插，两行完全相同也没关系，
	// 单表 DELETE 没主键本来就能整表拍。
	if exclude != nil {
		if w := checkRowsDistinct(meta, snap.Locator, snap.Rows, exclude); w != "" {
			return &Snapshot{Kind: "sql", Meta: meta, Locator: snap.Locator, Warning: w}
		}
	}
	return snap
}

// rowsToSnapshots 把查询结果转成行快照。每个值都按方言转成 SQL 字面量
// （mysql 决定时间值用哪种写法，见 timeLiteral），回滚语句直接拼它们。
func rowsToSnapshots(meta *adapter.TableMeta, columns []string, rows [][]any, mysql bool) []RowSnapshot {
	out := make([]RowSnapshot, 0, len(rows))
	for _, row := range rows {
		rs := RowSnapshot{Values: make(map[string]*string, len(columns))}
		for i, col := range columns {
			v := literalFor(row[i], columnAt(meta, col))
			rs.Values[col] = &v
			// Key 是「有主键时」的定位值，供展示与旧数据兼容；无主键时为 nil
			for _, k := range meta.Key {
				if strings.EqualFold(k, col) {
					rs.Key = append(rs.Key, v)
				}
			}
		}
		out = append(out, rs)
	}
	return out
}

// querySnapshot 执行取原值的 SELECT。
//
// 带 LIMIT 上限 +1：多取一行就能判断「是否超限」。限行在平台侧拼，
// 不用 adapter 的 EnsureRowLimit——那条路会包外层子查询，会改变列名。
func (s *Service) querySnapshot(ctx context.Context, ad adapter.Adapter, schema, selectSQL string) (*adapter.QueryResult, error) {
	limit := s.snapshotMaxRows() + 1
	if q, ok := ad.(adapter.PendingQuery); ok {
		return q.QueryInDatabaseWithArgs(ctx, schema, selectSQL, nil, limit)
	}
	return ad.Query(ctx, selectSQL, limit)
}

// isDistinctUnsupported 判断错误是不是 PostgreSQL 的「该类型没有相等操作符」（SQLSTATE 42883），
// 即 json 这类列做不了 DISTINCT。只有它才值得换 GROUP BY 重试，见 snapshotJoinTable。
//
// 按消息文本判断而不按错误码：适配器把驱动错误包成了普通 error，拿不到 SQLSTATE；
// 这句话是 PG 源码里写死的，各版本一致；但服务端 lc_messages 不是英文（如 zh_CN）时会被翻译，
// 这时退路不触发、用户看到的是原始报错——少一条自动回滚，不会出错的数据。
func isDistinctUnsupported(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()),
		"could not identify an equality operator")
}

// snapshotSelect 拼「取将被改动行」的 SELECT：等同于 SELECT * FROM 表 WHERE 条件。
//
// 显式列出列名（而不是 *）：回滚语句要按列名还原，列清单必须与元数据一致；
// 只取 WHERE 片段、丢掉 ORDER / LIMIT——那两者不影响「改哪些行」，
// 带上反而会缩小快照范围，导致回滚漏行。唯一的例外是 DELETE ... ORDER BY ... LIMIT
// （snapshotByPrimary）：它只删前 n 行，必须原样保留排序并由调用方追加同样的 LIMIT。
//
// mysql：MySQL 的 `#` 是注释（与解析语句时同一规则）。
func snapshotSelect(meta *adapter.TableMeta, where string, mysql bool) string {
	var cols []string
	for _, c := range meta.Columns {
		cols = append(cols, meta.Quote(c.Name))
	}
	out := "SELECT " + strings.Join(cols, ", ") + " FROM " + meta.Qualified
	if where != "" {
		if !hasOnlySimpleWhere(where, mysql) {
			return ""
		}
		out += " " + where
	}
	return out
}

// snapshotSelectAliased 是 snapshotSelect 的别名版：列清单带别名限定符，FROM 用原文
// （`SELECT `d`.`id`, ... FROM test_db d`）。目标表起了别名时 WHERE 里的 d.* 只有这样才解析得了。
//
// qual 是拼列限定符的别名原文（带引号的别名保留引号）；为空时按方言加引号
// （与 snapshotJoinSelect 同一规则：PG 折小写的裸别名直接用，否则重新加引号）。
func snapshotSelectAliased(meta *adapter.TableMeta, from, qual string, mysql bool) string {
	if qual == "" {
		if !mysql && isPlainIdent(meta.Table) {
			qual = meta.Table
		} else {
			qual = meta.Quote(meta.Table)
		}
	}
	cols := make([]string, 0, len(meta.Columns))
	for _, c := range meta.Columns {
		cols = append(cols, qual+"."+meta.Quote(c.Name))
	}
	return "SELECT " + strings.Join(cols, ", ") + " FROM " + from
}

// singleTableSelect 拼单表语句的快照 SELECT：p.SelectFrom 非空（目标表起了别名）时用别名版，
// 否则沿用按表全名的写法。extra 追加在 SELECT 末尾（DELETE ... LIMIT 用它拼 ORDER BY + LIMIT）。
func singleTableSelect(p *plan, meta *adapter.TableMeta, where, extra string) string {
	mysql := p.Dialect == DialectMySQL
	if p.SelectFrom == "" {
		out := snapshotSelect(meta, where, mysql)
		if out == "" {
			return ""
		}
		if extra != "" {
			out += " " + extra
		}
		return out
	}
	if where != "" && !hasOnlySimpleWhere(where, mysql) {
		return ""
	}
	out := snapshotSelectAliased(meta, p.SelectFrom, p.Table.RawAlias, mysql)
	if where != "" {
		out += " " + where
	}
	if extra != "" {
		out += " " + extra
	}
	return out
}

// hasOnlySimpleWhere 判断 WHERE 片段能否直接拼进 SELECT。
//
// 唯一的禁忌是**子查询**：原语句可能是 UPDATE ... WHERE id IN (SELECT ...)，
// 重放时子查询会基于已经改过的数据重新求值，取到的行与执行前不一致。
// 子查询出现在 WHERE 里就判为「取不到准确快照」（保守：只少一条自动回滚，
// 不会多一条错的）。
//
// 按整词匹配、且跳过字符串字面量与注释（hasKeyword）：`selected_at`、
// `status = 'SELECT'` 不是子查询，不能误拒。
func hasOnlySimpleWhere(where string, mysql bool) bool {
	return !hasKeyword(where, "SELECT", mysql)
}

// hasNonNullColumn 判断这一行用来定位的列（排除被改的列与值为 NULL 的键列后）有没有至少一个
// 非 NULL 取值。全是 NULL 时谓词只剩 `IS NULL`，没有任何确定取值，见 checkRowsDistinct。
// 必须按列值判断而不是看谓词结不结尾：`k = 1 AND n IS NULL` 以 IS NULL 结尾但有确定取值。
func hasNonNullColumn(meta *adapter.TableMeta, values map[string]*string, exclude, nullKeyCols []string) bool {
	for _, c := range meta.Columns {
		if containsFold(exclude, c.Name) || containsFold(nullKeyCols, c.Name) {
			continue
		}
		if v, ok := values[c.Name]; ok && v != nil && *v != "NULL" {
			return true
		}
	}
	return false
}

// columnAt 找列元数据（找不到时返回零值，字面量按文本处理）。
func columnAt(meta *adapter.TableMeta, name string) adapter.ColumnMeta {
	if c, ok := meta.Column(name); ok {
		return c
	}
	return adapter.ColumnMeta{}
}

// literalFor 把查询结果里的一个值转成 SQL 字面量。
//
// 时间列交给 [timeLiteral]，见那里的说明。
func literalFor(v any, col adapter.ColumnMeta) string {
	if isTimeType(col.DataType) && v != nil {
		// 时间列一律由 timeLiteral 定形：驱动给的 time.Time 与 RFC3339 字符串
		// 都按同一条规则展开，不在这里分支（否则两条路径的精度迟早走岔）。
		// 带时区的列（timestamptz / timetz）另有规则：必须保留偏移，见 withZone。
		return quoteSQLString(timeLiteralTZ(v, isZoneTimeType(col.DataType)))
	}
	switch t := v.(type) {
	case nil:
		return "NULL"
	case time.Time:
		// 非时间类型列上出现了 time.Time（列类型缺失、时间被建模成 varchar 的场景）：
		// 按 RFC3339 写，保持它从查询结果里看到的样子
		return quoteSQLString(t.Format(time.RFC3339Nano))
	case []byte:
		// MySQL 在 text 协议下把整数列也回 []byte：数字列按裸数字写，
		// 否则 `WHERE id = '1'` 在多列索引与严格比较下可能走不到索引。
		if isNumericType(col.DataType) {
			if s := strings.TrimSpace(string(t)); s != "" && looksNumeric(s) {
				return s
			}
		}
		return quoteSQLString(string(t))
	case string:
		return quoteSQLString(t)
	case int64:
		return fmt.Sprint(t)
	case float64:
		return trimFloat(t)
	case bool:
		if t {
			return "TRUE"
		}
		return "FALSE"
	default:
		return quoteSQLString(fmt.Sprint(t))
	}
}

// timeLiteral 把时间列的值转成目标库认的时间字面量（不含引号），保留小数秒。
//
// 驱动（MySQL 的 parseTime=true、pgx）一律回 time.Time，adapter.normalizeRow 为了
// JSON 可读把它格式化成 RFC3339。RFC3339 直接拼进回滚语句时：MySQL 严格模式拒绝
// `'2025-08-18T16:27:18Z'`（Error 1292 Incorrect datetime value），DATE / DATETIME /
// TIMESTAMP 列的回滚重插（DELETE 的 INSERT 还原、UPDATE 的 SET 还原）会整条失败。
// 所以时间列一律写成库自身的字符串形态（`2025-08-18 16:27:18.123456`）：
// 两种方言下都是合法的隐式转换（PG 的时间输入格式允许空格分隔）。
//
// 精度：这里**不再经过 time.Time 解析再格式化**。之前的写法经过一次
// `time.Parse(RFC3339)` → `Format`，落在 RFC3339 之外的位数（微秒 / 纳秒）
// 会被直接丢掉，回滚前后 06:05:52.704264 变成 06:05:52——列精度充足却静默失真。
// 现在字符串形态的输入只做「T 换空格、裁掉时区尾巴」的**文本**改写，
// 数字一位不动；time.Time 形态按微秒（PostgreSQL 的时间精度上限）输出。
func timeLiteral(v any) string { return timeLiteralTZ(v, false) }

// timeLiteralTZ 是 timeLiteral 的带时区版本：withZone 为 true 时**保留**偏移量。
//
// 为什么必须区分（否则回滚会把时刻整体平移）：
//
//	pgx 把 timestamptz 解码成 time.Time 时按本机时区取钟面值。同一时刻
//	`2026-12-01 06:05:52.704264+00` 在这台机器（UTC+8）上是 `14:05:52.704264+08:00`。
//	原实现把偏移摘掉、只写 `'2026-12-01 14:05:52.704264'`，字面量没有时区，
//	timestamptz 列按会话时区（UTC）解释，于是存进去变成 14:05:52+00——比原值晚 8 小时。
//	小数秒还在，时刻却错了，比丢精度更危险：数字看着对，数据已经偏了。
//
// 带时区的列因此原样保留偏移（`'2026-12-01 14:05:52.704264+08:00'`），
// 无论目标会话时区是什么，解析出来都是同一个时刻。两种方言都认这个写法
// （MySQL 的 TIMESTAMP 也能收 `+08:00`，不认可由库报错，比静默平移好）。
//
// 不带时区的列（date / datetime / timestamp without time zone）必须**摘掉**偏移：
// 这类列存的是钟面值，带上偏移 PG 会按会话时区换算成另一个钟面值再存。
func timeLiteralTZ(v any, withZone bool) string {
	switch t := v.(type) {
	case time.Time:
		// 驱动给的 time.Time 带 loc：带时区的列按它的 loc 写偏移，不带时区的列按钟面值写
		if withZone {
			return t.Format("2006-01-02 15:04:05.999999Z07:00")
		}
		return t.Format("2006-01-02 15:04:05.999999")
	case []byte:
		return timeText(string(t), withZone)
	case string:
		return timeText(t, withZone)
	default:
		// 不是时间值（驱动换了形态）：按文本写，不做猜测
		return fmt.Sprint(t)
	}
}

// timeText 按「是否带时区」把 RFC3339 文本改写成库自身的写法（见 timeLiteralTZ）。
func timeText(s string, withZone bool) string {
	if withZone {
		return fromRFC3339KeepZone(s)
	}
	return fromRFC3339(s)
}

// fromRFC3339KeepZone 是 fromRFC3339 的保偏移版本：`2026-12-01T14:05:52.704264+08:00`
// → `2026-12-01 14:05:52.704264+08:00`，只把 `T` 换成空格，其余一位不动。
// 没有偏移尾巴的值（`2026-12-01T14:05:52.704264`、`...Z` 之外的库形态）
// 原样返回空格版：缺偏移的含义是「按会话时区」（驱动会给 time.Time 带上 loc，
// 走到字符串分支的多半是测试替身或旧快照，只能按它给的样子写）。
func fromRFC3339KeepZone(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, 'T'); i > 0 {
		return s[:i] + " " + s[i+1:]
	}
	return s
}

// fromRFC3339 把 RFC3339 的 `2025-08-18T16:27:18.123456Z` 换成两种方言都认的
// `2025-08-18 16:27:18.123456`：`T` 换空格、时区尾巴（`Z` 或 `+08:00`）摘掉，
// 中间的日期时间与小数秒**一位不动**。已经是库形态的字符串原样返回。
// 用于「时间列但拿到的是字符串」的场合（二进制协议下的 []byte、测试替身、
// 存量快照里的旧值）。
//
// 时区尾巴必须一起摘：旧实现只 TrimSuffix "Z"，`2026-12-01T06:05:52.704264+00`
// 会变成 `2026-12-01 06:05:52.704264+00`，MySQL 严格模式直接 Error 1292。
// 值本身是驱动的 loc（默认 UTC）解释出来的钟面时间，摘掉偏移就是同一个时刻，
// 目标库会话时区一致时完全等价（已知边界见 timeLiteral）。
func fromRFC3339(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, 'T'); i > 0 {
		s = s[:i] + " " + s[i+1:]
	}
	// 只在「时间部分已经出现」之后裁偏移：日期里的 '-' 与时间里的 'Z' 不能误伤
	i := strings.IndexByte(s, ' ')
	if i < 0 {
		return s
	}
	body, zone := s[:i+1], s[i+1:]
	if j := strings.IndexAny(zone, "+-Zz"); j >= 0 {
		zone = zone[:j]
	}
	// 偏移写法（+08:00）之外，少数驱动会给 `... UTC` 这类后缀，一并当作时区信息摘掉
	if k := strings.IndexByte(zone, ' '); k >= 0 {
		zone = zone[:k]
	}
	return body + strings.TrimSpace(zone)
}

// isTimeType 判断列类型是不是日期 / 时间（MySQL 的 date / datetime / timestamp / time，
// PG 的 date / timestamp / timestamptz / time / timetz）。
func isTimeType(t string) bool {
	t = strings.ToLower(strings.TrimSpace(t))
	if strings.HasPrefix(t, "timestamp") || strings.HasPrefix(t, "datetime") {
		// PG 的 timestamp(6) with time zone / MySQL 的 timestamp(3)
		return true
	}
	switch t {
	case "date", "time", "timetz":
		return true
	}
	return false
}

// isZoneTimeType 判断该类型**自带时区**（PG 的 timestamptz / timetz）。
//
// 只有这两种列的字面量必须带偏移：它们存的是时刻，字面量缺偏移就会被按会话时区
// 解释成另一个时刻（见 timeLiteralTZ）。MySQL 的 TIMESTAMP 存的是 UTC 时刻但**不接受
// 输入带偏移**（历史上 8.0 之前直接报错），按「不带时区」处理——它与 DATETIME 一样
// 按字面量原样写，驱动给的钟面值就是库里的钟面值，本身不会平移。
func isZoneTimeType(t string) bool {
	t = strings.ToLower(strings.TrimSpace(t))
	return strings.HasPrefix(t, "timestamptz") || t == "timetz" ||
		strings.Contains(t, "with time zone")
}

// isNumericType 判断该类型能否按裸数字字面量写出。
func isNumericType(t string) bool {
	switch strings.ToLower(t) {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint",
		"int2", "int4", "int8", "serial", "bigserial", "smallserial",
		"numeric", "decimal", "real", "double", "double precision", "float", "float4", "float8":
		return true
	}
	return false
}

func looksNumeric(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '+' || c == 'e' || c == 'E' {
			continue
		}
		return false
	}
	return true
}

// quoteSQLString 生成单引号字符串字面量（MySQL 风格转义）。
//
// 反斜杠双写：MySQL 默认把 `\` 当转义符，PG 在 standard_conforming_strings=on
// 时不当——统一双写后 MySQL 解释成 `\`，PG 解释成两个反斜杠。
// 含反斜杠的值在 PG 上会多一个字符，属于已知的边界误差：
// 业务数据里出现反斜杠极少，而「为了它引入方言分支」会让两条路径各自出 bug。
func quoteSQLString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\x00", `\0`)
	return "'" + r.Replace(s) + "'"
}

func trimFloat(f float64) string {
	s := fmt.Sprintf("%v", f)
	if strings.ContainsAny(s, "eE") {
		// 科学计数法换成定点：回滚语句里的值要能直接粘进目标库
		s = fmt.Sprintf("%.10f", f)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// BuildSQLRollback 根据快照生成回滚语句（多条时用分号 + 换行连接）。
//
// 返回空串表示无法自动生成（原因写在 snapshot.Warning 里）。
//   - update：UPDATE 表 SET 全部列 = 原值 WHERE 主键 = 原值
//   - delete：INSERT INTO 表 (全部列) VALUES (原值)
//   - insert：DELETE FROM 表 WHERE 主键 IN (读回的主键)
//   - alter_table：ALTER TABLE 表 DROP COLUMN a, DROP INDEX i, …（按动作**逆序**，不依赖快照）
//   - create_table：DROP TABLE 表（不依赖快照）
//   - create_index：DROP INDEX 名 ON 表（MySQL）/ DROP INDEX [CONCURRENTLY] 名（PostgreSQL）
//   - 多表语句：每张被改表各一组上述语句；多表删除按删除书写顺序的**逆序**重插
//     （见 buildJoinedRollback）——有外键时请把子表写在父表前面，回滚时父表先插回。
func BuildSQLRollback(p *plan, snap *Snapshot) string {
	// 被拒的结构变更（DDL=true 且带 Why）不生成回滚：不依赖 ddlReject 不设 Action 这一隐含约定。
	if p.DDL || p.Why != "" {
		return ""
	}
	if p.Action == actAlterTable {
		clauses := make([]string, 0, len(p.AlterActions))
		for i := len(p.AlterActions) - 1; i >= 0; i-- {
			clauses = append(clauses, p.AlterActions[i].dropClause())
		}
		return "ALTER TABLE " + p.RawName + " " + strings.Join(clauses, ", ")
	}
	if p.Action == actCreateTable {
		return "DROP TABLE " + p.RawName
	}
	if p.Action == actCreateIndex {
		if p.Dialect == DialectMySQL {
			return "DROP INDEX " + p.IndexName + " ON " + p.RawName
		}
		// PostgreSQL 把索引建在表所在的 schema 里（CREATE INDEX 不能给索引名带 schema）：
		// `ON other.t` 建出来的索引是 other.i，回滚不带 schema 时 search_path 里找不到它
		schema := ""
		if p.RawSchema != "" {
			schema = p.RawSchema + "."
		} else if p.Table.Database != "" {
			schema = p.Table.Database + "."
		}
		if p.IndexConcurrent {
			return "DROP INDEX CONCURRENTLY " + schema + p.IndexName
		}
		return "DROP INDEX " + schema + p.IndexName
	}
	if snap == nil {
		return ""
	}
	if p.Joined {
		return buildJoinedRollback(p, snap)
	}
	meta := snap.MetaFor()
	if meta == nil || snap.Warning != "" || snap.Truncated {
		return ""
	}
	// 早期落库的工单没有 Locator 字段：按表上有没有主键推断（与 locate 同一规则）。
	locator := snap.Locator
	if locator == "" {
		locator = p.locate(meta)
	}
	// INSERT 走的是「执行后按主键删」，与这里的行无关
	if p.Action == actInsert {
		return buildInsertRollback(meta, snap)
	}
	if len(snap.Rows) == 0 {
		// 一条都没命中：语句不会改动任何数据，回滚也就「什么都不用做」。
		// 仍然给出一条可读的说明，而不是留空——空回滚语句会被当成「无法回滚」，
		// 前端还会藏掉回滚入口，让人以为这张工单出问题时没法处理。
		return fmt.Sprintf("-- 执行前没有命中任何行（%s），变更不会改动数据，回滚无需执行任何语句", meta.Qualified)
	}
	exclude := p.Columns
	if p.Action != actUpdate {
		exclude = nil
	}
	return buildTableRollback(p.Action, meta, locator, snap.Rows, exclude, "", mysqlFromMeta(meta))
}

// buildInsertRollback 生成 INSERT 的回滚：按执行后读回的主键删。
// InsertedKeys 只在表有单列主键时才会被读（见 ExecuteChange），所以只有按主键删这一种形态。
func buildInsertRollback(meta *adapter.TableMeta, snap *Snapshot) string {
	if len(snap.InsertedKeys) == 0 || meta == nil || len(meta.Key) == 0 {
		return ""
	}
	// 显式主键（InsertedKeys 来自语句本身）按原值删；自增区间推出来的 id 也要过一遍引号，
	// 两者都走 Quote 以免与列类型 / 保留字冲突。
	return fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)",
		meta.Qualified, meta.Quote(meta.Key[0]), strings.Join(snap.InsertedKeys, ", "))
}

// buildJoinedRollback 生成多表语句的回滚：每张被改表各一组语句。
//
// 多表删除按**逆序**重插（与删除时的书写顺序相反）：有外键时删除必须先删子表，用户通常把子表写在前面，
// 逆序还原就是父表先插回、能满足约束。这不是保证——多表 DELETE 是一条语句，实际删除顺序由数据库决定，
// 约束不满足时回滚事务整体失败（不会留下半截），此时需要把子表写在父表前面后重新提交。
// 多行 UPDATE 的顺序无关，统一逆序也无害。
//
// 某张表命中了行却生成不出回滚语句时整体返回空串：多表语句要么整条能回滚，
// 要么按「无法回滚」处理，不能回滚一半（剩下的半条会留下不一致的数据）。
func buildJoinedRollback(p *plan, snap *Snapshot) string {
	if snap.Warning != "" || snap.Truncated || len(snap.Tables) == 0 {
		return ""
	}
	names := make([]string, len(snap.Tables))
	for i := range snap.Tables {
		names[i] = snap.Tables[i].Name
	}
	var stmts []string
	for i := len(snap.Tables) - 1; i >= 0; i-- {
		ts := &snap.Tables[i]
		locator := ts.Locator
		m := ts.MetaFor()
		if locator == "" && m != nil {
			locator = p.locate(m)
		}
		exclude := ts.SetColumns
		if p.Action != actUpdate {
			exclude = nil
		} else if len(ts.SetColumns) == 0 && len(ts.Rows) > 0 && !allRowsKeyed(m, locator, ts.Rows) {
			// 存量多表快照没有 SetColumns。按整行定位的行必须排除被改列，否则回滚 WHERE 带着
			// 被改的列、执行后永远匹配不到原值——看着像回滚了，其实什么都没还原。没法可靠重算
			// 哪些列属于这张表，宁可判为无法回滚。
			return ""
		}
		s := buildTableRollback(p.Action, m, locator, ts.Rows, exclude, ts.Name, mysqlFromMeta(m))
		if s == "" {
			if len(ts.Rows) > 0 {
				return ""
			}
			continue
		}
		stmts = append(stmts, s)
	}
	if len(stmts) == 0 {
		// 一行都没命中：什么都不用做，给出可读说明而不是留空（空 = 无法回滚）。
		return fmt.Sprintf("-- 执行前没有命中任何行（%s），变更不会改动数据，回滚无需执行任何语句",
			strings.Join(names, "、"))
	}
	return strings.Join(stmts, ";\n")
}

// allRowsKeyed 判断这张表的每一行都能按键定位（usesKeyLocator）：能的话 exclude 用不上。
func allRowsKeyed(meta *adapter.TableMeta, locator string, rows []RowSnapshot) bool {
	if meta == nil {
		return true // 没有表结构本来就生成不了，交给 buildTableRollback 返回空
	}
	for _, r := range rows {
		if !usesKeyLocator(meta, locator, r) {
			return false
		}
	}
	return true
}

// buildTableRollback 生成**一张表**的 UPDATE / DELETE 回滚语句（多条用分号 + 换行连接）。
// 不适用（无法生成）时返回空串。name 非空时（多表）在语句前加一行表名注释；
// 一行都没命中时返回空串，由调用方决定怎么说明。
// exclude 是这张表被改的列（UPDATE 无主键时定位行要排除，见 rowPredicate）。
//
// 参数里带 mysql 只用于历史兼容：列类型不在落库快照里（StoredTableMeta 只存列名），
// 时间字面量只能按值的形态识别（见 rollbackValueLiteral），两种方言的改写规则已统一。
func buildTableRollback(action rowAction, meta *adapter.TableMeta, locator string, rows []RowSnapshot,
	exclude []string, name string, mysql bool) string {
	if meta == nil || action == actInsert || len(rows) == 0 {
		return ""
	}
	var stmts []string
	switch action {
	case actUpdate:
		// 多行合成一条 CASE WHEN 太脆（不同库的语法差异太大），
		// 逐行一条 UPDATE：语义最直白，DBA 一眼能看懂。
		for _, r := range rows {
			sets := make([]string, 0, len(meta.Columns))
			for _, c := range meta.Columns {
				if v, ok := r.Values[c.Name]; !ok || v == nil {
					continue
				}
				sets = append(sets, meta.Quote(c.Name)+" = "+rollbackValueLiteral(r, c, mysql))
			}
			where, ok := rowPredicate(meta, locator, r, r.Values, exclude)
			if !ok {
				return ""
			}
			stmts = append(stmts, fmt.Sprintf("UPDATE %s SET %s WHERE %s",
				meta.Qualified, strings.Join(sets, ", "), where))
		}

	case actDelete:
		for _, r := range rows {
			cols := make([]string, 0, len(meta.Columns))
			vals := make([]string, 0, len(meta.Columns))
			for _, c := range meta.Columns {
				if v, ok := r.Values[c.Name]; !ok || v == nil {
					continue
				}
				cols = append(cols, meta.Quote(c.Name))
				vals = append(vals, rollbackValueLiteral(r, c, mysql))
			}
			stmts = append(stmts, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
				meta.Qualified, strings.Join(cols, ", "), strings.Join(vals, ", ")))
		}
	default:
		return ""
	}
	if len(stmts) == 0 {
		return ""
	}
	if name == "" {
		return strings.Join(stmts, ";\n")
	}
	// 注释与第一条语句连在一起（不单独成段）：回滚执行按分号拆批，纯注释段会被丢掉，
	// 而「注释;」会拆出一条空语句。
	return fmt.Sprintf("-- 表 %s（%d 行）\n%s", name, len(stmts), strings.Join(stmts, ";\n"))
}

// rollbackValueLiteral 取一行快照里某列的字面量，并按方言兜一次时间写法。
//
// 快照里的字面量在采集时已经按方言定形（见 timeLiteral），这里主要照顾**存量快照**：
// 迁移前落库的时间值一律是 RFC3339（`'2025-08-18T16:27:18Z'`），MySQL 重插 / 还原时
// 报 Error 1292 Incorrect datetime value，回滚整条事务失败。列类型不在快照里
// （StoredTableMeta 只存列名），所以只按「值的形态」判断：整串是一个时间字面量才改写，
// 常量名之类的普通字符串不受影响。
//
// PostgreSQL 更要改写：RFC3339 虽是合法输入，但 `+00` / `+08:00` 这类偏移在
// timestamptz 列上会叠加会话时区换算，落库时刻整体平移（见 timeLiteralTZ）。
// 带时区的列统一成 `YYYY-MM-DD HH:MM:SS.ffffff±hh:mm`（保留偏移，时刻不变量），
// 不带时区的列统一成 `YYYY-MM-DD HH:MM:SS.ffffff`（钟面值，不带偏移）。
func rollbackValueLiteral(r RowSnapshot, col adapter.ColumnMeta, mysql bool) string {
	v := r.Values[col.Name]
	if v == nil {
		return "NULL"
	}
	s := *v
	if looksLikeTimeLiteral(s) {
		// 与采集阶段同一条规则（见 timeLiteralTZ）：带时区的列保留偏移，
		// 不带时区的列摘掉。这里拿得到列类型，不必靠猜。
		return "'" + timeText(strings.Trim(s, "'"), isZoneTimeType(col.DataType)) + "'"
	}
	return s
}

// looksLikeTimeLiteral 判断一个字面量是不是「带 T 的 ISO 时间」（`'2025-08-18T16:27:18.123456Z'`）。
//
// 只认 RFC3339 这一种形态：它是平台自己曾经生成过的写法，改写是安全的；
// 其它字符串原样保留，不做猜测。
func looksLikeTimeLiteral(s string) bool {
	if len(s) < 20 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return false
	}
	body := s[1 : len(s)-1]
	// 2025-08-18T16:27:18Z：前 4 位年、第 5 位 '-'、第 11 位 'T'
	if body[4] != '-' || body[7] != '-' || body[10] != 'T' {
		return false
	}
	for i := 0; i < 10; i++ {
		if i == 4 || i == 7 {
			continue
		}
		if body[i] < '0' || body[i] > '9' {
			return false
		}
	}
	return len(body) > 11
}

// rowPredicate 生成「定位这一行」的 WHERE，按定位方式二选一：
//
//	key —— 主键 / 唯一索引等值（最精确，也用得上索引）
//	row —— 整行全部列值等值（NULL 用 IS NULL，否则 = 永远不成立）
//
// exclude 是这次语句**改过的列**（UPDATE 的 SET 列）：按整行值定位时必须排除它们，
// 否则 `WHERE k = 'a' AND v = 'old'` 在执行后匹配不到任何行，回滚成了空操作。
// exclude 对 key 定位无影响。
//
// 两者都不可用时返回 false（例如整行为空、或排除后一列不剩）。
func rowPredicate(meta *adapter.TableMeta, locator string, r RowSnapshot, values map[string]*string,
	exclude []string) (string, bool) {
	if usesKeyLocator(meta, locator, r) {
		return keyPredicate(meta, r.Key), true
	}
	// 键值含 NULL 的行退化成整行定位；键列只剩 `IS NULL`，命中的是所有键为 NULL 的行，
	// 不是「这一行」——它没有定位能力，退化时与 SET 列一样排除（只排除值为 NULL 的那几列）
	nullKeyCols := nullKeyColumns(meta, r)
	parts := make([]string, 0, len(meta.Columns))
	for _, c := range meta.Columns {
		if containsFold(exclude, c.Name) || containsFold(nullKeyCols, c.Name) {
			continue
		}
		v, ok := values[c.Name]
		if !ok || v == nil {
			continue
		}
		if *v == "NULL" {
			parts = append(parts, meta.Quote(c.Name)+" IS NULL")
			continue
		}
		parts = append(parts, meta.Quote(c.Name)+" = "+*v)
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, " AND "), true
}

// 行定位方式。
const (
	// locatorKey：有主键或单列唯一索引，按它等值定位。
	locatorKey = "key"
	// locatorRow：没有主键也没有单列唯一索引，按整行全部列值定位。
	// 精度略低（同一行值出现两份时都会命中），但失败方向是「多还原一份原值」，
	// 不会漏行——比「这张表不能回滚」实用得多。
	locatorRow = "row"
)

// locate 判断这张表能否逐行定位，以及在什么精度上定位。
func (p *plan) locate(meta *adapter.TableMeta) string {
	if len(meta.Key) > 0 {
		return locatorKey
	}
	return locatorRow
}

// keyPredicate 生成按主键定位一行的 WHERE。
func keyPredicate(meta *adapter.TableMeta, key []string) string {
	parts := make([]string, 0, len(key))
	for i, k := range key {
		if i >= len(meta.Key) {
			break
		}
		parts = append(parts, meta.Quote(meta.Key[i])+" = "+k)
	}
	return strings.Join(parts, " AND ")
}

// hasNullKey 判断定位值里有没有 NULL 字面量。
//
// `k = NULL` 匹配不到任何行，回滚会「成功」却什么都没还原。现在的适配器不会把可空列
// 选成键，但存量工单的快照里可能有——rowPredicate 遇到就不按键定位，退回整行。
func hasNullKey(key []string) bool {
	for _, k := range key {
		if k == "NULL" {
			return true
		}
	}
	return false
}

// nullKeyColumns 返回 r.Key 里值为 NULL 的那些键列的列名（下标与 meta.Key 对应，
// 越界的不算）。
func nullKeyColumns(meta *adapter.TableMeta, r RowSnapshot) []string {
	var cols []string
	for i, k := range r.Key {
		if k == "NULL" && i < len(meta.Key) {
			cols = append(cols, meta.Key[i])
		}
	}
	return cols
}

// usesKeyLocator 判断一行能否按主键定位：定位方式是 key、键值与表结构的主键列数一致、且不含 NULL。
//
// 提交时的去重 / 查重（dedupRows / checkRowsDistinct）与回滚时拼 WHERE（rowPredicate）
// 必须用同一判定，否则会出现「提交时按键跳过查重、回滚时却按整行定位」的行。
func usesKeyLocator(meta *adapter.TableMeta, locator string, r RowSnapshot) bool {
	return locator == locatorKey && len(r.Key) == len(meta.Key) && len(meta.Key) > 0 && !hasNullKey(r.Key)
}
