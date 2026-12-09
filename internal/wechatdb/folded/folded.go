// Package folded exposes the current minimised-group state from decrypted Mac databases.
package folded

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

var ErrUnsupported = errors.New("folded supports macOS WeChat 3.x only")

type Item struct {
	UserName       string `json:"userName"`
	NickName       string `json:"nickName"`
	Remark         string `json:"remark"`
	Folded         bool   `json:"folded"`
	TypeFlags      int64  `json:"type_flags"`
	ChatRoomStatus int64  `json:"chatroom_status"`
}

type Result struct {
	Items           []Item    `json:"items"`
	Total           int       `json:"total"`
	GeneratedAt     time.Time `json:"generated_at"`
	SourceUpdatedAt time.Time `json:"source_updated_at"`
}

func sourceFiles(path string) ([]os.FileInfo, time.Time, error) {
	files := make([]os.FileInfo, 3)
	var updated time.Time
	for i, suffix := range []string{"", "-wal", "-journal"} {
		info, err := os.Stat(path + suffix)
		if i > 0 && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, time.Time{}, err
		}
		files[i] = info
		if info.ModTime().After(updated) {
			updated = info.ModTime()
		}
	}
	return files, updated.UTC(), nil
}

func Query(ctx context.Context, root string) (*Result, error) {
	path, err := filepath.Abs(filepath.Join(root, "Group", "group_new.db"))
	if err != nil {
		return nil, err
	}
	before, updated, err := sourceFiles(path)
	if err != nil {
		return nil, err
	}
	u := &url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_query_only=1&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// WCContactData.isInGroupBox: contact bit 1, minimised bit 28,
	// and notifications disabled (for group names, ChatRoomStatus != 0).
	rows, err := tx.QueryContext(ctx, `SELECT m_nsUsrName, COALESCE(nickname,''), COALESCE(m_nsRemark,''),
		m_uiType, m_uiChatRoomStatus FROM GroupContact
		WHERE substr(m_nsUsrName,-9)='@chatroom' AND (m_uiType & 2)!=0
		AND (m_uiType & 268435456)!=0 AND m_uiChatRoomStatus!=0
		ORDER BY m_nsUsrName`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := &Result{Items: []Item{}, SourceUpdatedAt: updated}
	for rows.Next() {
		item := Item{Folded: true}
		if err := rows.Scan(&item.UserName, &item.NickName, &item.Remark, &item.TypeFlags, &item.ChatRoomStatus); err != nil {
			return nil, err
		}
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	after, _, err := sourceFiles(path)
	if err != nil {
		return nil, err
	}
	for i, a := range before {
		b := after[i]
		if a == nil && b == nil {
			continue
		}
		if a == nil || b == nil || !os.SameFile(a, b) || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
			return nil, errors.New("folded source changed during query; retry")
		}
	}
	result.Total = len(result.Items)
	result.GeneratedAt = time.Now().UTC()
	return result, nil
}
