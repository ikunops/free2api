package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOwnershipSingleWriterLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ownership.json")
	a := newOwnershipStore(path)
	other := &ownershipStore{path: path, lockPath: path + ".lock", instanceID: "f2a-other-machine"}

	epochA, err := a.ClaimFreshLogin("u1", "at1", "rt1", 1000)
	if err != nil {
		t.Fatalf("fresh login: %v", err)
	}
	if !a.MayRefresh("u1") {
		t.Fatal("fresh login owner should be allowed to refresh")
	}
	if other.MayRefresh("u1") {
		t.Fatal("copied auth on another instance must be read-only")
	}
	if a.AcceptExternalSync("u1") {
		t.Fatal("external sync must not overwrite f2a-owned account")
	}

	// 另一实例显式接管：epoch++ 且立即 owner=f2a_pending；旧 Writer 在途刷新的提交必须失败。
	epochB, prev, err := other.BeginTakeover("u1")
	if err != nil {
		t.Fatalf("begin takeover: %v", err)
	}
	if epochB <= epochA || prev == nil || prev.Epoch != epochA {
		t.Fatalf("takeover epoch=%d prev=%+v, want > %d", epochB, prev, epochA)
	}
	if a.MayRefresh("u1") || other.MayRefresh("u1") {
		t.Fatal("during f2a_pending neither side may refresh")
	}
	if a.CommitRefresh("u1", "rt1", "at-old", "rt-old", 2000) {
		t.Fatal("old writer refresh must be rejected after takeover started")
	}
	if err := other.CompleteTakeover("u1", epochB, "at2", "rt2", 3000); err != nil {
		t.Fatalf("complete takeover: %v", err)
	}
	if a.MayRefresh("u1") || !other.MayRefresh("u1") {
		t.Fatal("after takeover only new instance may refresh")
	}
	if !other.CommitRefresh("u1", "rt2", "at3", "rt3", 4000) {
		t.Fatal("new writer commit should succeed")
	}
	if other.CommitRefresh("u1", "rt2", "at-stale", "rt-stale", 5000) {
		t.Fatal("stale used RT must not overwrite newer tokens")
	}
}

func TestOwnershipReleaseBackToWBSPlus(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ownership.json")
	if err := os.WriteFile(filepath.Join(dir, "writer_instance.id"), []byte("wbsplus-host"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newOwnershipStore(path)
	other := &ownershipStore{path: path, lockPath: path + ".lock", instanceID: "wbsplus-host"}
	if _, err := a.ClaimFreshLogin("u1", "at1", "rt1", 1000); err != nil {
		t.Fatal(err)
	}
	if err := a.ReleaseToWBSPlus("u1"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if a.MayRefresh("u1") {
		t.Fatal("after release F2A must be read-only")
	}
	rec, ok := other.Get("u1")
	if !ok || rec.Owner != roleWBSPlus || rec.WriterInstance != "wbsplus-host" ||
		rec.AccessToken != "at1" || rec.RefreshToken != "rt1" || rec.ExpiresAt != 1000 {
		t.Fatalf("handoff must switch to wbsplus and preserve latest tokens, got %+v", rec)
	}
	if a.CommitRefresh("u1", "rt1", "at-stale", "rt-stale", 2000) {
		t.Fatal("F2A must not commit refresh after release")
	}
}

func TestOwnershipCancelTakeoverRestoresPreviousWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ownership.json")
	a := newOwnershipStore(path)
	other := &ownershipStore{path: path, lockPath: path + ".lock", instanceID: "f2a-other-machine"}
	epochA, err := a.ClaimFreshLogin("u1", "at1", "rt1", 1000)
	if err != nil {
		t.Fatal(err)
	}
	epochB, prev, err := other.BeginTakeover("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.CancelTakeover("u1", epochB, prev); err != nil {
		t.Fatal(err)
	}
	if !a.MayRefresh("u1") || other.MayRefresh("u1") {
		t.Fatalf("cancel before token issuance should restore original owner (epochA=%d)", epochA)
	}
}