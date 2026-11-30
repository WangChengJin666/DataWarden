package changesvc

import (
	"context"
	"fmt"
	"strings"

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
	// 顺序与 plan.Modified 一致（多表删除回滚按这个顺序重插）。
	// 只在多表语句里填；单表语句用上面的 StoredMeta / Locator / Rows。
	Tables []TableSnapshot `json:"tables,omitempty"`
}

// TableSnapshot 是多表语句里一张被改表的快照：表结构 + 行原值 + 定位方式。
type TableSnapshot struct {
	StoredMeta *StoredTableMeta `json:"meta,omitempty"`
	Locator   string            `json:"locator,omitempty"`
	Rows      []RowSnapshot     `json:"rows,omitempty"`
	// Name 是给人看的表名（提示用）。
	Name string `json:"name"`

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
// 不回滚生成不了的唯一原因是**结构变更（DDL）**——数据库不提供
// 「这条 ALTER 之前长什么样」的机器可读快照（列类型、约束、索引、默认值都在里面），
// 猜出来的撤销语句可能毁数据，比没有更糟。其余情况一律要能回滚：
// 没有主键时退化成「整行全部列值」定位（见 locator）。
//
// dialect 是语句方言（MySQL 的 `#` 是注释）：决定从原文截 WHERE / FROM 片段时
// 哪些字符是代码。
func (s *Service) SnapshotSQL(ctx context.Context, ad adapter.Adapter, db, sqlText string, dialect Dialect) *Snapshot {
	p, err := parseChangeSQL(sqlText, dialect)
	if err != nil {
		return &Snapshot{Kind: "sql", Warning: err.Error()}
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

	if p.DeletedRows != nil {
		// DELETE ... LIMIT：截取到的行决定回滚删哪些，采集的就是这个目标集。
		return s.snapshotByPrimary(ctx, ad, meta, snap, fmt.Sprintf("%s LIMIT %d",
			snapshotSelect(meta, p.Where), *p.DeletedRows))
	}

	selectSQL := snapshotSelect(meta, p.Where)
	return s.snapshotRows(ctx, ad, meta, snap, selectSQL)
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
	modified, err := resolveModified(p, metas)
	if err != nil {
		return &Snapshot{Kind: "sql", Warning: err.Error()}
	}
	if p.Action == actDelete && len(modified) > 1 {
		// 多表删除：每张表都必须能按主键去重与定位。
		// 没主键的表删除后回滚是「按整行值 INSERT」，JOIN 放大的重复行分不出来，会把行插两份。
		for _, idx := range modified {
			if len(metas[idx].Key) == 0 {
				return &Snapshot{Kind: "sql", Warning: fmt.Sprintf(
					"多表删除要求每张被删的表都有主键，表 %s 没有，平台无法去重 JOIN 命中的行；请拆成单表 DELETE", metas[idx].Qualified)}
			}
		}
	}
	snap := &Snapshot{Kind: "sql"}
	for _, idx := range modified {
		ts, w := s.snapshotJoinTable(ctx, ad, p, idx, metas[idx])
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
// DELETE 的被改表在解析阶段已确定，原样返回。
func resolveModified(p *plan, metas []*adapter.TableMeta) ([]int, error) {
	if p.Action != actUpdate || len(p.SetColumns) == 0 {
		// DELETE 的被改表、PostgreSQL UPDATE ... FROM（只改目标表）在解析阶段已确定
		return p.Modified, nil
	}
	var out []int
	for _, sc := range p.SetColumns {
		idx := -1
		if sc.Qualifier != "" {
			idx, _ = findTable(p.Tables, sc.Qualifier)
		} else {
			for i, m := range metas {
				if _, ok := m.Column(sc.Name); ok {
					if idx >= 0 {
						return nil, fmt.Errorf("SET 列 %s 在多张表里都有，请写成 表名或别名.%s 指明改哪张表", sc.Name, sc.Name)
					}
					idx = i
				}
			}
			if idx < 0 {
				return nil, fmt.Errorf("SET 列 %s 不在参与 JOIN 的任何一张表里，请检查列名", sc.Name)
			}
		}
		if idx < 0 {
			// 解析阶段已拒绝（SET 里的限定符不是参与 JOIN 的表），这里只是兜底
			return nil, fmt.Errorf("SET 里的 %s 不是参与 JOIN 的表名或别名，平台不能确定要改哪张表", sc.Qualifier)
		}
		if !containsInt(out, idx) {
			out = append(out, idx)
		}
	}
	return out, nil
}

// snapshotJoinTable 取多表语句里一张被改表的快照。
func (s *Service) snapshotJoinTable(ctx context.Context, ad adapter.Adapter, p *plan, idx int,
	meta *adapter.TableMeta) (*TableSnapshot, string) {
	ts := &TableSnapshot{Name: meta.Qualified, Meta: meta, StoredMeta: storeMeta(meta, dialectOfTable(meta))}
	ts.Locator = p.locate(meta)
	selectSQL := snapshotJoinSelect(p, idx, meta)
	if selectSQL == "" {
		return nil, "WHERE 里含子查询，执行前无法确定会被改动的行（子查询会随数据变化重新求值）"
	}
	res, err := s.querySnapshot(ctx, ad, meta.Schema, selectSQL)
	if err != nil {
		return nil, "执行前取表 " + meta.Qualified + " 的原值失败：" + err.Error()
	}
	rows := dedupRows(meta, ts.Locator, rowsToSnapshots(meta, res.Columns, res.Rows))
	if limit := s.snapshotMaxRows(); len(rows) > limit {
		return nil, fmt.Sprintf("表 %s 命中的行超过 %d 条（单条语句的可回滚上限，由 CHANGE_SNAPSHOT_MAX_ROWS 配置），"+
			"请缩小 WHERE 范围或分批提交；更大的批量改动请走备份与恢复流程", meta.Qualified, limit)
	}
	ts.Rows = rows
	return ts, ""
}

// snapshotJoinSelect 拼多表语句里第 idx 张表的取原值 SELECT：
// 列清单是这张表的全部列（带表 / 别名限定），FROM 是语句原文，WHERE 是语句原文。
func snapshotJoinSelect(p *plan, idx int, meta *adapter.TableMeta) string {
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
	if p.From == "" {
		return ""
	}
	// DISTINCT：只列了这一张表的列，去重后就是这张表被命中的行集合，LIMIT（上限 +1）
	// 也作用在去重之后——否则 JOIN 放大后「原始行超限、去重后没超」会被截断漏行。
	out := "SELECT DISTINCT " + strings.Join(cols, ", ") + " FROM " + p.From
	if p.Where != "" {
		if !hasOnlySimpleWhere(p.Where) {
			return ""
		}
		out += " " + p.Where
	}
	return out
}

// dedupRows 按行键去重 JOIN 放大带来的重复行（有主键按主键，没有就按整行值）。
//
// 只按 key 去重：UPDATE 回滚重复一次是同一条语句执行两遍，无害；
// DELETE 回滚重复就是撞主键，所以必须去重。
func dedupRows(meta *adapter.TableMeta, locator string, rows []RowSnapshot) []RowSnapshot {
	seen := make(map[string]struct{}, len(rows))
	out := rows[:0]
	for _, r := range rows {
		var b strings.Builder
		if locator == locatorKey && len(r.Key) == len(meta.Key) {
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

// snapshotByPrimary 按「主键 + LIMIT」取快照（DELETE ... LIMIT 用）。
func (s *Service) snapshotByPrimary(ctx context.Context, ad adapter.Adapter, meta *adapter.TableMeta,
	snap *Snapshot, selectSQL string) *Snapshot {
	if snap.Locator != locatorKey {
		// 没有主键时「哪几行会被删」由数据库自己选，平台猜不到；
		// 这种情况下带上 LIMIT 去取也没意义——整表快照，回滚时按行值删。
		selectSQL = snapshotSelect(meta, "")
	}
	return s.snapshotRows(ctx, ad, meta, snap, selectSQL)
}

// snapshotRows 执行取原值的 SELECT 并转成行快照。
func (s *Service) snapshotRows(ctx context.Context, ad adapter.Adapter, meta *adapter.TableMeta,
	snap *Snapshot, selectSQL string) *Snapshot {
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
	snap.Rows = rowsToSnapshots(meta, res.Columns, res.Rows)
	return snap
}

// rowsToSnapshots 把查询结果转成行快照。每个值都按方言转成 SQL 字面量，
// 回滚语句直接拼它们。
func rowsToSnapshots(meta *adapter.TableMeta, columns []string, rows [][]any) []RowSnapshot {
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

// snapshotSelect 拼「取将被改动行」的 SELECT：等同于 SELECT * FROM 表 WHERE 条件。
//
// 显式列出列名（而不是 *）：回滚语句要按列名还原，列清单必须与元数据一致；
// 只取 WHERE 片段、丢掉 ORDER / LIMIT——那两者不影响「改哪些行」，
// 带上反而会缩小快照范围，导致回滚漏行。
func snapshotSelect(meta *adapter.TableMeta, where string) string {
	cols := make([]string, 0, len(meta.Columns))
	for _, c := range meta.Columns {
		cols = append(cols, meta.Quote(c.Name))
	}
	out := "SELECT " + strings.Join(cols, ", ") + " FROM " + meta.Qualified
	if where != "" {
		if !hasOnlySimpleWhere(where) {
			return ""
		}
		out += " " + where
	}
	return out
}

// hasOnlySimpleWhere 判断 WHERE 片段能否直接拼进 SELECT。
//
// 唯一的禁忌是**子查询**：原语句可能是 UPDATE ... WHERE id IN (SELECT ...)，
// 重放时子查询会基于已经改过的数据重新求值，取到的行与执行前不一致。
// 子查询出现在 WHERE 里就判为「取不到准确快照」（保守：只少一条自动回滚，
// 不会多一条错的）。
func hasOnlySimpleWhere(where string) bool {
	upper := strings.ToUpper(where)
	for _, kw := range []string{"SELECT "} {
		if strings.Contains(upper, kw) {
			return false
		}
	}
	return true
}

// keyIndexes 找出主键列在结果集里的下标。
func keyIndexes(meta *adapter.TableMeta, columns []string) ([]int, bool) {
	idx := make([]int, len(meta.Key))
	for i, k := range meta.Key {
		found := false
		for j, c := range columns {
			if strings.EqualFold(c, k) {
				idx[i] = j
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return idx, true
}

// columnAt 找列元数据（找不到时返回零值，字面量按文本处理）。
func columnAt(meta *adapter.TableMeta, name string) adapter.ColumnMeta {
	if c, ok := meta.Column(name); ok {
		return c
	}
	return adapter.ColumnMeta{}
}

// literalFor 把查询结果里的一个值转成 SQL 字面量。
func literalFor(v any, col adapter.ColumnMeta) string {
	switch t := v.(type) {
	case nil:
		return "NULL"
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
//   - 多表语句：每张被改表各一组上述语句，按语句里的书写顺序拼接
//
// 多表删除按语句里目标表的书写顺序重插：有外键时请把父表写在子表前面。
func BuildSQLRollback(p *plan, snap *Snapshot) string {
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
		return buildInsertRollback(meta, locator, snap)
	}
	if len(snap.Rows) == 0 {
		// 一条都没命中：语句不会改动任何数据，回滚也就「什么都不用做」。
		// 仍然给出一条可读的说明，而不是留空——空回滚语句会被当成「无法回滚」，
		// 前端还会藏掉回滚入口，让人以为这张工单出问题时没法处理。
		return fmt.Sprintf("-- 执行前没有命中任何行（%s），变更不会改动数据，回滚无需执行任何语句", meta.Qualified)
	}
	return buildTableRollback(p.Action, meta, locator, snap.Rows, "")
}

// buildInsertRollback 生成 INSERT 的回滚：按执行后读回的主键删。
func buildInsertRollback(meta *adapter.TableMeta, locator string, snap *Snapshot) string {
	if len(snap.InsertedKeys) == 0 {
		return ""
	}
	switch locator {
	case locatorKey:
		return fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)",
			meta.Qualified, meta.Quote(meta.Key[0]), strings.Join(snap.InsertedKeys, ", "))
	case locatorRow:
		// 表上没有主键：按插入时整行的值删。
		// 值来自「按主键列名去找」——没有主键时 Key 为空，走整行;
		// 但 InsertedKeys 是按（不存在的）主键推的，这里按行值删更可靠。
		stmts := make([]string, 0, len(snap.Rows))
		for _, r := range snap.Rows {
			where, ok := rowPredicate(meta, locatorRow, r, r.Values)
			if !ok {
				return ""
			}
			stmts = append(stmts, fmt.Sprintf("DELETE FROM %s WHERE %s", meta.Qualified, where))
		}
		return strings.Join(stmts, ";\n")
	}
	return ""
}

// buildJoinedRollback 生成多表语句的回滚：按 plan.Modified 的顺序逐表生成。
func buildJoinedRollback(p *plan, snap *Snapshot) string {
	if snap.Warning != "" || snap.Truncated || len(snap.Tables) == 0 || len(snap.Tables) != len(p.Modified) {
		return ""
	}
	var names []string
	var stmts []string
	for i := range snap.Tables {
		ts := &snap.Tables[i]
		locator := ts.Locator
		if m := ts.MetaFor(); locator == "" && m != nil {
			locator = p.locate(m)
		}
		names = append(names, ts.Name)
		if s := buildTableRollback(p.Action, ts.MetaFor(), locator, ts.Rows, ts.Name); s != "" {
			stmts = append(stmts, s)
		}
	}
	if len(stmts) == 0 {
		// 一行都没命中：什么都不用做，给出可读说明而不是留空（空 = 无法回滚）。
		return fmt.Sprintf("-- 执行前没有命中任何行（%s），变更不会改动数据，回滚无需执行任何语句",
			strings.Join(names, "、"))
	}
	return strings.Join(stmts, ";\n")
}

// buildTableRollback 生成**一张表**的 UPDATE / DELETE 回滚语句（多条用分号 + 换行连接）。
// 不适用（无法生成）时返回空串。name 非空时（多表）在语句前加一行表名注释；
// 一行都没命中时返回空串，由调用方决定怎么说明。
func buildTableRollback(action rowAction, meta *adapter.TableMeta, locator string, rows []RowSnapshot, name string) string {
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
				v, ok := r.Values[c.Name]
				if !ok || v == nil {
					continue
				}
				sets = append(sets, meta.Quote(c.Name)+" = "+*v)
			}
			where, ok := rowPredicate(meta, locator, r, r.Values)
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
				v, ok := r.Values[c.Name]
				if !ok || v == nil {
					continue
				}
				cols = append(cols, meta.Quote(c.Name))
				vals = append(vals, *v)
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

// rowPredicate 生成「定位这一行」的 WHERE，按定位方式二选一：
//
//	key —— 主键 / 唯一索引等值（最精确，也用得上索引）
//	row —— 整行全部列值等值（NULL 用 IS NULL，否则 = 永远不成立）
//
// 两者都不可用时返回 false（例如整行为空）。
func rowPredicate(meta *adapter.TableMeta, locator string, r RowSnapshot, values map[string]*string) (string, bool) {
	if locator == locatorKey && len(r.Key) == len(meta.Key) && len(meta.Key) > 0 {
		return keyPredicate(meta, r.Key), true
	}
	parts := make([]string, 0, len(meta.Columns))
	for _, c := range meta.Columns {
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
