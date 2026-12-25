package secret_test

import (
	"strings"
	"testing"

	"muse-bridge/internal/secret"
)

func testKey(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

func TestBoxSealOpenRoundTrip(t *testing.T) {
	box, err := secret.NewBox(testKey(7))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := box.Seal("123:AA-bot-token")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(enc, "bot-token") {
		t.Fatal("密文不应包含明文")
	}
	plain, err := box.Open(enc)
	if err != nil || plain != "123:AA-bot-token" {
		t.Fatalf("解密应还原明文，实际 %q, %v", plain, err)
	}
	// 同一明文两次加密结果应不同（随机 nonce）。
	enc2, _ := box.Seal("123:AA-bot-token")
	if enc == enc2 {
		t.Fatal("两次加密结果不应相同")
	}
}

func TestBoxRejectsWrongKeyAndTamper(t *testing.T) {
	box, _ := secret.NewBox(testKey(1))
	other, _ := secret.NewBox(testKey(2))
	enc, _ := box.Seal("secret")
	if _, err := other.Open(enc); err == nil {
		t.Fatal("换一把钥匙应解不开")
	}
	if _, err := box.Open(enc[:len(enc)-4] + "AAAA"); err == nil {
		t.Fatal("篡改密文应被发现")
	}
	if _, err := box.Open("!!!not-base64"); err == nil {
		t.Fatal("非法 base64 应报错")
	}
	if _, err := secret.NewBox(make([]byte, 16)); err == nil {
		t.Fatal("主密钥不是 32 字节应报错")
	}
}

func TestTokenAndSlug(t *testing.T) {
	tok := secret.NewToken()
	if !strings.HasPrefix(tok, "mb_") || len(tok) != 3+48 {
		t.Fatalf("令牌格式不对: %q", tok)
	}
	if secret.HashToken(tok) == tok || len(secret.HashToken(tok)) != 64 {
		t.Fatal("令牌摘要应为 64 位 hex 且不等于明文")
	}
	if secret.TokenPrefix(tok) != tok[:10] {
		t.Fatal("令牌前缀应为前 10 个字符")
	}
	slug := secret.RandomSlug(12)
	if len(slug) != 12 {
		t.Fatalf("slug 长度不对: %q", slug)
	}
	for _, r := range slug {
		if strings.ContainsRune("l10o", r) {
			t.Fatalf("slug 不应含易混淆字符: %q", slug)
		}
	}
	if got := secret.RandomHex(8); len(got) != 16 {
		t.Fatalf("RandomHex(8) 应为 16 位 hex，实际 %q", got)
	}
}

func TestPasswordHashVerify(t *testing.T) {
	hash := secret.HashPassword("correct horse")
	if !strings.HasPrefix(hash, "pbkdf2_sha256$210000$") {
		t.Fatalf("哈希格式不对: %q", hash)
	}
	if !secret.VerifyPassword(hash, "correct horse") {
		t.Fatal("正确密码应通过")
	}
	if secret.VerifyPassword(hash, "wrong") {
		t.Fatal("错误密码不应通过")
	}
	if secret.VerifyPassword("garbage", "correct horse") {
		t.Fatal("格式损坏的哈希不应通过")
	}
	// 同一密码两次哈希应不同（随机盐）。
	if secret.HashPassword("correct horse") == hash {
		t.Fatal("两次哈希不应相同")
	}
}
