-- 会话增加 platform 列（telegram/mcp，未来 wechat/qq/feishu 等）。
-- 注意：D1 外键常开，重建 conversations 表会级联删消息，只能加列。
ALTER TABLE conversations ADD COLUMN platform TEXT NOT NULL DEFAULT 'telegram';
UPDATE conversations SET platform='mcp' WHERE chat_type='mcp';
