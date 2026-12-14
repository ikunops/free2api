package server

import (
	"errors"
	"testing"
)

// TestOwnerOf 账本里有该号 → external；没有 → free。
func TestOwnerOf(t *testing.T) {
	ledger := []autosyncAccount{{UID: "in-ledger"}, {UID: "other"}}
	o := newOwnerResolver(func() ([]autosyncAccount, error) { return ledger, nil })
	if got := o.ownerOf("in-ledger"); got != ownerExternal {
		t.Errorf("账本内的号 owner=%q want external", got)
	}
	if got := o.ownerOf("not-in-ledger"); got != ownerFree {
		t.Errorf("账本外的号 owner=%q want free", got)
	}
	if got := o.ownerOf(""); got != ownerFree {
		t.Errorf("空 uid owner=%q want free", got)
	}
}

// TestOwnerLedgerErrorFallsBackToFree 账本读不到时按 free 处理（宁可网关自己刷）。
func TestOwnerLedgerErrorFallsBackToFree(t *testing.T) {
	o := newOwnerResolver(func() ([]autosyncAccount, error) { return nil, errors.New("no such file") })
	if got := o.ownerOf("any"); got != ownerFree {
		t.Errorf("账本读失败时 owner=%q want free", got)
	}
}

// TestOwnerNilLedgerFn 未注入 ledgerFn（测试形态）→ 全部 free。
func TestOwnerNilLedgerFn(t *testing.T) {
	o := newOwnerResolver(nil)
	if got := o.ownerOf("any"); got != ownerFree {
		t.Errorf("无 ledgerFn 时 owner=%q want free", got)
	}
}

// TestShouldRefreshTokenNoResolver Handler 未初始化 owner（测试形态）→ 允许刷新。
func TestShouldRefreshTokenNoResolver(t *testing.T) {
	h := &Handler{}
	if !h.ShouldRefreshToken("any") {
		t.Error("owner 为 nil 时应允许刷新")
	}
}

// TestShouldRefreshTokenWithOwner 有 owner 时按判定返回。
func TestShouldRefreshTokenWithOwner(t *testing.T) {
	h := &Handler{owner: newOwnerResolver(func() ([]autosyncAccount, error) {
		return []autosyncAccount{{UID: "ext"}}, nil
	})}
	if h.ShouldRefreshToken("ext") {
		t.Error("账本内的号不应允许本实例刷新")
	}
	if !h.ShouldRefreshToken("free-one") {
		t.Error("账本外的号应允许本实例刷新")
	}
}
