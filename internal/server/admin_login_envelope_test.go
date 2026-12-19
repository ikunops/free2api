package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestLoginDoJSONUnwrapsEnvelope 回归：上游 token 端点未登录返回 HTTP 200 + code=11217、
// 登录完成返回 {code:0,data:{accessToken...}}；loginDoJSON 必须按信封解包，
// 否则完成态会被解析成空 token，前端永远停在等待登录。
func TestLoginDoJSONUnwrapsEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/pending":
			_, _ = w.Write([]byte(`{"code":11217,"msg":"login ing...","requestId":"r1","data":null}`))
		case "/ok":
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"accessToken":"at","refreshToken":"rt","expiresIn":3600,"domain":"d"}}`))
		case "/top":
			_, _ = w.Write([]byte(`{"accessToken":"top-at","expiresIn":10}`))
		case "/state":
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"s1","authUrl":"https://example.com/auth"}}`))
		}
	}))
	defer srv.Close()
	client := srv.Client()
	origin := "https://www.codebuddy.cn"

	_, _, err := loginDoJSON(client, http.MethodGet, srv.URL+"/pending", origin, nil, nil)
	var apiErr *loginAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != 11217 {
		t.Fatalf("pending should be loginAPIError 11217, got %v", err)
	}

	data, _, err := loginDoJSON(client, http.MethodGet, srv.URL+"/ok", origin, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int64  `json:"expiresIn"`
	}
	if err := json.Unmarshal(data, &tok); err != nil || tok.AccessToken != "at" || tok.ExpiresIn != 3600 {
		t.Fatalf("unwrapped token = %s err=%v", data, err)
	}

	data, _, err = loginDoJSON(client, http.MethodGet, srv.URL+"/state", origin, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(data, &st); err != nil || st.State != "s1" || st.AuthURL != "https://example.com/auth" {
		t.Fatalf("unwrapped state = %s err=%v", data, err)
	}

	// 兼容没有 code 字段的顶层 JSON。
	data, _, err = loginDoJSON(client, http.MethodGet, srv.URL+"/top", origin, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var top struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(data, &top); err != nil || top.AccessToken != "top-at" {
		t.Fatalf("top-level json = %s err=%v", data, err)
	}
}