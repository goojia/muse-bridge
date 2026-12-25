package store

import (
	"context"
	"path/filepath"
	"testing"
)

func seedBridgeWithMessages(t *testing.T, st *Store, texts ...string) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := st.CreateBridge(ctx, &Bridge{
		Slug: "demo", Name: "演示", BotTokenEnc: "x", WebhookSecret: "s",
		Mode: "webhook", Status: "active", CreatedAt: 1, UpdatedAt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range texts {
		_, _, err := st.IngestInbound(ctx, &Inbound{
			BridgeID: id, ChatID: 999, ChatType: "private", Direction: "in",
			TgMessageID: int64(i + 1), SenderName: "家", Text: text,
			ContentKind: "text", UpdateID: int64(1000 + i), CreatedAt: int64(100 + i),
		}, int64(100+i))
		if err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// FTS5 trigram 子串搜索：中文、英文、按桥过滤、短词回退。
func TestSearchMessagesFTS(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	bridgeID := seedBridgeWithMessages(t, st,
		"今天天气不错，我们去公园散步吧",
		"the quick brown fox jumps",
		"公园里的樱花开了",
	)

	rows, err := st.SearchMessages(ctx, 0, "公园", 50) // 2 字走 LIKE 回退
	if err != nil || len(rows) != 2 {
		t.Fatalf("搜「公园」应有 2 条，实际 %d, %v", len(rows), err)
	}
	rows, err = st.SearchMessages(ctx, bridgeID, "樱花开了", 50) // >=3 字走 FTS
	if err != nil || len(rows) != 1 || rows[0].ConversationID == 0 {
		t.Fatalf("搜「樱花开了」应有 1 条且带会话 id，实际 %+v, %v", rows, err)
	}
	rows, err = st.SearchMessages(ctx, 0, "brown fox", 50)
	if err != nil || len(rows) != 1 {
		t.Fatalf("搜英文短语应有 1 条，实际 %d, %v", len(rows), err)
	}
	rows, err = st.SearchMessages(ctx, 0, "不存在的词组", 50)
	if err != nil || len(rows) != 0 {
		t.Fatalf("搜不到应返回空，实际 %d, %v", len(rows), err)
	}
	// FTS 特殊字符不能把查询打挂。
	if _, err := st.SearchMessages(ctx, 0, `a"b(c)`, 50); err != nil {
		t.Fatalf("带引号的关键词不应报错: %v", err)
	}
}

// 老库升级：FTS 表不存在时启动应建索引并回填存量消息。
func TestFTSBackfillOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedBridgeWithMessages(t, st, "升级前就存在的历史消息")
	// 模拟旧库：删掉 FTS 表和触发器，关库重开应自动重建+回填。
	if _, err := st.DB().Exec(`
		DROP TRIGGER messages_fts_ai;
		DROP TRIGGER messages_fts_ad;
		DROP TRIGGER messages_fts_au;
		DROP TABLE messages_fts;`); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	rows, err := st2.SearchMessages(context.Background(), 0, "历史消息", 50)
	if err != nil || len(rows) != 1 {
		t.Fatalf("回填后应能搜到存量消息，实际 %d, %v", len(rows), err)
	}
	// 回填后新消息也要能被触发器同步进索引。
	if _, _, err := st2.IngestInbound(context.Background(), &Inbound{
		BridgeID: rows[0].BridgeID, ChatID: 999, ChatType: "private", Direction: "in",
		TgMessageID: 99, SenderName: "家", Text: "升级之后的新消息",
		ContentKind: "text", UpdateID: 2000, CreatedAt: 200,
	}, 200); err != nil {
		t.Fatal(err)
	}
	rows, err = st2.SearchMessages(context.Background(), 0, "之后的新", 50)
	if err != nil || len(rows) != 1 {
		t.Fatalf("新消息应被索引，实际 %d, %v", len(rows), err)
	}
}

// agent 搜索的范围过滤：chat_id、before_id 翻页、空关键词。
func TestSearchMessagesScoped(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	bridgeID := seedBridgeWithMessages(t, st, "公园散步第一条", "公园散步第二条")
	if _, _, err := st.IngestInbound(ctx, &Inbound{
		BridgeID: bridgeID, ChatID: 888, ChatType: "private", Direction: "in",
		TgMessageID: 50, SenderName: "家", Text: "别的会话聊公园散步",
		ContentKind: "text", UpdateID: 3000, CreatedAt: 300,
	}, 300); err != nil {
		t.Fatal(err)
	}

	rows, err := st.SearchMessagesScoped(ctx, bridgeID, 999, 0, "公园散步", 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("chat_id=999 应 2 条，实际 %d, %v", len(rows), err)
	}
	if rows[0].ChatID != 999 {
		t.Fatalf("结果应带 chat_id，实际 %+v", rows[0])
	}
	all, err := st.SearchMessagesScoped(ctx, bridgeID, 0, 0, "公园散步", 50)
	if err != nil || len(all) != 3 {
		t.Fatalf("不限会话应 3 条，实际 %d, %v", len(all), err)
	}
	rows, err = st.SearchMessagesScoped(ctx, bridgeID, 0, all[0].ID, "公园散步", 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("before_id 翻页应剩更早 2 条，实际 %d, %v", len(rows), err)
	}
	rows, err = st.SearchMessagesScoped(ctx, bridgeID, 0, 0, "  ", 50)
	if err != nil || len(rows) != 0 {
		t.Fatalf("空关键词应返回空，实际 %d, %v", len(rows), err)
	}
	rows, err = st.SearchMessagesScoped(ctx, bridgeID+999, 0, 0, "公园散步", 50)
	if err != nil || len(rows) != 0 {
		t.Fatalf("别的桥应搜不到，实际 %d, %v", len(rows), err)
	}
}
