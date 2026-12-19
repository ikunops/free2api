package upstream

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"free2api/internal/auth"
)

// TestOpenCodeForceStream 锁定 opencode 出站体的唯一改写（与 zcode 同形）：只动
// stream 一个键，其余字段逐字保留。
func TestOpenCodeForceStream(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    map[string]any
		rawSame bool
	}{
		{
			name: "stream:false 改 true，其余字段保留",
			in:   `{"model":"glm-5.3-flash","stream":false,"temperature":0.7,"messages":[{"role":"user","content":"hi"}]}`,
			want: map[string]any{"stream": true, "model": "glm-5.3-flash", "temperature": 0.7},
		},
		{
			name: "无 stream 字段 → 注入 true",
			in:   `{"model":"kimi-k3","messages":[]}`,
			want: map[string]any{"stream": true, "model": "kimi-k3"},
		},
		{name: "已是流式 → 字节级原样", in: `{"model":"glm-5.3","stream":true,"messages":[]}`, rawSame: true},
		{name: "坏 JSON → 字节级原样", in: `{"model":`, rawSame: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := opencodeForceStream([]byte(c.in))
			if c.rawSame {
				if string(out) != c.in {
					t.Fatalf("want 原样 %q, got %q", c.in, string(out))
				}
				return
			}
			var obj map[string]any
			if err := json.Unmarshal(out, &obj); err != nil {
				t.Fatalf("出站体不是 JSON: %v (%s)", err, out)
			}
			for k, v := range c.want {
				if obj[k] != v {
					t.Errorf("%s = %#v, want %#v（出站体=%s）", k, obj[k], v, out)
				}
			}
		})
	}
}

// TestOpenCodeChatHeadersAndStream opencode 出站端到端（httptest）：路径 = base +
// /chat/completions、Bearer 鉴权、x-opencode-session 必须存在（缺它上游按裸第三方
// 客户端处理）、stream 被强制 true，且不掺 workbuddy 专有头。
func TestOpenCodeChatHeadersAndStream(t *testing.T) {
	var gotPath, gotAuth, gotSession, gotUA, gotBody string
	var gotHdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), string(b)
		gotSession, gotUA = r.Header.Get("x-opencode-session"), r.Header.Get("User-Agent")
		gotHdr = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{HTTP: &http.Client{}, ChatBaseOpenCode: srv.URL}
	a := &auth.Auth{UID: "oc1", AccessToken: "sk-test-key"}
	a.SetProducer(ProducerOpenCode)

	body := []byte(`{"model":"glm-5.3-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	rc, status, _, err := c.ChatStreamContext(context.Background(), a, body, "", ChatMeta{})
	if err != nil {
		t.Fatalf("ChatStreamContext: %v", err)
	}
	if status != 200 {
		t.Fatalf("status = %d, want 200", status)
	}
	rc.Close()

	if gotPath != "/chat/completions" {
		t.Errorf("路径 = %q, want /chat/completions", gotPath)
	}
	if gotAuth != "Bearer sk-test-key" {
		t.Errorf("Authorization = %q, want Bearer sk-test-key", gotAuth)
	}
	if !strings.HasPrefix(gotSession, "ses_") {
		t.Errorf("x-opencode-session = %q, want ses_ 前缀（缺它上游按裸第三方客户端处理）", gotSession)
	}
	if !strings.Contains(gotUA, "opencode/") {
		t.Errorf("User-Agent = %q, want 含 opencode/（Cloudflare 会拦默认 Go UA）", gotUA)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(gotBody), &sent); err != nil {
		t.Fatalf("出站 body 不是 JSON: %v", err)
	}
	if sent["stream"] != true {
		t.Errorf("出站 stream = %#v, want true", sent["stream"])
	}
	for _, h := range []string{"X-Enterprise-Id", "X-Domain", "X-Device-Token"} {
		if v := gotHdr.Get(h); v != "" {
			t.Errorf("workbuddy 专有头 %s = %q 不该出现在 opencode 请求上", h, v)
		}
	}
}

// TestOpenCodeSessionIDFormat 会话 id 的**字面形态**是免费层的承重闸门：
// 上游只放行 "ses_" + 恰好 26 位小写十六进制（见 opencode.go 文件头闸门 1）。
// 长度/大小写/字符集任一不符 → 免费层全池 403 FreeTierError，而付费模型照常，
// 极难排查。这里把形态钉死，改派生长度会立刻红。
func TestOpenCodeSessionIDFormat(t *testing.T) {
	re := regexp.MustCompile(`^ses_[0-9a-f]{26}$`)
	cases := []*auth.Auth{
		{UID: "oc1", AccessToken: "sk-key-one"},
		{UID: "oc2", AccessToken: "sk-key-two"},
		{UID: "u", AccessToken: ""},
	}
	for _, a := range cases {
		a.SetProducer(ProducerOpenCode)
		got := opencodeSessionID(a)
		if !re.MatchString(got) {
			t.Errorf("opencodeSessionID = %q, want 匹配 ^ses_[0-9a-f]{26}$（免费层闸门）", got)
		}
	}
}

// TestOpenCodeSessionIDStableAndNotLeaky 会话 id 必须同账号稳定、且不含凭据原文
// （值会出现在上游日志里，泄露 key 不可接受）。
func TestOpenCodeSessionIDStableAndNotLeaky(t *testing.T) {
	a := &auth.Auth{UID: "oc1", AccessToken: "sk-super-secret-key-value"}
	a.SetProducer(ProducerOpenCode)
	s1, s2 := opencodeSessionID(a), opencodeSessionID(a)
	if s1 != s2 {
		t.Errorf("同账号两次派生不一致: %q vs %q", s1, s2)
	}
	if strings.Contains(s1, "super-secret") {
		t.Errorf("会话 id 泄露了凭据原文: %q", s1)
	}
	b := &auth.Auth{UID: "oc1", AccessToken: "sk-another-key"}
	b.SetProducer(ProducerOpenCode)
	if opencodeSessionID(b) == s1 {
		t.Errorf("不同凭据派生出了同一个会话 id")
	}
}

// TestOpenCodeClassify 错误分类口径：401/Invalid credential → 会话失效；
// 免费层门禁与模型不可用 → 池级死模型（换号无意义）；其余回落通用 Classify。
func TestOpenCodeClassify(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   ErrKind
	}{
		// 账号级：真的坏凭据（本机实测：整枚无效 key 打任何模型都是这条文案）。
		{401, `{"type":"error","error":{"type":"AuthError","message":"Invalid API key."}}`, ErrSessionDead},
		{401, `{"error":{"type":"server_error","message":"Upstream request failed: Invalid credential"}}`, ErrSessionDead},
		// 模型级：同一枚**有效** key，打某些模型会被上游替模型供应商报 401
		// （本机实测 gpt-5.4-mini / gpt-6-astra 都是这条）。以前归 ErrSessionDead，
		// 结果号池轮转撞几个这种模型就把好号禁用了——必须归 ErrModelBlocked。
		{401, `{"error":{"message":"Incorrect API key provided: zen. You can find your API key at https://platform.openai.com/account/api-keys.","type":"invalid_request_error","param":null,"code":"invalid_api_key"}}`, ErrModelBlocked},
		{403, `{"type":"error","error":{"type":"FreeTierError","message":"OpenCode's free tier can only be used from within OpenCode"}}`, ErrModelBlocked},
		{400, `{"error":{"type":"server_error","message":"Upstream request failed: Model is unavailable."}}`, ErrModelBlocked},
		{400, `{"error":{"message":"ModelProtocolUnsupported"}}`, ErrModelBlocked},
		{200, `{}`, ErrNone},
	}
	for _, c := range cases {
		if got := classifyOpenCode(c.status, c.body); got != c.want {
			t.Errorf("classifyOpenCode(%d, %s) = %v, want %v", c.status, c.body, got, c.want)
		}
	}
}

// TestOpenCodeInjectFreeTools 出站补占位工具：免费层闸门要求 tools 里含
// opencode 内置工具名（2026-09-30 实测闸门需 bash+read，这里按参考实现补全 5 个，
// 见文件头）。补的规则：
//   - 缺哪个 core 工具就补哪个，已有的同名工具原样保留、不重复；
//   - 客户端本来有 tools → tool_choice 原样透传；完全没 tools → 置 tool_choice=none；
//   - 已含全部 5 个时字节级原样返回（不重排、不动其它字段）。
func TestOpenCodeInjectFreeTools(t *testing.T) {
	toolsOf := func(body []byte) map[string]any {
		var obj map[string]any
		if err := json.Unmarshal(body, &obj); err != nil {
			t.Fatalf("出站体不是 JSON: %v (%s)", err, body)
		}
		return obj
	}
	namesOf := func(obj map[string]any) map[string]bool {
		out := map[string]bool{}
		arr, _ := obj["tools"].([]any)
		for _, x := range arr {
			tm, _ := x.(map[string]any)
			fn, _ := tm["function"].(map[string]any)
			if n, ok := fn["name"].(string); ok {
				out[n] = true
			}
		}
		return out
	}

	t.Run("无 tools 时补 bash+read 且 tool_choice=none", func(t *testing.T) {
		obj := toolsOf(opencodeInjectFreeTools([]byte(`{"model":"big-pickle","messages":[]}`)))
		names := namesOf(obj)
		for _, n := range opencodeFreeToolNameList {
			if !names[n] {
				t.Fatalf("tools 未补齐 %q: %#v", n, obj["tools"])
			}
		}
		if obj["tool_choice"] != "none" {
			t.Errorf("tool_choice = %#v, want none", obj["tool_choice"])
		}
	})

	t.Run("只带其中一个时补全其余，tool_choice 原样", func(t *testing.T) {
		in := `{"model":"big-pickle","tools":[{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],"tool_choice":"auto"}`
		obj := toolsOf(opencodeInjectFreeTools([]byte(in)))
		names := namesOf(obj)
		for _, n := range opencodeFreeToolNameList {
			if !names[n] {
				t.Fatalf("tools 未补齐 %q: %#v", n, obj["tools"])
			}
		}
		if obj["tool_choice"] != "auto" {
			t.Errorf("tool_choice = %#v, want auto（客户端带了 tools 就原样透传）", obj["tool_choice"])
		}
	})

	t.Run("已含全部 core 工具时字节级原样", func(t *testing.T) {
		in := `{"model":"big-pickle","tools":[{"type":"function","function":{"name":"read"}},{"type":"function","function":{"name":"bash"}},{"type":"function","function":{"name":"edit"}},{"type":"function","function":{"name":"glob"}},{"type":"function","function":{"name":"grep"}}],"tool_choice":"auto"}`
		out := opencodeInjectFreeTools([]byte(in))
		if string(out) != in {
			t.Errorf("应原样返回，得到 %s", out)
		}
	})

	t.Run("坏 JSON 字节级原样", func(t *testing.T) {
		in := `{"model":`
		if string(opencodeInjectFreeTools([]byte(in))) != in {
			t.Errorf("坏 JSON 应原样返回")
		}
	})
}

// TestOpenCodeFreeTierFilter 免费层判定："-free" 后缀与 big-pickle 都要被剔，
// 付费模型不能被误剔。
func TestOpenCodeFreeTierFilter(t *testing.T) {
	free := []string{"big-pickle", "mimo-v2.5-free", "x-preview-f-free", "LING-3.0-FLASH-FREE"}
	paid := []string{"glm-5.3-flash", "deepseek-v4.1-flash", "kimi-k3", "minimax-m3", "freeform-model", "freed"}
	for _, id := range free {
		if !isOpenCodeFreeTierModel(id) {
			t.Errorf("isOpenCodeFreeTierModel(%q) = false, want true", id)
		}
	}
	for _, id := range paid {
		if isOpenCodeFreeTierModel(id) {
			t.Errorf("isOpenCodeFreeTierModel(%q) = true, want false", id)
		}
	}
}

// TestOpenCodeFetchModelsKeepsAll FetchOpenCodeModels 解析 Zen /models 的
// {"object":"list","data":[...]} 形态，并**保留免费层**（2026-09-30 起免费层可直连，
// 见文件头更正：出站补 bash/read 占位工具即可）。
func TestOpenCodeFetchModelsKeepsAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("路径 = %q, want /models", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-test-key" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if !strings.Contains(r.Header.Get("User-Agent"), "opencode/") {
			t.Errorf("UA = %q", r.Header.Get("User-Agent"))
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[`+
			`{"id":"big-pickle","object":"model","owned_by":"opencode"},`+
			`{"id":"mimo-v2.5-free","object":"model","owned_by":"opencode"},`+
			`{"id":"glm-5.3-flash","object":"model","owned_by":"opencode"},`+
			`{"id":"kimi-k3","object":"model","owned_by":"opencode"}]}`)
	}))
	defer srv.Close()

	c := &Client{HTTP: &http.Client{}, ChatBaseOpenCode: srv.URL}
	a := &auth.Auth{UID: "oc1", AccessToken: "sk-test-key"}
	a.SetProducer(ProducerOpenCode)

	infos, err := c.FetchOpenCodeModels(context.Background(), a)
	if err != nil {
		t.Fatalf("FetchOpenCodeModels: %v", err)
	}
	got := make([]string, 0, len(infos))
	for _, m := range infos {
		got = append(got, m.ID)
	}
	want := []string{"big-pickle", "mimo-v2.5-free", "glm-5.3-flash", "kimi-k3"}
	if len(got) != len(want) {
		t.Fatalf("infos = %v, want %v（免费层必须保留）", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("infos[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestOpenCodeUpstreamBasePriority 凭据自带 upstream_base 优先于 Client 覆盖
// （「用户自己选 url」的落点），缺省回落 zen 直连 base。
// TestOpenCodeFetchModelsParsesDynamicCapabilities 上游目录若返回上下文/输出/
// 多模态/工具/推理同义字段，必须动态写入 ModelInfo；不得靠模型名白名单。
func TestOpenCodeFetchModelsParsesDynamicCapabilities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[
			{"id":"future-vision-free","limit":{"context":200000,"output":32000},
			 "architecture":{"input_modalities":["text","image"]},"supports_tool_call":true,
			 "supports_reasoning":true},
			{"id":"future-camel-free","maxInputTokens":1048576,"maxOutputTokens":65536,
			 "supportsImages":true,"supportsToolCall":true,"supportsReasoning":true},
			{"id":"future-openrouter-free","context_length":262144,"top_provider":{"context_length":131072,
			 "max_completion_tokens":8192},"tools":true,"reasoning":true}
		]}`)
	}))
	defer srv.Close()

	c := &Client{HTTP: &http.Client{}, ChatBaseOpenCode: srv.URL}
	a := &auth.Auth{UID: "oc-dyn", AccessToken: "sk-dyn"}
	a.SetProducer(ProducerOpenCode)
	infos, err := c.FetchOpenCodeModels(context.Background(), a)
	if err != nil {
		t.Fatalf("FetchOpenCodeModels: %v", err)
	}
	if len(infos) != 3 {
		t.Fatalf("infos=%+v", infos)
	}
	if infos[0].ContextWindow != 200000 || infos[0].MaxTokens != 32000 ||
		!infos[0].SupportsImages || !infos[0].SupportsToolCall || !infos[0].SupportsReasoning {
		t.Errorf("limit/architecture capabilities not parsed: %+v", infos[0])
	}
	if infos[1].ContextWindow != 1048576 || infos[1].MaxTokens != 65536 ||
		!infos[1].SupportsImages || !infos[1].SupportsToolCall || !infos[1].SupportsReasoning {
		t.Errorf("camel-case capabilities not parsed: %+v", infos[1])
	}
	if infos[2].ContextWindow != 262144 || infos[2].MaxTokens != 8192 ||
		!infos[2].SupportsToolCall || !infos[2].SupportsReasoning {
		t.Errorf("OpenRouter-shaped capabilities not parsed: %+v", infos[2])
	}
}

func TestOpenCodeUpstreamBasePriority(t *testing.T) {
	c := &Client{ChatBaseOpenCode: "https://client-override.example/zen/v1"}
	a := &auth.Auth{UID: "oc1", AccessToken: "k"}
	a.SetProducer(ProducerOpenCode)
	a.SetUpstreamBase("https://from-credential.example/zen/v1/")
	if got := c.opencodeBase(a); got != "https://from-credential.example/zen/v1" {
		t.Errorf("opencodeBase = %q, want 凭据自带（且剥掉尾斜杠）", got)
	}

	b := &auth.Auth{UID: "oc2", AccessToken: "k"}
	b.SetProducer(ProducerOpenCode)
	if got := c.opencodeBase(b); got != "https://client-override.example/zen/v1" {
		t.Errorf("opencodeBase = %q, want Client 覆盖", got)
	}

	empty := &Client{}
	d := &auth.Auth{UID: "oc3", AccessToken: "k"}
	d.SetProducer(ProducerOpenCode)
	if got := empty.opencodeBase(d); !strings.Contains(got, "opencode.ai") {
		t.Errorf("opencodeBase = %q, want 内置缺省 zen base", got)
	}
}

// TestOpenCodeInjectEnvBlock 免费层 env 闸门（2026-12-16 升级）：出站体必须带
// <env>…</env>（含 Working directory 行）。三种形态：无 system 头插、string system
// 前置拼接、分片数组 content 头插 text 分片；坏 JSON 原样返回。
func TestOpenCodeInjectEnvBlock(t *testing.T) {
	// 无 system：头插一条。
	b := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	out := opencodeInjectEnvBlock(b)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d, want 2（头插一条 system）", len(msgs))
	}
	first := msgs[0].(map[string]any)
	if first["role"] != "system" || !strings.Contains(first["content"].(string), "<env>") ||
		!strings.Contains(first["content"].(string), "Working directory:") {
		t.Errorf("first message = %v, want <env> system 块", first)
	}

	// string system：前置拼接、原文保留、消息数不变。
	b2 := []byte(`{"model":"m","messages":[{"role":"system","content":"orig"},{"role":"user","content":"hi"}]}`)
	out2 := opencodeInjectEnvBlock(b2)
	var obj2 map[string]any
	json.Unmarshal(out2, &obj2)
	msgs2 := obj2["messages"].([]any)
	if len(msgs2) != 2 {
		t.Fatalf("messages len = %d, want 2（拼接不增条数）", len(msgs2))
	}
	c2 := msgs2[0].(map[string]any)["content"].(string)
	if !strings.HasPrefix(c2, "<env>") || !strings.Contains(c2, "orig") {
		t.Errorf("system content = %q, want env 前置 + orig 保留", c2)
	}

	// 坏 JSON：原样返回。
	bad := []byte(`{not-json`)
	if got := opencodeInjectEnvBlock(bad); string(got) != string(bad) {
		t.Errorf("bad json mutated: %q", got)
	}
}

// TestOpenCodeSessionPool 验证会话池基本行为：Add/Pick/MarkDead 生命周期与
// 派生值隔离（Pick 空池返回空串，绝不把派生值当真 id）。
func TestOpenCodeSessionPool(t *testing.T) {
	p := newOpenCodeSessionPool("") // 不落盘
	key := "sk-test-key"
	if got := p.Pick(key); got != "" {
		t.Errorf("empty pool Pick = %q, want 空串", got)
	}
	if !p.Add(key, "ses_d834fd1bcffeKg4d353v6MFKVd") {
		t.Fatal("Add real id = false, want true")
	}
	if got := p.Pick(key); got != "ses_d834fd1bcffeKg4d353v6MFKVd" {
		t.Errorf("Pick = %q", got)
	}
	// 形态校验：非法 id 拒收。
	if p.Add(key, "not-a-session") {
		t.Error("Add invalid id = true, want false")
	}
	// 另一把 key 的桶是隔离的。
	if p.Pick("sk-other-key") != "" {
		t.Error("other key bucket should be empty")
	}
	// MarkDead 后 Pick 回落空。
	p.MarkDead(key, "ses_d834fd1bcffeKg4d353v6MFKVd")
	if got := p.Pick(key); got != "" {
		t.Errorf("Pick after MarkDead = %q, want 空", got)
	}
}

// TestOpenCodeOutboundSessionPrefersReal 出站会话选择：池里有真实 id 用真实 id；
// 池空回落派生值（免费层 429 走冷却，付费层可用）。
func TestOpenCodeOutboundSessionPrefersReal(t *testing.T) {
	a := &auth.Auth{UID: "oc-real", AccessToken: "sk-pool-test-key"}
	a.SetProducer(ProducerOpenCode)
	derived := opencodeSessionID(a)
	// 池空 → 派生值。
	if got := opencodeOutboundSession(a); got != derived {
		t.Errorf("empty pool outbound = %q, want derived %q", got, derived)
	}
	// 放入真实 id → 用真实 id。
	opencodeSessionsPool.Add("sk-pool-test-key", "ses_aaaabbbbccccddddeeeeffff")
	if got := opencodeOutboundSession(a); got == derived || !strings.HasPrefix(got, "ses_") {
		t.Errorf("outbound = %q, want 池中真实 id（derived=%q）", got, derived)
	}
	// 清理（单例池，测试间互扰防护）。
	opencodeSessionsPool.MarkDead("sk-pool-test-key", "ses_aaaabbbbccccddddeeeeffff")
}

// TestOpenCodeSessionPoolCoolingRotation 钉住「额度按 session 计」的轮换语义：
// Cool 冷却后 Pick 换下一个；全冷却回落最早到期；Touch 清冷却。
func TestOpenCodeSessionPoolCoolingRotation(t *testing.T) {
	p := newOpenCodeSessionPool("")
	key := "sk-cool-test"
	a := "ses_aaaabbbbccccddddeeeeffff"
	b := "ses_bbbbccccddddeeeeffffaaaa"
	p.Add(key, a)
	p.Add(key, b)
	p.Touch(key, a) // a 最近确认可用
	if got := p.Pick(key); got != a {
		t.Fatalf("pick = %q, want %q", got, a)
	}
	p.Cool(key, a, time.Now().Add(time.Hour))
	if got := p.Pick(key); got != b {
		t.Fatalf("pick after cool(a) = %q, want %q", got, b)
	}
	p.Cool(key, b, time.Now().Add(30*time.Minute))
	if got := p.Pick(key); got != b {
		t.Fatalf("all cooling fallback = %q, want earliest cooling %q", got, b)
	}
	p.Touch(key, a) // 成功清冷却
	if got := p.Pick(key); got != a {
		t.Fatalf("pick after touch(a) = %q, want %q", got, a)
	}
}
