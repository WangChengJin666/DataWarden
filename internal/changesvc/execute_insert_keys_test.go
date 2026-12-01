package changesvc

import (
	"context"
	"testing"

	"github.com/opensourceprj/datawarden/internal/adapter"
)

// seqStub 只实现「读回插入主键」相关的能力，用来验证区间推算。
type seqStub struct {
	step         int64
	seqOK        bool
	execSeqFirst int64 // ExecInsertAndSeq 返回的「本次插入第一行」
}

func (s *seqStub) LastInsertKeys(context.Context, string, string, int) ([]string, error) {
	return nil, nil
}
func (s *seqStub) LastInsertRange(context.Context, string, string, int64) (int64, int64, bool, error) {
	return 0, 0, false, nil
}
func (s *seqStub) AutoIncrementSeq(context.Context, string, string, string) (int64, bool, error) {
	return s.execSeqFirst, s.seqOK, nil
}
func (s *seqStub) InsertStep(context.Context, string) (int64, error) { return s.step, nil }

// adapter.Adapter 的其余方法：这组用例只走「读回插入主键」那几步。
func (s *seqStub) Ping(context.Context) error                           { return nil }
func (s *seqStub) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (s *seqStub) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (s *seqStub) Query(context.Context, string, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (s *seqStub) QueryWithArgs(context.Context, string, []any, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (s *seqStub) Close() error { return nil }

// INSERT 的回滚要按「起点 + 步长」推区间：起点是执行前在同一会话 / 序列位置上读到的值，
// 步长按 auto_increment_increment。这条链路以前根本不通（执行完另开连接读 LAST_INSERT_ID 得 0），
// 多行插入也只还原第一行——两个缺陷都在这里固化。
func TestReadInsertedKeys_Interval(t *testing.T) {
	meta := &adapter.TableMeta{Schema: "shop", Table: "cfg", Key: []string{"id"}}

	cases := []struct {
		name      string
		stub      *seqStub
		affected  int64
		seqRead   bool
		want      []string
		wantNoKey bool
	}{
		{
			// MySQL 执行后读 LAST_INSERT_ID：本次第一行就是它
			name: "MySQL 单行", stub: &seqStub{step: 1, seqOK: true, execSeqFirst: 11}, affected: 1, seqRead: true,
			want: []string{"11"},
		},
		{
			// 多行：以前拿 LAST_INSERT_ID（第一行）当终点，只删得掉 1 行
			// 多行：以前拿 LAST_INSERT_ID（第一行）当终点，只删得掉 1 行；现在按 rows 铺开
			name: "MySQL 多行", stub: &seqStub{step: 1, seqOK: true, execSeqFirst: 21}, affected: 3, seqRead: true,
			want: []string{"21", "22", "23"},
		},
		{
			// 双主部署：auto_increment_increment=2，主键是 3,5,7
			name: "MySQL 步长 2", stub: &seqStub{step: 2, seqOK: true, execSeqFirst: 101}, affected: 3, seqRead: true,
			want: []string{"101", "103", "105"},
		},
		{
			// PG：起点是 last_value（已分配过的最后一个值）
			// PG 读 currval：同样是本次插入的第一行（精确，不受并发会话影响）
			name: "PG 多行", stub: &seqStub{step: 1, seqOK: true, execSeqFirst: 42}, affected: 2, seqRead: true,
			want: []string{"42", "43"},
		},
		{
			name: "没有读到序列", stub: &seqStub{step: 1}, affected: 2, seqRead: false, wantNoKey: true,
		},
		{
			// 零命中：没有行要删，返回空（调用方按「无需回滚」处理）
			name: "零命中", stub: &seqStub{step: 1, seqOK: true, execSeqFirst: 7}, affected: 0, seqRead: true, want: []string{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap := &Snapshot{Kind: "sql"}
			out := &Outcome{Affected: c.affected, seqBefore: c.stub.execSeqFirst, seqRead: c.seqRead}
			keys, err := readInsertedKeys(context.Background(), c.stub, meta, snap, out)
			if c.wantNoKey {
				if err == nil {
					t.Fatalf("应返回 errSeqUnavailable，得到 %v", keys)
				}
				return
			}
			if err != nil {
				t.Fatalf("readInsertedKeys: %v", err)
			}
			if len(keys) != len(c.want) {
				t.Fatalf("keys = %v, want %v", keys, c.want)
			}
			for i := range c.want {
				if keys[i] != c.want[i] {
					t.Fatalf("keys = %v, want %v", keys, c.want)
				}
			}
			if c.affected > 0 && (snap.SeqFrom == 0 || snap.SeqTo < snap.SeqFrom) {
				t.Fatalf("快照区间未回填：%d..%d", snap.SeqFrom, snap.SeqTo)
			}
		})
	}
}

// 显式写了自增主键的 INSERT 不能按序列推区间：那条语句不调用 nextval，
// LAST_INSERT_ID() 仍是上一条语句留下的值（真库验证：插 id=1000000 后它还是 1）。
// 必须直接按语句里写的主键删，否则回滚算出的是与本次插入无关的 id。
func TestExplicitInsertKeys(t *testing.T) {
	meta := &adapter.TableMeta{Schema: "shop", Table: "cfg", Key: []string{"id"}}
	cases := []struct {
		name string
		sql  string
		want []string
	}{
		{"单行显式主键", "INSERT INTO cfg (id, v) VALUES (1000000, 'x')", []string{"1000000"}},
		{"多行显式主键", "INSERT INTO cfg (id, v) VALUES (7, 'a'), (8, 'b')", []string{"7", "8"}},
		{"反引号列名", "INSERT INTO cfg (`id`, v) VALUES (9, 'x')", []string{"9"}},
		{"不带主键列", "INSERT INTO cfg (v) VALUES ('x')", nil},
		// 表达式 / 字符串函数拿不到真实值：交给别的路径（如实告警），不能瞎猜
		{"主键是表达式", "INSERT INTO cfg (id, v) VALUES (ABS(-5), 'x')", nil},
		{"主键是字符串", "INSERT INTO cfg (id, v) VALUES ('abc', 'x')", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := parseChangeSQL(c.sql, DialectMySQL)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			got := explicitInsertKeys(p, meta)
			if len(got) != len(c.want) {
				t.Fatalf("keys = %v, want %v", got, c.want)
			}
			for i := range c.want {
				if got[i] != c.want[i] {
					t.Fatalf("keys = %v, want %v", got, c.want)
				}
			}
		})
	}
}

// 显式主键的 INSERT 不走自增区间那条路（否则 LAST_INSERT_ID 的旧值会被当成起点）。
func TestInsertSeqTarget_RejectsExplicitKey(t *testing.T) {
	meta := &adapter.TableMeta{Schema: "shop", Table: "cfg", Key: []string{"id"}}
	snap := &Snapshot{Kind: "sql", Meta: meta}
	if _, ok := insertSeqTarget("INSERT INTO cfg (id, v) VALUES (1, 'x')", snap); ok {
		t.Fatal("显式写了主键时不该推自增区间")
	}
	if _, ok := insertSeqTarget("INSERT INTO cfg (v) VALUES ('x')", snap); !ok {
		t.Fatal("没写主键时应该推自增区间")
	}
}

// 表没有单列主键（复合主键 / 无主键）时不推区间：那条路要靠按列值删。
func TestReadInsertedKeys_NoSingleKey(t *testing.T) {
	stub := &seqStub{step: 1, seqOK: true}
	meta := &adapter.TableMeta{Schema: "shop", Table: "cfg", Key: []string{"a", "b"}}
	out := &Outcome{Affected: 2, seqRead: true}
	if _, err := readInsertedKeys(context.Background(), stub, meta, &Snapshot{}, out); err == nil {
		t.Fatal("复合主键不该推自增区间")
	}
}
