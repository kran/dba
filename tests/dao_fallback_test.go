package dba_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/kran/dba"
)

// fakeMySQLDriver 模拟 MySQL 8（无 RETURNING）：
// Exec 成功，LastInsertId 由测试用 fakeLastID 控制（0 或某个值）。
type fakeMySQLDriver struct{}

type fakeMySQLConn struct{}

type fakeMySQLStmt struct{}

type fakeMySQLResult struct{ lastID int64 }

var (
	registerFakeMySQLOnce sync.Once
	fakeLastID            atomic.Int64
	fakeExecCount         atomic.Int64
)

func (fakeMySQLDriver) Open(string) (driver.Conn, error)  { return fakeMySQLConn{}, nil }
func (fakeMySQLConn) Prepare(string) (driver.Stmt, error) { return fakeMySQLStmt{}, nil }
func (fakeMySQLConn) Close() error                        { return nil }
func (fakeMySQLConn) Begin() (driver.Tx, error)           { return nil, errors.New("no tx") }

func (fakeMySQLStmt) Close() error  { return nil }
func (fakeMySQLStmt) NumInput() int { return -1 }
func (fakeMySQLStmt) Exec([]driver.Value) (driver.Result, error) {
	fakeExecCount.Add(1)
	return fakeMySQLResult{lastID: fakeLastID.Load()}, nil
}
func (fakeMySQLStmt) Query([]driver.Value) (driver.Rows, error) {
	return nil, errors.New("query not supported")
}

func (r fakeMySQLResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r fakeMySQLResult) RowsAffected() (int64, error) { return 1, nil }

func fakeMySQLQ(t *testing.T) *dba.SQL {
	t.Helper()
	registerFakeMySQLOnce.Do(func() { sql.Register("mysql", fakeMySQLDriver{}) })

	db, err := sqlx.Open("mysql", "fake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return dba.NewFromSqlx(db)
}

type autoRow struct {
	ID   int64  `db:"id,omitempty"`
	Name string `db:"name"`
}

type textPkRow struct {
	Key string `db:"key,omitempty"`
	Val string `db:"val"`
}

func TestCreateFallback_AutoIncrement(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(7)

	dao := dba.NewDao[autoRow, int64](q, "items")
	id, err := dao.Create(autoRow{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if id != 7 {
		t.Fatalf("id = %d, want 7 (from LastInsertId)", id)
	}
}

// MySQL 插入时指定了主键：LastInsertId 不可信（0 或别的值），
// 主键必须取自入参本身；三种入参形态都要覆盖。
func TestCreateFallback_ExplicitKeyFromData(t *testing.T) {
	q := fakeMySQLQ(t)
	dao := dba.NewDao[textPkRow, string](q, "cfg").PK("key")

	for _, lastID := range []int64{0, 55} {
		fakeLastID.Store(lastID)

		before := fakeExecCount.Load()
		key, err := dao.Create(textPkRow{Key: "theme", Val: "dark"})
		if err != nil {
			t.Fatal(err)
		}
		if key != "theme" {
			t.Fatalf("lastID=%d: key = %q, want theme", lastID, key)
		}
		if fakeExecCount.Load() != before+1 {
			t.Fatalf("lastID=%d: Create 必须真的执行 INSERT", lastID)
		}

		key, err = dao.Create(map[string]any{"key": "lang", "val": "zh"})
		if err != nil {
			t.Fatal(err)
		}
		if key != "lang" {
			t.Fatalf("lastID=%d: map key = %q, want lang", lastID, key)
		}

		row := &textPkRow{Key: "font", Val: "mono"}
		key, err = dao.Create(row)
		if err != nil {
			t.Fatal(err)
		}
		if key != "font" {
			t.Fatalf("lastID=%d: ptr key = %q, want font", lastID, key)
		}
	}
}

// 既没有自增（LastInsertId=0），入参里也没有主键：必须报错，不许静默返回 0。
func TestCreateFallback_NoKeyErrors(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(0)

	dao := dba.NewDao[autoRow, int64](q, "notes")
	if _, err := dao.Create(map[string]any{"name": "x"}); err == nil {
		t.Fatal("无法确定主键时 Create 必须报错")
	}
}

// LastInsertId 转成主键类型：整数类型按溢出检查转换；
// 主键是 string 等非整数类型时不能硬转（否则 42 → "*"）。
func TestCreateFallback_PKTypeConversion(t *testing.T) {
	q := fakeMySQLQ(t)
	dao := dba.NewDao[autoRow, int64](q, "items")

	fakeLastID.Store(42)
	if id, err := dao.Create(autoRow{Name: "a"}); err != nil || id != 42 {
		t.Fatalf("int64: id=%d err=%v", id, err)
	}

	daoInt := dba.NewDao[autoRow, int](q, "items")
	if id, err := daoInt.Create(autoRow{Name: "a"}); err != nil || id != 42 {
		t.Fatalf("int: id=%d err=%v", id, err)
	}

	daoUint := dba.NewDao[autoRow, uint64](q, "items")
	if id, err := daoUint.Create(autoRow{Name: "a"}); err != nil || id != 42 {
		t.Fatalf("uint64: id=%d err=%v", id, err)
	}

	// int8 溢出 42 可以，300 不行
	daoSmall := dba.NewDao[autoRow, int8](q, "items")
	fakeLastID.Store(42)
	if id, err := daoSmall.Create(autoRow{Name: "a"}); err != nil || id != 42 {
		t.Fatalf("int8: id=%d err=%v", id, err)
	}
	fakeLastID.Store(300)
	if _, err := daoSmall.Create(autoRow{Name: "a"}); err == nil {
		t.Fatal("int8 溢出必须报错，不能截断")
	}

	// 负数不能变成 uint
	daoU := dba.NewDao[autoRow, uint64](q, "items")
	fakeLastID.Store(-1)
	if _, err := daoU.Create(autoRow{Name: "a"}); err == nil {
		t.Fatal("负数不能转 uint")
	}

	// 主键类型是 string 时，整数自增值无法转换 → 报错（不做 rune 语义转换）
	daoStr := dba.NewDao[autoRow, string](q, "items")
	fakeLastID.Store(42)
	if _, err := daoStr.Create(autoRow{Name: "a"}); err == nil {
		t.Fatal("int→string 不该被允许")
	}
}

// 钩子出错时不许继续、也不许拿入参里的主键当成功返回。
func TestCreateFallback_HookError(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(0)
	before := fakeExecCount.Load()

	dao := dba.NewDao[hookRow, int64](q, "items")
	if _, err := dao.Create(&hookRow{Name: "", Key: "k"}); err == nil || err.Error() != "name is required" {
		t.Fatalf("钩子错误没有透出：%v", err)
	}
	if fakeExecCount.Load() != before {
		t.Fatal("钩子失败后不该执行 INSERT")
	}
}

type hookRow struct {
	ID   int64  `db:"id,omitempty"`
	Name string `db:"name"`
	Key  string `db:"key"`
}

func (h *hookRow) BeforeCreate() error {
	if h.Name == "" {
		return errors.New("name is required")
	}
	return nil
}

type hookSetPKRow struct {
	Key string `db:"key,omitempty"`
	Val string `db:"val"`
}

func (h *hookSetPKRow) BeforeCreate() error {
	if h.Key == "" {
		h.Key = "hook-generated"
	}
	return nil
}

// 钩子在插入前写好主键：MySQL 路径要把（钩子执行后的）主键取回来。
func TestCreateFallback_HookSetsKey(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(0)

	dao := dba.NewDao[hookSetPKRow, string](q, "cfg").PK("key")
	row := &hookSetPKRow{Val: "v"}
	key, err := dao.Create(row)
	if err != nil {
		t.Fatal(err)
	}
	if key != "hook-generated" {
		t.Fatalf("key = %q, want hook-generated", key)
	}
	if row.Key != "hook-generated" {
		t.Fatalf("钩子的修改应留在入参上，实际 %q", row.Key)
	}
}

// 默认驱动（sqlite）走 RETURNING：触发器吞掉写入必须返回 sql.ErrNoRows。
func TestCreateReturningNoRow(t *testing.T) {
	q, _ := newQ(t)
	if _, err := q.Add("CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)").Exec(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Add(`CREATE TRIGGER swallow BEFORE INSERT ON items BEGIN SELECT RAISE(IGNORE); END`).Exec(); err != nil {
		t.Fatal(err)
	}

	dao := dba.NewDao[autoRow, int64](q, "items")
	_, err := dao.Create(autoRow{Name: "a"})
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want sql.ErrNoRows", err)
	}
}

// PK 本身就是 driver.Valuer（如 sql.NullString）：必须先匹配 AssignableTo，
// 不能先被 Valuer.Value() 拆成 string 再失配。
func TestCreateFallback_ValuerPKKeptIntact(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(0)

	type row struct {
		Key sql.NullString `db:"key"`
		Val string         `db:"val"`
	}
	dao := dba.NewDao[row, sql.NullString](q, "cfg").PK("key")

	want := sql.NullString{String: "abc", Valid: true}
	got, err := dao.Create(row{Key: want, Val: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// PK 是 string、入参是 Valuer 时，仍应解包拿到 string
	strDao := dba.NewDao[row, string](q, "cfg").PK("key")
	key, err := strDao.Create(row{Key: want, Val: "v"})
	if err != nil || key != "abc" {
		t.Fatalf("key=%q err=%v, want abc", key, err)
	}
}

// 入参主键字段是指针（*string）对应值类型 PK（string）：解开指针取回。
func TestCreateFallback_PointerPKField(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(0)

	type row struct {
		ID  *string `db:"id,omitempty"`
		Val string  `db:"val"`
	}
	id := "ptr-key"
	dao := dba.NewDao[row, string](q, "cfg")
	got, err := dao.Create(row{ID: &id, Val: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "ptr-key" {
		t.Fatalf("got %q, want ptr-key", got)
	}

	// nil 指针视同未提供，走 LastInsertId
	fakeLastID.Store(9)
	intDao := dba.NewDao[struct {
		ID  *int64 `db:"id,omitempty"`
		Val string `db:"val"`
	}, int64](q, "cfg")
	gotID, err := intDao.Create(struct {
		ID  *int64 `db:"id,omitempty"`
		Val string `db:"val"`
	}{Val: "v"})
	if err != nil || gotID != 9 {
		t.Fatalf("gotID=%d err=%v, want 9", gotID, err)
	}
}

// 两个不同 struct（Kind 同为 Struct）不该在 Convert 里 panic，应返回明确错误。
func TestCreateFallback_MismatchedStructNoPanic(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(0)

	type keyA struct{ A int }
	type keyB struct{ B string }
	type row struct {
		ID  keyA   `db:"id"`
		Val string `db:"val"`
	}

	dao := dba.NewDao[row, keyB](q, "cfg")
	if _, err := dao.Create(row{ID: keyA{A: 1}, Val: "v"}); err == nil {
		t.Fatal("不同 struct 主键应当返回错误，而不是成功或 panic")
	}
}

// 未打 db tag 的字段在 mapper 里是小写的，.PK("UserID") 仍应能找到。
func TestCreateFallback_UntaggedFieldCaseInsensitive(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(0)

	type row struct {
		UserID string
		Val    string
	}
	dao := dba.NewDao[row, string](q, "users").PK("UserID")
	got, err := dao.Create(row{UserID: "u-42", Val: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "u-42" {
		t.Fatalf("got %q, want u-42", got)
	}
}

// 入参明确给了非零主键但类型对不上：必须直接报错，不能静默回退 LastInsertId。
func TestCreateFallback_WrongTypeExplicitKeyErrors(t *testing.T) {
	q := fakeMySQLQ(t)
	fakeLastID.Store(99)

	dao := dba.NewDao[autoRow, int64](q, "items")
	if _, err := dao.Create(map[string]any{"id": "oops", "name": "a"}); err == nil {
		t.Fatal("入参主键类型不匹配时必须报错，不能静默返回 LastInsertId=99")
	}
}
