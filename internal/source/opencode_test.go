package source

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestImportOpenCodeAddsEachKeyAsOwnAccount 回归：auth.json 重新登录换 key 后，
// 旧 key 仍留在池里（各自独立额度），新 key 追加成独立 uid，同 key 重复导入幂等。
func TestImportOpenCodeAddsEachKeyAsOwnAccount(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "auth.json")
	authDir := filepath.Join(dir, "auths")
	write := func(key string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"opencode": map[string]string{"type": "api", "key": key},
		})
		if err := os.WriteFile(src, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("oc_sk_old")
	res, err := ImportOpenCodeAs(src, authDir, []string{"opencode"}, ImportOptions{})
	if err != nil || len(res.Imported) != 1 {
		t.Fatalf("first import: res=%+v err=%v", res, err)
	}
	oldUID := OpenCodeKeyUID("oc_sk_old")
	if res.Imported[0] != oldUID {
		t.Fatalf("uid = %q, want %q", res.Imported[0], oldUID)
	}

	write("oc_sk_new")
	res, err = ImportOpenCodeAs(src, authDir, []string{"opencode"}, ImportOptions{})
	if err != nil || len(res.Imported) != 1 || len(res.Skipped) != 0 {
		t.Fatalf("new key must add independent account: res=%+v err=%v", res, err)
	}
	newUID := OpenCodeKeyUID("oc_sk_new")
	if res.Imported[0] != newUID || newUID == oldUID {
		t.Fatalf("new uid = %q, old = %q", res.Imported[0], oldUID)
	}
	// 两把 key 的文件必须同时存在。
	for _, tc := range []struct{ uid, key string }{{oldUID, "oc_sk_old"}, {newUID, "oc_sk_new"}} {
		raw, err := os.ReadFile(filepath.Join(authDir, AuthFileName(tc.uid)))
		if err != nil {
			t.Fatalf("missing %s: %v", tc.uid, err)
		}
		var got Flat
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.AccessToken != tc.key || got.Producer != ProducerOpenCode {
			t.Fatalf("file %s = %+v", tc.uid, got)
		}
	}

	// 同 key 再导入两遍：都按 token 去重跳过。
	res, err = ImportOpenCodeAs(src, authDir, []string{"opencode"}, ImportOptions{})
	if err != nil || len(res.Skipped) != 1 || len(res.Imported) != 0 {
		t.Fatalf("same key must stay idempotent: res=%+v err=%v", res, err)
	}

	// 多 key 批量导入追加第三把。
	res, err = ImportOpenCodeKeysAs(authDir, ParseOpenCodeKeys("# 注释\noc_sk_new\noc_sk_third\noc_sk_third\n"), ImportOptions{})
	if err != nil || len(res.Imported) != 1 || len(res.Skipped) != 1 {
		t.Fatalf("batch import: res=%+v err=%v", res, err)
	}
	if res.Imported[0] != OpenCodeKeyUID("oc_sk_third") {
		t.Fatalf("batch uid = %v", res.Imported)
	}
}

// TestListOpenCodeKeyAccountsDedupAndLegacyUID 自动同步要同时吃 auth.json 与多 key 文件，
// 同 key 去重；已入库在历史 opencode-opencode 文件里的 key 沿用老 uid，避免重复账号。
func TestListOpenCodeKeyAccountsDedupAndLegacyUID(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auths")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := Flat{AccessToken: "oc_sk_old", Domain: OpenCodeZenBase, UID: OpenCodeUID(OpenCodeZenProvider), Producer: ProducerOpenCode, UpstreamBase: OpenCodeZenBase}
	raw, _ := json.Marshal(legacy)
	if err := os.WriteFile(filepath.Join(authDir, AuthFileName(legacy.UID)), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(dir, "auth.json")
	raw, _ = json.Marshal(map[string]any{
		"opencode": map[string]string{"type": "api", "key": "oc_sk_new"},
	})
	if err := os.WriteFile(authPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	keysPath := filepath.Join(dir, "opencode-keys.txt")
	if err := os.WriteFile(keysPath, []byte("# keys\noc_sk_new\noc_sk_old\noc_sk_extra\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ListOpenCodeKeyAccounts(authPath, keysPath, authDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 unique keys, got %+v", got)
	}
	byKey := map[string]string{}
	for _, a := range got {
		byKey[a.Key] = a.UID
	}
	if byKey["oc_sk_old"] != OpenCodeUID(OpenCodeZenProvider) {
		t.Fatalf("legacy key must keep legacy uid, got %q", byKey["oc_sk_old"])
	}
	if byKey["oc_sk_new"] != OpenCodeKeyUID("oc_sk_new") || byKey["oc_sk_extra"] != OpenCodeKeyUID("oc_sk_extra") {
		t.Fatalf("new keys should hash-uid: %+v", byKey)
	}
}

func TestParseOpenCodeKeysJSON(t *testing.T) {
	got := ParseOpenCodeKeys(`["oc_sk_a", {"key":"oc_sk_b"}, "oc_sk_a"]`)
	if len(got) != 2 || got[0] != "oc_sk_a" || got[1] != "oc_sk_b" {
		t.Fatalf("got %v", got)
	}
}