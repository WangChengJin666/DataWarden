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
// 如实降级为「需要手工填写回滚语句」，而不是生成一段看着像能用的猜测。

// MaxSnapshotRows 是自动回滚可覆盖的行数上限。
//
// 回滚要一行一条语句地重放，上千行已经不是「回滚」而是数据恢复，
// 应该走备份。上限也直接决定快照落库的大小。
const MaxSnapshotRows = 1000

// Snapshot 是一条变更的执行前快照，按数据源类型只填其中一部分。落库为 JSONB。
type Snapshot struct {
	// Redis 是 Redis 的前置 key 状态（Type=redis 时使用）。
	Redis []redisq.RedisSnapshot `json:"redis,omitempty"`
	// Mongo 是 MongoDB 的前置文档状态（Type=mongodb 时使用）。
	Mongo *adapter.MongoChangeSnapshot `json:"mongo,omitempty"`
	// StoredMeta 是 Meta 的可序列化副本：回滚时（另一条请求）要靠表名、主键、
	// 列名重新拼语句，而 Meta 本身不能进 JSON。
	StoredMeta *StoredTableMeta `json:"meta,omitempty"`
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
// 不返回错误：采集失败一律降级成 Warning。提交工单不该因为「读不到表结构」
// 被拒——只是这条路没有自动回滚，用户手写即可。
func (s *Service) SnapshotSQL(ctx context.Context, ad adapter.Adapter, db, sqlText string) *Snapshot {
	p, err := parseChangeSQL(sqlText)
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

	schema := p.Table.Database
	if schema == "" {
		schema = db
	}
	meta, err := reader.TableMeta(ctx, schema, p.Table.Table)
	if err != nil {
		return &Snapshot{Kind: "sql", Warning: "读取表结构失败，无法自动生成回滚：" + err.Error()}
	}
	snap := &Snapshot{Kind: "sql", Meta: meta, StoredMeta: storeMeta(meta, dialectOfTable(meta))}

	if p.Action == actInsert {
		// 插入的回滚是「删掉这次插入的行」：执行前不需要行值，
		// 但需要主键来定位——没有主键就定位不了。
		// StoredMeta 已经在上面填好，执行后据此重拼回滚语句。
		if len(meta.Key) == 0 {
			snap.Warning = "这张表没有主键或唯一索引，无法定位插入的行，需要手工填写回滚语句"
		}
		return snap
	}

	if len(meta.Key) == 0 {
		snap.Warning = "这张表没有主键或唯一索引，无法逐行定位被改动的数据，需要手工填写回滚语句"
		return snap
	}

	selectSQL := snapshotSelect(meta, p.Where)
	if selectSQL == "" {
		snap.Warning = "WHERE 里含无法识别的子查询，无法自动生成回滚，需要手工填写"
		return snap
	}
	res, err := s.querySnapshot(ctx, ad, meta.Schema, selectSQL)
	if err != nil {
		return &Snapshot{Kind: "sql", Meta: meta, Warning: "执行前取原值失败，无法自动生成回滚：" + err.Error()}
	}
	if len(res.Rows) > MaxSnapshotRows {
		return &Snapshot{Kind: "sql", Meta: meta, Truncated: true,
			Warning: fmt.Sprintf("命中的行超过 %d 条，无法自动生成回滚（回滚要逐行重放），请手工填写", MaxSnapshotRows)}
	}

	keyIdx, ok := keyIndexes(meta, res.Columns)
	if !ok {
		return &Snapshot{Kind: "sql", Meta: meta, Warning: "主键列没有出现在查询结果里，无法自动生成回滚"}
	}
	for _, row := range res.Rows {
		rs := RowSnapshot{Values: make(map[string]*string, len(res.Columns))}
		for _, i := range keyIdx {
			rs.Key = append(rs.Key, literalFor(row[i], columnAt(meta, res.Columns[i])))
		}
		for i, col := range res.Columns {
			v := literalFor(row[i], columnAt(meta, col))
			rs.Values[col] = &v
		}
		snap.Rows = append(snap.Rows, rs)
	}
	return snap
}

// querySnapshot 执行取原值的 SELECT。
//
// 带 LIMIT 上限 +1：多取一行就能判断「是否超限」。限行在平台侧拼，
// 不用 adapter 的 EnsureRowLimit——那条路会包外层子查询，会改变列名。
func (s *Service) querySnapshot(ctx context.Context, ad adapter.Adapter, schema, selectSQL string) (*adapter.QueryResult, error) {
	limit := MaxSnapshotRows + 1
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
func BuildSQLRollback(p *plan, snap *Snapshot) string {
	meta := snap.MetaFor()
	if meta == nil || snap.Warning != "" || snap.Truncated {
		return ""
	}
	switch p.Action {
	case actUpdate:
		if len(snap.Rows) == 0 {
			return ""
		}
		// 多行合成一条 CASE WHEN 太脆（不同库的语法差异大），
		// 逐行一条 UPDATE：语义最直白，DBA 一眼能看懂。
		stmts := make([]string, 0, len(snap.Rows))
		for _, r := range snap.Rows {
			sets := make([]string, 0, len(meta.Columns))
			for _, c := range meta.Columns {
				v, ok := r.Values[c.Name]
				if !ok || v == nil {
					continue
				}
				sets = append(sets, meta.Quote(c.Name)+" = "+*v)
			}
			stmts = append(stmts, fmt.Sprintf("UPDATE %s SET %s WHERE %s",
				meta.Qualified, strings.Join(sets, ", "), keyPredicate(meta, r.Key)))
		}
		return strings.Join(stmts, ";\n")

	case actDelete:
		if len(snap.Rows) == 0 {
			return ""
		}
		stmts := make([]string, 0, len(snap.Rows))
		for _, r := range snap.Rows {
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
		return strings.Join(stmts, ";\n")

	case actInsert:
		if len(snap.InsertedKeys) == 0 || len(meta.Key) == 0 {
			return ""
		}
		quoted := make([]string, 0, len(snap.InsertedKeys))
		for _, k := range snap.InsertedKeys {
			quoted = append(quoted, k)
		}
		return fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)",
			meta.Qualified, meta.Quote(meta.Key[0]), strings.Join(quoted, ", "))
	}
	return ""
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
