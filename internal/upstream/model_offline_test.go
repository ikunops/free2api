package upstream

import (
	"net/http"
	"testing"
)

// offlineBody 2026-12-06 生产实测的上游原文（WorkBuddy 国际版，HTTP 400）。
const offlineBody = `{"code":11166,"msg":"model [gemini-4-argon] is offline since 2026-12-03 (replacement: gemini-3.5-flash)","requestId":"637ad2fb903118253404c5b668555760"}`

// TestIsModelOffline 11166「模型已下线」是模型维度的确定性答复（与账号无关）：只认
// 400/404 + 结构化 code 字段；requestId 等字段里的数字不当业务码。
func TestIsModelOffline(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"400 + 顶层 code（生产原文）", http.StatusBadRequest, offlineBody, true},
		{"404 同样算", http.StatusNotFound, offlineBody, true},
		{"error 子对象里的 code", http.StatusBadRequest, `{"error":{"code":"11166","message":"model [x] is offline"}}`, true},
		{"429 不算（限流语义）", http.StatusTooManyRequests, offlineBody, false},
		{"500 不算", http.StatusInternalServerError, offlineBody, false},
		{"11166 撞在 requestId 上不算", http.StatusBadRequest, `{"requestId":"11166","code":11102,"msg":"x"}`, false},
		{"其他业务码不算", http.StatusBadRequest, `{"code":11158,"msg":"model [x] is not allowed for user type [personal_free_user]"}`, false},
		{"空 body", http.StatusBadRequest, ``, false},
	}
	for _, c := range cases {
		if got := IsModelOffline(c.status, c.body); got != c.want {
			t.Errorf("%s: IsModelOffline(%d,%q)=%v want %v", c.name, c.status, c.body, got, c.want)
		}
	}
}

// TestClassify11166IsModelBlocked 11166 必须归 ErrModelBlocked（模型不在后端的确定性
// 答复）。修复前它落通用 4xx（ErrClient）：每次请求整池轮转、不标死，还把连败记到
// 健康账号上——用户对着一个已下线的模型重试几次，整批号就会被降权出池。
func TestClassify11166IsModelBlocked(t *testing.T) {
	if got := Classify(http.StatusBadRequest, offlineBody); got != ErrModelBlocked {
		t.Fatalf("Classify(400, 11166)=%v want ErrModelBlocked", got)
	}
	if !IsModelBlocked(http.StatusBadRequest, offlineBody) {
		t.Fatal("IsModelBlocked 应把 11166「模型已下线」算作模型不在后端")
	}
	// 11158 的归属不受影响（仍是「模型存在但账号类型无权」）。
	entitled := `{"code":11158,"msg":"model [gpt-6-sol] is not allowed for user type [personal_free_user]"}`
	if got := Classify(http.StatusBadRequest, entitled); got != ErrModelEntitlement {
		t.Fatalf("Classify(400, 11158)=%v want ErrModelEntitlement", got)
	}
	if IsModelOffline(http.StatusBadRequest, entitled) {
		t.Fatal("11158 不是「模型已下线」")
	}
}
