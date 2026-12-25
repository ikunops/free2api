package upstream

import (
	"net/http"
	"regexp"
	"testing"

	"free2api/internal/auth"
)

var uuidV7HeaderRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestConversationAndACPStableForSession 同一会话键的多轮请求必须复用同一个
// acp-connection-id / X-Conversation-ID（官方 VlmSessionLedger 语义），不同会话互相独立。
func TestConversationAndACPStableForSession(t *testing.T) {
	a := &auth.Auth{AccessToken: "at", UID: "u1", Domain: "www.codebuddy.cn"}
	c := &Client{ClientVersion: "5.13.2"}
	get := func(sessionKey string) (conv, acp string) {
		req, _ := http.NewRequest(http.MethodPost, "http://example.test/v2/chat/completions", nil)
		c.ChatHeaders(req, a, "", ChatMeta{ConversationRequestID: "req-1", SessionKey: sessionKey})
		return req.Header.Get("X-Conversation-ID"), req.Header.Get("acp-connection-id")
	}
	conv1, acp1 := get("sess-A")
	conv2, acp2 := get("sess-A")
	if conv1 != conv2 {
		t.Errorf("同会话 X-Conversation-ID 应稳定: %q != %q", conv1, conv2)
	}
	if acp1 != acp2 {
		t.Errorf("同会话 acp-connection-id 应稳定: %q != %q", acp1, acp2)
	}
	if !uuidV7HeaderRe.MatchString(conv1) {
		t.Errorf("X-Conversation-ID 非 UUIDv7 形态: %q", conv1)
	}
	if !uuidV7HeaderRe.MatchString(acp1) {
		t.Errorf("acp-connection-id 非 UUIDv7 形态: %q", acp1)
	}
	convB, acpB := get("sess-B")
	if convB == conv1 || acpB == acp1 {
		t.Errorf("不同会话应派生不同 ID: sess-A=(%s,%s) sess-B=(%s,%s)", conv1, acp1, convB, acpB)
	}
}

// TestBundledCLIVersionAlignment 只配 client_version=5.13.2 时，CLI 段必须自动对齐
// 该版本官方内置 CLI 2.185.0（不能再拼旧默认 2.161.0 暴露版本错配）。
func TestBundledCLIVersionAlignment(t *testing.T) {
	c := &Client{ClientVersion: "5.13.2"}
	if got := c.cliVersion(); got != "2.185.0" {
		t.Errorf("cliVersion=%q want 2.185.0", got)
	}
	if got := c.defaultWorkBuddyUAFor(&auth.Auth{}); got != "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0" {
		t.Errorf("UA=%q", got)
	}
	// 显式 cli_version 优先
	c2 := &Client{ClientVersion: "5.13.2", CliVersion: "2.199.9"}
	if got := c2.cliVersion(); got != "2.199.9" {
		t.Errorf("explicit cliVersion=%q want 2.199.9", got)
	}
	// 未知版本保持旧默认，不破坏既有测试契约
	c3 := &Client{ClientVersion: "6.0.0"}
	if got := c3.cliVersion(); got != defaultCliVersion {
		t.Errorf("unknown cliVersion=%q want %q", got, defaultCliVersion)
	}
}