package source

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestImportExternalSourceMarksBorrowedOwnerAndUpdatesChangedToken(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "accounts.json")
	authDir := filepath.Join(dir, "auths")
	write := func(at, rt string) {
		raw, _ := json.Marshal([]map[string]any{{
			"uid": "uid-1", "nickname": "测试号", "access_token": at, "refresh_token": rt,
			"expiresAt": 2000000000000, "domain": "www.codebuddy.cn", "variant": "cn",
		}})
		if err := os.WriteFile(ledger, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("at1", "rt1")
	res, err := ImportWBSwitchAs(ledger, authDir, nil, ImportOptions{Method: MethodSwitch, Owner: "wb-switch"})
	if err != nil || len(res.Imported) != 1 {
		t.Fatalf("first import: %+v err=%v", res, err)
	}
	fp := filepath.Join(authDir, AuthFileName("uid-1"))
	read := func() Flat {
		raw, err := os.ReadFile(fp)
		if err != nil {
			t.Fatal(err)
		}
		var f Flat
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := read()
	if f.CredentialOwner != "wb-switch" || f.AccessToken != "at1" || f.RefreshToken != "rt1" {
		t.Fatalf("owner/token wrong: %+v", f)
	}
	// 同一令牌重复导入：跳过，不重复写盘
	res, _ = ImportWBSwitchAs(ledger, authDir, nil, ImportOptions{Method: MethodSwitch, Owner: "wb-switch"})
	if len(res.Skipped) != 1 || len(res.Imported) != 0 {
		t.Fatalf("same token should skip: %+v", res)
	}
	// 源端换了新令牌：覆盖副本，owner 保持 wb-switch，永不转成 f2a 自有
	write("at2", "rt2")
	res, err = ImportWBSwitchAs(ledger, authDir, nil, ImportOptions{Method: MethodSwitch, Owner: "wb-switch"})
	if err != nil || len(res.Imported) != 1 {
		t.Fatalf("changed token should update: %+v err=%v", res, err)
	}
	f = read()
	if f.CredentialOwner != "wb-switch" || f.AccessToken != "at2" || f.RefreshToken != "rt2" {
		t.Fatalf("updated owner/token wrong: %+v", f)
	}
}
