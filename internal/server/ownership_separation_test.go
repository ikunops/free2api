package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"free2api/internal/auth"
	"free2api/internal/source"
)

func TestActiveLedgerWinsOverF2AOwnerMarker(t *testing.T) {
	dir := t.TempDir()
	ledger := func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "u1", AccessToken: "wbs-tok", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}}, time.Now(), nil
	}

	own := &auth.Auth{UID: "u1", AccessToken: "f2a-tok", Domain: "www.codebuddy.cn", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	own.SetCredentialOwner("f2a")
	hOwn := NewHandler(Config{Pool: testPoolWith(own), WBLedgerPath: filepath.Join(dir, "none.json")})
	hOwn.owner = newOwnerResolver(ledger)
	if got := hOwn.refreshOwnerOf("u1"); got != ownerExternal {
		t.Fatalf("活跃账本内 UID 即使 auth 标了 f2a 也必须 owner=external（单写者），得 %q", got)
	}

	borrowed := &auth.Auth{UID: "u2", AccessToken: "wbs-tok", Domain: "www.codebuddy.cn", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	borrowed.SetCredentialOwner("wb-switch")
	hBorrow := NewHandler(Config{Pool: testPoolWith(borrowed), WBLedgerPath: filepath.Join(dir, "none.json")})
	hBorrow.owner = newOwnerResolver(ledger)
	if got := hBorrow.refreshOwnerOf("u2"); got != ownerExternal {
		t.Fatalf("wb-switch 借用号应 owner=external（永不由 F2A 刷新），得 %q", got)
	}

	// 无活跃账本也不能自动变成 Writer：没有本机登录/接管写入的 ownership 记录 → 只读。
	absent := func() ([]autosyncAccount, time.Time, error) { return nil, time.Time{}, nil }
	hFree := NewHandler(Config{Pool: testPoolWith(own), WBLedgerPath: filepath.Join(dir, "none.json")})
	hFree.owner = newOwnerResolver(absent)
	if got := hFree.refreshOwnerOf("u1"); got != ownerExternal {
		t.Fatalf("无 ownership 记录时旧 f2a 标记/拷贝凭证应只读，得 %q", got)
	}
	// 只有显式本机新登录（ClaimFreshLogin）写入 owner=f2a + 本机 instance + epoch 后才是 Writer。
	epoch, err := hFree.ownership.ClaimFreshLogin("u1", "f2a-tok", "f2a-rt", time.Now().Add(24*time.Hour).Unix())
	if err != nil {
		t.Fatalf("fresh login claim: %v", err)
	}
	own.SetOwnership(hFree.ownership.InstanceID(), epoch)
	if got := hFree.refreshOwnerOf("u1"); got != ownerFree {
		t.Fatalf("本机全新登录认领后应由 F2A 刷新，得 %q", got)
	}
}

func TestAutosyncWBSwitchOverridesF2AOwnedSameUID(t *testing.T) {
	dir := t.TempDir()
	own := &auth.Auth{UID: "u1", AccessToken: "f2a-tok", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	own.SetCredentialOwner("f2a")
	p := testPoolWith(own)
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "wbs-new")})
	r := newAutosyncRunner(h, 0)
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "wbs-new", RefreshToken: "wbs-rt", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 1 {
		t.Fatalf("written=%d skipped=%d，活跃账本应覆盖同 UID 的 f2a 副本（单一权威）", r.written, r.skipped)
	}
	p.RescanAuthDir(dir)
	if got := p.AuthByUID("u1").AccessTokenValue(); got != "wbs-new" {
		t.Fatalf("池内凭证应更新为账本权威令牌：%q", got)
	}
	if got := p.AuthByUID("u1").CredentialOwner(); got != "wb-switch" {
		t.Fatalf("覆盖后应标 wb-switch 借用，得 %q", got)
	}
}

func TestAutosyncDesktopSkipsBorrowedCredential(t *testing.T) {
	dir := t.TempDir()
	borrowed := &auth.Auth{UID: "u1", AccessToken: "wbs-tok", Domain: "www.codebuddy.cn", ExpiresAt: 1000000000}
	borrowed.SetCredentialOwner("wb-switch")
	p := testPoolWith(borrowed)
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "desk-new")})
	h.owner = newOwnerResolver(func() ([]autosyncAccount, time.Time, error) {
		return []autosyncAccount{{UID: "u1", AccessToken: "wbs-tok", ExpiresAt: 1000000000}}, time.Now(), nil
	})
	r := newAutosyncRunner(h, 0)
	r.syncOne("workbuddy-desktop", autosyncAccount{
		UID: "u1", AccessToken: "desk-new", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	if r.written != 0 || r.skipped != 1 {
		t.Fatalf("written=%d skipped=%d，桌面端快照不得覆盖账本借用凭证", r.written, r.skipped)
	}
	if got := p.AuthByUID("u1").AccessTokenValue(); got != "wbs-tok" {
		t.Fatalf("借用凭证被桌面端覆盖：%q", got)
	}
}

func TestAutosyncMarksBorrowedCredentialOwner(t *testing.T) {
	dir := t.TempDir()
	legacy := &auth.Auth{UID: "u1", AccessToken: "wbs-tok", Domain: "www.codebuddy.cn", ExpiresAt: 2000000000}
	p := testPoolWith(legacy)
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "wbs-tok")})
	r := newAutosyncRunner(h, 0)
	r.syncOne("wb-switch", autosyncAccount{
		UID: "u1", AccessToken: "wbs-tok", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	path := filepath.Join(dir, "workbuddy-u1.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("未写出借用凭证文件: %v", err)
	}
	var flat source.Flat
	if err := json.Unmarshal(raw, &flat); err != nil {
		t.Fatal(err)
	}
	if flat.CredentialOwner != "wb-switch" {
		t.Fatalf("credential_owner=%q want wb-switch", flat.CredentialOwner)
	}
	parsed, err := auth.Parse(raw)
	if err != nil || parsed.CredentialOwner() != "wb-switch" {
		t.Fatalf("Parse credential_owner=%q err=%v", parsed.CredentialOwner(), err)
	}
}

func TestLoginFlatCarriesF2AOwner(t *testing.T) {
	raw, _ := json.Marshal(source.Flat{UID: "u1", AccessToken: "tok", CredentialOwner: "f2a", Producer: "workbuddy"})
	a, err := auth.Parse(raw)
	if err != nil || a.CredentialOwner() != "f2a" {
		t.Fatalf("credential_owner=%q err=%v", a.CredentialOwner(), err)
	}
}

func TestExternalSourceUIDBlocksF2AOwnedSameUID(t *testing.T) {
	dir := t.TempDir()
	own := &auth.Auth{UID: "u1", AccessToken: "f2a-tok", Domain: "www.codebuddy.cn", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	own.SetCredentialOwner("f2a")
	h := NewHandler(Config{Pool: testPoolWith(own), WBLedgerPath: filepath.Join(dir, "none.json")})
	h.owner = newOwnerResolver(func() ([]autosyncAccount, time.Time, error) { return nil, time.Time{}, nil })

	// 桌面端登录态里仍有同 UID：哪怕 auths/ 里标了 f2a 自有，也必须判 external。
	h.setExternalSourceUIDs("workbuddy-desktop", []string{"u1"})
	if got := h.refreshOwnerOf("u1"); got != ownerExternal {
		t.Fatalf("外部桌面端仍持有 u1 时应为 external，得 %q", got)
	}
	// 外部来源确认消失后，没有本机登录/接管归属的旧凭证仍按 reader 只读，
	// 绝不因为「本机看不到外部来源」就自动拿旧 RT 接管。
	h.setExternalSourceUIDs("workbuddy-desktop", nil)
	if got := h.refreshOwnerOf("u1"); got != ownerExternal {
		t.Fatalf("外部来源消失但无显式接管时应保持只读，得 %q", got)
	}
	// 拷贝到另一台机器：writer_instance 不匹配 → 只读。
	epoch, _, err := h.ownership.BeginTakeover("u1")
	if err != nil {
		t.Fatalf("begin takeover: %v", err)
	}
	if err := h.ownership.CompleteTakeover("u1", epoch, "copied-at", "copied-rt", time.Now().Add(24*time.Hour).Unix()); err != nil {
		t.Fatalf("complete takeover: %v", err)
	}
	own.SetOwnership("f2a-other-machine-instance", epoch)
	if got := h.refreshOwnerOf("u1"); got != ownerExternal {
		t.Fatalf("别的实例 ID 的 auth 文件应判只读，得 %q", got)
	}
	own.SetOwnership(h.ownership.InstanceID(), epoch)
	if got := h.refreshOwnerOf("u1"); got != ownerFree {
		t.Fatalf("本机实例接管成功后应为 free，得 %q", got)
	}
}

func TestBorrowedCredentialNeverAutoTakeover(t *testing.T) {
	dir := t.TempDir()
	borrowed := &auth.Auth{UID: "u2", AccessToken: "desk-tok", Domain: "www.codebuddy.cn", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	borrowed.SetCredentialOwner("workbuddy-desktop")
	h := NewHandler(Config{Pool: testPoolWith(borrowed), WBLedgerPath: filepath.Join(dir, "none.json")})
	h.owner = newOwnerResolver(func() ([]autosyncAccount, time.Time, error) { return nil, time.Time{}, nil })

	// 来源还没读过：保守按 external，避免启动瞬间抢刷。
	if got := h.refreshOwnerOf("u2"); got != ownerExternal {
		t.Fatalf("来源尚未确认消失时应保守 external，得 %q", got)
	}
	// 来源确认已没有该号（登出/删文件）：也不能自动接管，必须显式重新登录。
	h.setExternalSourceUIDs("workbuddy-desktop", nil)
	if got := h.refreshOwnerOf("u2"); got != ownerExternal {
		t.Fatalf("借用凭证即使来源本机消失也应保持 external（禁止自动接管旧 RT），得 %q", got)
	}

	// wb-switch 同理：账本把号删掉/来源集合为空也不能把旧 RT 变成 F2A 自刷。
	wbBorrowed := &auth.Auth{UID: "u9", AccessToken: "wb-tok", Domain: "www.codebuddy.cn", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
	wbBorrowed.SetCredentialOwner("wb-switch")
	h2 := NewHandler(Config{Pool: testPoolWith(wbBorrowed), WBLedgerPath: filepath.Join(dir, "none.json")})
	h2.owner = newOwnerResolver(func() ([]autosyncAccount, time.Time, error) { return nil, time.Time{}, nil })
	h2.setExternalSourceUIDs("wb-switch", nil)
	if got := h2.refreshOwnerOf("u9"); got != ownerExternal {
		t.Fatalf("wb-switch 借用凭证不得自动接管为 free，得 %q", got)
	}
}

func TestAutosyncMarksDesktopCredentialOwner(t *testing.T) {
	dir := t.TempDir()
	p := testPoolWith()
	h := NewHandler(Config{Pool: p, AuthDir: dir, Upstream: autosyncTestUpstream(t, "desk-tok")})
	h.owner = newOwnerResolver(func() ([]autosyncAccount, time.Time, error) { return nil, time.Time{}, nil })
	h.setExternalSourceUIDs("workbuddy-desktop", []string{"u3"})
	r := newAutosyncRunner(h, 0)
	r.syncOne("workbuddy-desktop", autosyncAccount{
		UID: "u3", AccessToken: "desk-tok", Domain: "www.codebuddy.cn",
		ExpiresAt: 2000000000, Producer: "workbuddy",
	})
	path := filepath.Join(dir, "workbuddy-u3.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("未写出桌面端借用凭证文件: %v", err)
	}
	parsed, err := auth.Parse(raw)
	if err != nil || parsed.CredentialOwner() != "workbuddy-desktop" {
		t.Fatalf("credential_owner=%q err=%v want workbuddy-desktop", parsed.CredentialOwner(), err)
	}
	if !parsed.IsBorrowed() {
		t.Fatalf("桌面端同步凭证应带借用标记（永不刷新）")
	}
}
