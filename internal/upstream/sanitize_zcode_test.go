package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestZCodeRequestSanitized ZCode 的 system 身份句 + 工具描述里的 ZCode 文案必须清除，
// 但 user/tool 内容里的真实工作区路径（.zcode / zcode-workspace）不能动。
func TestZCodeRequestSanitized(t *testing.T) {
	body := []byte(`{
		"model":"glm-5.2",
		"messages":[
			{"role":"system","content":"You are ZCode, an interactive agent\nFollow repository instructions."},
			{"role":"user","content":"open H:\\zcode-workspace\\.zcode\\cli\\skills"}
		],
		"tools":[
			{"type":"function","function":{"name":"read_file","description":"Read files in ZCode workspace; ZCode's video input limit is 5MB","parameters":{"type":"object"}}}
		]
	}`)
	out := PrepareBodyOpt(body, true)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	raw, _ := json.Marshal(obj)
	s := string(raw)
	if strings.Contains(strings.ToLower(s), "you are zcode") {
		t.Errorf("system 仍残留 ZCode 身份声明: %s", s)
	}
	if strings.Contains(strings.ToLower(s), "read files in zcode") {
		t.Errorf("tool description 仍残留 ZCode 文案: %s", s)
	}
	if !strings.Contains(s, "Follow repository instructions.") {
		t.Errorf("system 非身份说明应保留: %s", s)
	}
	if !strings.Contains(s, `H:\\zcode-workspace\\.zcode\\cli\\skills`) {
		t.Errorf("user 工作区路径不得改写: %s", s)
	}
	// tools[i].function.description 应被剥掉，但 name/parameters 保留。
	msgs := obj["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("system 消息应保留但去掉身份句, len=%d", len(msgs))
	}
	sys, _ := msgs[0].(map[string]any)
	if c, _ := sys["content"].(string); !strings.HasPrefix(c, "Follow repository instructions.") {
		t.Errorf("system content=%q", c)
	}
	tools := obj["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if _, ok := fn["description"]; ok {
		t.Errorf("tool description 应剥离: %v", fn)
	}
	if fn["name"] != "read_file" {
		t.Errorf("tool name 不得丢失: %v", fn)
	}
}

// TestZCodeMarkerNotTriggeredByUserContent 只有 user 文本提到 zcode 不是 ZCode 客户端，
// 不应剥离普通请求的工具描述。
func TestZCodeMarkerNotTriggeredByUserContent(t *testing.T) {
	body := []byte(`{
		"model":"glm-5.2",
		"messages":[{"role":"user","content":"what is you are zcode? check H:\\zcode-workspace"}],
		"tools":[{"type":"function","function":{"name":"read_file","description":"Read a file","parameters":{"type":"object"}}}]
	}`)
	out := PrepareBodyOpt(body, true)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("user 消息不应被删, len=%d", len(msgs))
	}
	fn := obj["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["description"] != "Read a file" {
		t.Errorf("普通请求工具描述不应被剥离: %v", fn)
	}
}