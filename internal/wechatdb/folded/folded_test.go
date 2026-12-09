package folded

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func fixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "Group", "group_new.db")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE GroupContact (m_nsUsrName TEXT PRIMARY KEY, nickname TEXT,
		m_nsRemark TEXT, m_uiType INTEGER, m_uiChatRoomStatus INTEGER)`); err != nil {
		t.Fatal(err)
	}
	return root, db
}

func TestQueryMatchesClientFlagsAndDoesNotRequireSession(t *testing.T) {
	root, db := fixture(t)
	for _, row := range []struct {
		id     string
		flags  int
		status any
	}{
		{"z@chatroom", 0x10000002, 1},
		{"a@chatroom", 0x10000002 | 0x200, 7},
		{"ordinary@chatroom", 2, 1},
		{"notifications@chatroom", 0x10000002, 0},
		{"no_contact_bit@chatroom", 0x10000000, 1},
		{"private", 0x10000002, 1},
		{"unknown@chatroom", 0x10000002, nil},
	} {
		if _, err := db.Exec("INSERT INTO GroupContact VALUES (?,NULL,NULL,?,?)", row.id, row.flags, row.status); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "Group", "group_new.db")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	result, err := Query(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range result.Items {
		ids = append(ids, item.UserName)
		if !item.Folded || item.NickName != "" || item.Remark != "" {
			t.Fatal("incorrect metadata")
		}
	}
	if !reflect.DeepEqual(ids, []string{"a@chatroom", "z@chatroom"}) || result.Total != 2 || result.SourceUpdatedAt.IsZero() || result.GeneratedAt.IsZero() {
		t.Fatalf("unexpected result: count=%d", result.Total)
	}
	after, err := os.ReadFile(path)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("query modified database")
	}
}

func TestEmptyIsArrayAndMissingIsError(t *testing.T) {
	root, _ := fixture(t)
	result, err := Query(context.Background(), root)
	if err != nil || result.Items == nil || result.Total != 0 {
		t.Fatal("empty query must return a non-nil empty array")
	}
	missing := t.TempDir()
	if result, err := Query(context.Background(), missing); err == nil || result != nil {
		t.Fatal("missing database must not return an empty success")
	}
	if _, err := os.Stat(filepath.Join(missing, "Group", "group_new.db")); !os.IsNotExist(err) {
		t.Fatal("missing database was created")
	}
}

func TestSchemaErrorsAndCancellationReturnNoPartialList(t *testing.T) {
	root, db := fixture(t)
	if _, err := db.Exec("DROP TABLE GroupContact"); err != nil {
		t.Fatal(err)
	}
	if result, err := Query(context.Background(), root); err == nil || result != nil {
		t.Fatal("schema failure must return no list")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result, err := Query(ctx, root); err == nil || result != nil {
		t.Fatal("cancelled query must return no list")
	}
}
