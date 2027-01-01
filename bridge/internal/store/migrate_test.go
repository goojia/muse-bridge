package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// v2.1 及以前的库没有 allowed_user_ids，只有 allowed_chat_ids。
// Open 必须能直接把老库升上来，否则升级二进制就等于服务起不来。
func TestMigrateAddsAllowedUserIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	// 造一个只含旧列的老库。
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE bridges (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  slug TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  bot_token_enc TEXT NOT NULL,
  bot_id INTEGER,
  bot_username TEXT,
  webhook_secret TEXT NOT NULL,
  allowed_chat_ids TEXT,
  mode TEXT NOT NULL DEFAULT 'poll',
  last_update_id INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'active',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
INSERT INTO bridges (slug,name,bot_token_enc,webhook_secret,allowed_chat_ids,mode,status,created_at,updated_at)
VALUES ('solo','单人桥','x','s','12345','poll','active',1,1),
       ('group','群桥','x','s','-1001234567890','poll','active',1,1),
       ('empty','空桥','x','s','','poll','active',1,1);`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("升级老库失败: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	cols, err := st.tableColumns(ctx, "bridges")
	if err != nil {
		t.Fatal(err)
	}
	if !cols["allowed_user_ids"] {
		t.Fatal("迁移后应有 allowed_user_ids 列")
	}

	// 私聊的会话 ID 就是对方用户 ID，正数可以安全搬过来。
	b, err := st.GetBridgeBySlug(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	if b.AllowedUserIDs != "12345" {
		t.Fatalf("正数旧值应迁移为用户 ID，得到 %q", b.AllowedUserIDs)
	}

	// 群 ID 是负数，说明当初按会话配的，无法等价成"人"，留空等人自己填。
	b, err = st.GetBridgeBySlug(ctx, "group")
	if err != nil {
		t.Fatal(err)
	}
	if b.AllowedUserIDs != "" {
		t.Fatalf("负数旧值不该迁移，得到 %q", b.AllowedUserIDs)
	}

	// 再启动一次必须幂等，不能因为列已存在就报错。
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("重复启动应幂等: %v", err)
	}
	st2.Close()
}

func TestOpenNewDatabaseHasUserIDs(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "new.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cols, err := st.tableColumns(context.Background(), "bridges")
	if err != nil {
		t.Fatal(err)
	}
	if !cols["allowed_user_ids"] {
		t.Fatal("新库应直接带 allowed_user_ids 列")
	}
}

// MCP 相关的列在新库和老库都要有：source / mcp_reply / mcp_reply_at。
func TestMCPColumnsExist(t *testing.T) {
	// 先造一个 v2.3 的老库：messages/jobs 没有 MCP 相关列。
	path := filepath.Join(t.TempDir(), "b.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	// 用 v2.3 的表定义（没有 source / mcp_reply 列），其余列齐全，
	// 否则 schema 里的索引会先因为缺列报错，测不到迁移本身。
	if _, err := db.Exec(`
CREATE TABLE messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT, bridge_id INTEGER NOT NULL,
  conversation_id INTEGER NOT NULL, direction TEXT NOT NULL,
  tg_message_id INTEGER, tg_parts TEXT, reply_to_tg_id INTEGER,
  sender_id INTEGER, sender_name TEXT, sender_username TEXT,
  text TEXT NOT NULL DEFAULT '', content_kind TEXT NOT NULL DEFAULT 'text',
  content_hint TEXT, media_json TEXT, update_id INTEGER,
  is_mention INTEGER NOT NULL DEFAULT 0, is_reply_to_bot INTEGER NOT NULL DEFAULT 0,
  needs_reply INTEGER NOT NULL DEFAULT 0, reply_reason TEXT,
  idempotency_key TEXT, raw_json TEXT, created_at INTEGER NOT NULL
);
CREATE TABLE jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT, message_id INTEGER NOT NULL UNIQUE,
  bridge_id INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'pending',
  attempts INTEGER NOT NULL DEFAULT 0, lease_id TEXT, claimed_at INTEGER,
  lease_seconds INTEGER NOT NULL DEFAULT 180,
  next_retry_at INTEGER NOT NULL DEFAULT 0,
  reply_tg_id INTEGER NOT NULL DEFAULT 0, last_error TEXT,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	for table, cols := range map[string][]string{
		"messages": {"source"},
		"jobs":     {"mcp_reply", "mcp_reply_at"},
	} {
		got, err := st.tableColumns(ctx, table)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cols {
			if !got[c] {
				t.Fatalf("%s 应有 %s 列", table, c)
			}
		}
	}
}

// v3.0 一次性迁移：存量聊天记录全部清除，只跑一次。
func TestWipeHistoryOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// 模拟升级前已有记录：清掉标记，塞一条消息与会话。
	if _, err := st.DB().Exec(`DELETE FROM settings WHERE key='retention.no_history'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO bridges(slug,name,bot_token_enc,webhook_secret,created_at,updated_at) VALUES('b','b','x','w',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO conversations(bridge_id,chat_id,chat_type,last_message_at,created_at) VALUES(1,999,'private',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO messages(bridge_id,conversation_id,direction,text,content_kind,created_at) VALUES(1,1,'in','旧记录','text',0)`); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var cnt int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("存量消息应清除，cnt=%d err=%v", cnt, err)
	}
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM conversations`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("存量会话应清除，cnt=%d err=%v", cnt, err)
	}
	// 第二次启动不再清：新入队的消息保留到认领。
	if _, err := st.DB().Exec(`INSERT INTO conversations(bridge_id,chat_id,chat_type,last_message_at,created_at) VALUES(1,999,'private',0,0)`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM conversations`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("迁移只跑一次，cnt=%d err=%v", cnt, err)
	}
}
