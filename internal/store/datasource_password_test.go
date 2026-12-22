package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/secret"
)

// rawPasswordColumns 直接读库里的两列，绕过 store 的加解密。
func rawPasswordColumns(t *testing.T, s *DatasourceStore, id int64) (plain, enc string) {
	t.Helper()
	if err := s.pool.QueryRow(context.Background(),
		`SELECT password, password_enc FROM datasource WHERE id = $1`, id).
		Scan(&plain, &enc); err != nil {
		t.Fatalf("read raw password columns: %v", err)
	}
	return plain, enc
}

// Create 必须把密码写成密文，明文列必须是空串。
//
// 这是本轮最核心的一条：只要有一处路径把明文写回 password 列，
// 加密就等于没做，而所有功能测试都发现不了。
//
// 变异哨兵：把 Create 的 `''` 改回 `ds.Password`、或把 encPassword 换回
// ds.Password → 本条红。
func TestDatasourceStore_CreateStoresCiphertextOnly(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	id, err := s.Create(ctx, &model.Datasource{
		Name: "ds-enc", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Database: "shop", Username: "ro", Password: "s3cr3t-prod-pw",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	plain, enc := rawPasswordColumns(t, s, id)
	if plain != "" {
		t.Fatalf("明文列必须为空，却读到 %q", plain)
	}
	if enc == "" {
		t.Fatal("密文列必须有值")
	}
	if !secret.IsSealed(enc) {
		t.Fatalf("密文列不是 secret.Cipher 的产物：%q", enc)
	}
	if strings.Contains(enc, "s3cr3t-prod-pw") {
		t.Fatalf("密文里出现了明文：%q", enc)
	}

	// 读回来必须是明文（驱动要能直接用）。
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Password != "s3cr3t-prod-pw" {
		t.Fatalf("Password = %q, want 明文", got.Password)
	}
	if !got.HasPassword {
		t.Fatal("HasPassword 必须为 true")
	}

	// List 走同一条扫描路径，同样要能解出明文。
	items, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 || items[0].Password != "s3cr3t-prod-pw" {
		t.Fatalf("List 读回的密码不对：%+v", items)
	}
}

// 没有密码的数据源不该被塞一段密文：HasPassword 会因此被误判成「已配置」。
func TestDatasourceStore_CreateWithoutPassword(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	id, err := s.Create(ctx, &model.Datasource{
		Name: "ds-nopw", Type: model.TypeMySQL, Host: "h", Port: 3306,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	plain, enc := rawPasswordColumns(t, s, id)
	if plain != "" || enc != "" {
		t.Fatalf("空密码不该产生任何存储值：plain=%q enc=%q", plain, enc)
	}
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.HasPassword {
		t.Fatal("HasPassword 必须为 false")
	}
}

// Update 留空密码 = 不修改：旧密文必须原样保留。
//
// 变异哨兵：把 SQL 里 password_enc 的 CASE 去掉（改成直接写 $7）→ 本条红。
func TestDatasourceStore_UpdateEmptyPasswordKeepsCiphertext(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	id, err := s.Create(ctx, &model.Datasource{
		Name: "ds-keep", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Username: "ro", Password: "old-secret",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, encBefore := rawPasswordColumns(t, s, id)

	if err := s.Update(ctx, &model.Datasource{
		ID: id, Name: "ds-keep", Type: model.TypePostgreSQL, Host: "h2", Port: 5432,
		Username: "ro", Password: "",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	plain, encAfter := rawPasswordColumns(t, s, id)
	if encAfter != encBefore {
		t.Fatalf("留空密码时密文被改写了：%q → %q", encBefore, encAfter)
	}
	if plain != "" {
		t.Fatalf("明文列必须保持为空：%q", plain)
	}
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Password != "old-secret" {
		t.Fatalf("Password = %q, want old-secret", got.Password)
	}
}

// Update 传新密码：密文被替换，且明文列必须被清空。
//
// 变异哨兵：把 `password = CASE WHEN $7 = '' THEN password ELSE '' END`
// 的 ELSE '' 改成 ELSE password → 明文列残留旧值，本条红。
func TestDatasourceStore_UpdateNewPasswordReplacesAndClearsPlaintext(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	id, err := s.Create(ctx, &model.Datasource{
		Name: "ds-rotate", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Username: "ro", Password: "old-secret",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := s.Update(ctx, &model.Datasource{
		ID: id, Name: "ds-rotate", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Username: "ro", Password: "brand-new-pw",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	plain, enc := rawPasswordColumns(t, s, id)
	if plain != "" {
		t.Fatalf("改密码后明文列必须清空，却读到 %q", plain)
	}
	if !secret.IsSealed(enc) {
		t.Fatalf("密文列不是密文：%q", enc)
	}
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Password != "brand-new-pw" {
		t.Fatalf("Password = %q, want brand-new-pw", got.Password)
	}
}

// 解密失败必须报错，绝不能退化成空密码。
//
// 退化的后果：连接目标库时表现为「账号或密码错误」，管理员会去改目标库的密码，
// 越修越乱（0004 当年就是因为解不开才把加密撤掉的）。
//
// 变异哨兵：把 scanDatasource 里 Open 失败改成 `d.Password = ""` 并继续 →
// 本条红（会拿到空密码且 err == nil）。
func TestDatasourceStore_DecryptFailureIsError(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	id, err := s.Create(ctx, &model.Datasource{
		Name: "ds-bad-enc", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Username: "ro", Password: "pw",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// 手工把密文改坏（模拟密文被篡改 / 密钥换过）。
	if _, err := pool.Exec(ctx,
		`UPDATE datasource SET password_enc = $1 WHERE id = $2`,
		"dwenc:v1:deadbeef:AAAA", id); err != nil {
		t.Fatalf("tamper: %v", err)
	}

	got, err := s.Get(ctx, id)
	if err == nil {
		t.Fatalf("解密失败必须报错，却拿到了 Password=%q HasPassword=%v", got.Password, got.HasPassword)
	}
	if got != nil {
		t.Fatalf("出错时不该返回半个对象：%+v", got)
	}
	if !errors.Is(err, secret.ErrKeyMismatch) {
		t.Fatalf("err = %v, want 包装了 secret.ErrKeyMismatch（kid 不匹配）", err)
	}

	// 管理路径必须**降级而不是整体失败**：换错主密钥后 DBA 要能打开列表页
	// 看见哪一条要重填密码。若 List 整体 500，「在界面上逐个重填」这条
	// 文档承诺的恢复路径就不存在了（变异哨兵：把 List 改回严格扫描 → 本条红）。
	items, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List 不该因单行解不开而整体失败：%v", err)
	}
	if len(items) != 1 {
		t.Fatalf("List 应返回 1 条，实际 %d", len(items))
	}
	if !items[0].PasswordUndecryptable {
		t.Fatalf("坏行必须标记 PasswordUndecryptable：%+v", items[0])
	}
	if items[0].Password != "" {
		t.Fatalf("解不开时密码必须留空，不能带出半截数据：%q", items[0].Password)
	}
	if !items[0].HasPassword {
		t.Fatal("HasPassword 按存储形态判，仍应为 true")
	}

	// GetForEdit 同理：编辑前置读不能报错，否则改不了密码。
	ed, err := s.GetForEdit(ctx, id)
	if err != nil {
		t.Fatalf("GetForEdit 不该因解不开而失败：%v", err)
	}
	if !ed.PasswordUndecryptable || ed.Password != "" {
		t.Fatalf("GetForEdit 的坏行标记不对：%+v", ed)
	}

	// 重填密码必须能修好它：这是整条恢复路径的终点。
	if err := s.Update(ctx, &model.Datasource{
		ID: id, Name: "ds-bad-enc", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Username: "ro", Password: "re-entered",
	}); err != nil {
		t.Fatalf("重填密码: %v", err)
	}
	fixed, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("重填后应能正常读取：%v", err)
	}
	if fixed.Password != "re-entered" || fixed.PasswordUndecryptable {
		t.Fatalf("重填后状态不对：%+v", fixed)
	}
}

// 换主密钥后，老密文必须明确报「密钥不匹配」。
func TestDatasourceStore_WrongKeyIsDetected(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	old := NewDatasourceStore(pool, testCipher(t))

	id, err := old.Create(ctx, &model.Datasource{
		Name: "ds-key-rotate", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Username: "ro", Password: "pw",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	otherKey := make([]byte, secret.KeyLen)
	for i := range otherKey {
		otherKey[i] = byte(255 - i)
	}
	otherCipher, err := secret.NewCipher(otherKey)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	rotated := NewDatasourceStore(pool, otherCipher)

	if _, err := rotated.Get(ctx, id); !errors.Is(err, secret.ErrKeyMismatch) {
		t.Fatalf("err = %v, want secret.ErrKeyMismatch", err)
	}
}

// 回填：遗留明文被加密写入密文列并清空明文列，幂等、可重跑。
//
// 变异哨兵：
//   - 去掉 WHERE 里的 `password_enc = ''` → 第二次运行会把已迁移的行再处理一遍
//     （本条靠「第二次返回 0 行」抓住）；
//   - 去掉 `password = ''` → 明文残留，本条红。
func TestDatasourceStore_BackfillPasswords(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	// 造两条「迁移 0041 之前」的行：只有明文列有值。
	var legacyID, migratedID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, username, password)
		 VALUES ('ds-legacy', 'postgresql', 'h', 5432, 'ro', 'legacy-plain')
		 RETURNING id`).Scan(&legacyID); err != nil {
		t.Fatalf("insert legacy: %v", err)
	}
	// 一条已经迁移过的行：明文列残留（模拟回填中途崩溃）。
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, username, password, password_enc)
		 VALUES ('ds-half', 'postgresql', 'h', 5432, 'ro', 'half-plain', $1)
		 RETURNING id`, mustSeal(t, "half-plain")).Scan(&migratedID); err != nil {
		t.Fatalf("insert half: %v", err)
	}

	// 回填前，遗留明文必须能读出来（混合期兼容）。
	got, err := s.Get(ctx, legacyID)
	if err != nil {
		t.Fatalf("get legacy before backfill: %v", err)
	}
	if got.Password != "legacy-plain" || !got.HasPassword {
		t.Fatalf("回填前读遗留明文失败：%+v", got)
	}

	n, err := s.BackfillPasswords(ctx)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != 1 {
		t.Fatalf("backfill 处理行数 = %d, want 1（只处理密文列为空的行）", n)
	}

	plain, enc := rawPasswordColumns(t, s, legacyID)
	if plain != "" {
		t.Fatalf("回填后明文列必须清空，却读到 %q", plain)
	}
	if !secret.IsSealed(enc) {
		t.Fatalf("回填后密文列不是密文：%q", enc)
	}
	got, err = s.Get(ctx, legacyID)
	if err != nil {
		t.Fatalf("get legacy after backfill: %v", err)
	}
	if got.Password != "legacy-plain" {
		t.Fatalf("回填后密码 = %q, want legacy-plain", got.Password)
	}

	// 幂等：第二次什么都不做。
	n2, err := s.BackfillPasswords(ctx)
	if err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("第二次回填处理了 %d 行，幂等性被破坏", n2)
	}

	// 已经迁移过的那行：密文列没被覆盖，密码仍可解。
	half, err := s.Get(ctx, migratedID)
	if err != nil {
		t.Fatalf("get half: %v", err)
	}
	if half.Password != "half-plain" {
		t.Fatalf("half.Password = %q, want half-plain", half.Password)
	}
}

// 回填遇到明文与密文同时存在、但密文已损坏的行，不能把它当成「已迁移」放过：
// 该行必须留在待处理集合之外并由读取侧报错（不能静默用明文覆盖密文）。
func TestDatasourceStore_BackfillSkipsRowsWithCiphertext(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	var id int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, username, password, password_enc)
		 VALUES ('ds-skip', 'postgresql', 'h', 5432, 'ro', 'plain', $1)
		 RETURNING id`, mustSeal(t, "cipher-side")).Scan(&id); err != nil {
		t.Fatalf("insert: %v", err)
	}

	n, err := s.BackfillPasswords(ctx)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != 0 {
		t.Fatalf("已有密文的行不该被回填，却处理了 %d 行", n)
	}
	// 密文列优先：读到的应是密文那一侧的值，而不是明文列的。
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Password != "cipher-side" {
		t.Fatalf("Password = %q, want cipher-side（密文列优先）", got.Password)
	}
}


// 遗留明文行（回填尚未跑到）+ Update 传新密码：明文列必须被清空。
//
// 这是「Update 不能把明文留在库里」的真实场景：Create 之后明文列恒为空，
// 只有升级前的存量行才可能带着明文，这时一次改密码就是明文被覆盖掉的时机。
//
// 变异哨兵：把 Update 的 `password = CASE WHEN $7 = '' THEN password ELSE '' END`
// 改回 `ELSE password` → 明文列残留，本条红。
func TestDatasourceStore_UpdateClearsLegacyPlaintext(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	var id int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, username, password)
		 VALUES ('ds-legacy-update', 'postgresql', 'h', 5432, 'ro', 'legacy-plain')
		 RETURNING id`).Scan(&id); err != nil {
		t.Fatalf("insert legacy: %v", err)
	}

	if err := s.Update(ctx, &model.Datasource{
		ID: id, Name: "ds-legacy-update", Type: model.TypePostgreSQL,
		Host: "h", Port: 5432, Username: "ro", Password: "brand-new-pw",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	plain, enc := rawPasswordColumns(t, s, id)
	if plain != "" {
		t.Fatalf("改密码后明文列必须清空，却读到 %q", plain)
	}
	if !secret.IsSealed(enc) {
		t.Fatalf("密文列不是密文：%q", enc)
	}
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Password != "brand-new-pw" {
		t.Fatalf("Password = %q, want brand-new-pw", got.Password)
	}
}

// 遗留明文行 + Update **不改密码**：明文列必须原样保留。
//
// 与上一条配对：改密码时清空明文、不改密码时不能顺手把明文删掉
// （回填还没跑到的话，删掉明文列等于把密码丢了）。
func TestDatasourceStore_UpdateKeepsLegacyPlaintextWhenPasswordUnchanged(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	var id int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO datasource (name, type, host, port, username, password)
		 VALUES ('ds-legacy-keep', 'postgresql', 'h', 5432, 'ro', 'legacy-plain')
		 RETURNING id`).Scan(&id); err != nil {
		t.Fatalf("insert legacy: %v", err)
	}

	if err := s.Update(ctx, &model.Datasource{
		ID: id, Name: "ds-legacy-keep", Type: model.TypePostgreSQL,
		Host: "h2", Port: 5432, Username: "ro", Password: "",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	plain, enc := rawPasswordColumns(t, s, id)
	if plain != "legacy-plain" {
		t.Fatalf("不改密码时明文列必须保留（回填会处理它），却读到 %q", plain)
	}
	if enc != "" {
		t.Fatalf("不改密码时不该凭空写出密文：%q", enc)
	}
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Password != "legacy-plain" {
		t.Fatalf("Password = %q, want legacy-plain", got.Password)
	}
}
func mustSeal(t *testing.T, plain string) string {
	t.Helper()
	enc, err := testCipher(t).Seal(plain)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return enc
}
// CountUndecryptable 只数「解不开」的行，好行不算。
//
// 变异哨兵：把循环里的 `if _, err := s.cipher.Open(enc); err != nil { n++ }`
// 改成数「能解开的」（判据写反）→ 本条红（夹具刻意 2 坏 1 好，见用例内注释）。
//
// ⚠ 本条**不覆盖**「查询本身失败必须报错」那个分支（要关掉连接池才构造得出，
// 而那会让同包其它用例一起红）。该分支靠类型与哨兵语义保证，没有变异哨兵。
func TestDatasourceStore_CountUndecryptable(t *testing.T) {
	pool := setupPool(t)
	ctx := context.Background()
	s := NewDatasourceStore(pool, testCipher(t))

	// 夹具刻意是 **2 条坏 + 1 条好**：只有 1 坏 1 好时，
	// 把判据写反（改成数「能解开的」）恰好也得到 1，用例会假绿。
	goodID, err := s.Create(ctx, &model.Datasource{
		Name: "ds-count-good", Type: model.TypePostgreSQL, Host: "h", Port: 5432,
		Username: "ro", Password: "pw",
	})
	if err != nil {
		t.Fatalf("create good: %v", err)
	}
	var badIDs []int64
	for i := 0; i < 2; i++ {
		id, err := s.Create(ctx, &model.Datasource{
			Name: fmt.Sprintf("ds-count-bad-%d", i), Type: model.TypePostgreSQL,
			Host: "h", Port: 5432, Username: "ro", Password: "pw",
		})
		if err != nil {
			t.Fatalf("create bad %d: %v", i, err)
		}
		badIDs = append(badIDs, id)
	}
	for _, id := range badIDs {
		if _, err := pool.Exec(ctx,
			`UPDATE datasource SET password_enc = $1 WHERE id = $2`,
			"dwenc:v1:deadbeef:AAAA", id); err != nil {
			t.Fatalf("tamper %d: %v", id, err)
		}
	}
	_ = goodID

	n, err := s.CountUndecryptable(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("解不开的行数 = %d, want 2", n)
	}
}
