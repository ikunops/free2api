package server

// 账号级单写者归属（ownership）——F2A 与 wbsplus 共享的跨进程控制面。
//
// 设计前提：上游不支持同一账号多会话并存，任意时刻同一 UID 只能有一个 Writer。
// 控制面落在 ~/.wb-switch-plus/ownership.json（或与 source.wb_ledger_path 同目录），
// 两边都先取 ownership.lock 的 OS 文件锁，再读改写。
//
// 记录字段：
//   owner            wbsplus / f2a / f2a_pending / reader
//   writer_instance  当前 Writer 的实例 ID（主机与副机不同）
//   epoch            归属代次，每次登录/接管递增；旧 Writer 的写回必须校验 epoch
//   session_state    active / pending / needs_relogin
//   access_token / refresh_token / expires_at / refreshed_at / needs_relogin
//
// 铁律：
//   1. 只有 owner==f2a 且 writer_instance==本机实例 ID 且 session_state==active 才允许刷新；
//   2. 从别处拷贝来的 auth 文件（没有本机登录写入的 writer_instance，或 credential_owner
//      为 reader/其它来源）永远只读，不会因为「本机没装 wbsplus / 账本不存在」而变成 Writer；
//   3. 显式接管：先写 owner=f2a_pending、epoch++，让 wbsplus 立即停刷；F2A 丢弃旧 RT，
//      重新登录拿到全新会话后再写 owner=f2a / token / active。

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	roleWBSPlus  = "wbsplus"
	roleF2A      = "f2a"
	rolePending  = "f2a_pending"
	roleReader   = "reader"
	stateActive  = "active"
	statePending = "pending"
	stateRelogin = "needs_relogin"
)

type ownershipRecord struct {
	Owner          string `json:"owner"`
	WriterInstance string `json:"writer_instance"`
	Epoch          int64  `json:"epoch"`
	SessionState   string `json:"session_state"`
	AccessToken    string `json:"access_token,omitempty"`
	RefreshToken   string `json:"refresh_token,omitempty"`
	ExpiresAt      int64  `json:"expires_at,omitempty"`
	RefreshedAt    int64  `json:"refreshed_at,omitempty"`
	NeedsRelogin   bool   `json:"needs_relogin,omitempty"`
	UpdatedAt      int64  `json:"updated_at,omitempty"`
}

type ownershipDoc struct {
	Version  int                         `json:"version"`
	Accounts map[string]*ownershipRecord `json:"accounts"`
}

type ownershipStore struct {
	path       string
	lockPath   string
	instanceID string
	mu         sync.Mutex // 同进程串行化（跨进程由 lockPath 的文件锁保证）
}

func newOwnershipStore(path string) *ownershipStore {
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".wb-switch-plus", "ownership.json")
	}
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	s := &ownershipStore{path: path, lockPath: path + ".lock"}
	s.instanceID = loadOrCreateInstanceID(filepath.Join(filepath.Dir(path), "f2a-instance.id"))
	return s
}

func loadOrCreateInstanceID(path string) string {
	if raw, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(raw)); id != "" {
			return id
		}
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := "f2a-" + hex.EncodeToString(b)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, []byte(id), 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
	return id
}

func (s *ownershipStore) InstanceID() string {
	if s == nil {
		return ""
	}
	return s.instanceID
}

// withLock 持同进程互斥 + 跨进程文件锁执行读改写。fn 返回的 doc 会被原子写回；
// 若 fn 返回 false 则不落盘。
func (s *ownershipStore) withLock(fn func(doc *ownershipDoc) (write bool, err error)) error {
	if s == nil {
		return fmt.Errorf("ownership store not initialized")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	lf, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lockFileExclusive(lf); err != nil {
		return fmt.Errorf("lock ownership: %w", err)
	}
	defer func() { _ = unlockFile(lf) }()

	doc := &ownershipDoc{Version: 1, Accounts: map[string]*ownershipRecord{}}
	if raw, rerr := os.ReadFile(s.path); rerr == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if jerr := json.Unmarshal(raw, doc); jerr != nil {
			return fmt.Errorf("parse ownership: %w", jerr)
		}
		if doc.Accounts == nil {
			doc.Accounts = map[string]*ownershipRecord{}
		}
	} else if rerr != nil && !os.IsNotExist(rerr) {
		return rerr
	}
	write, err := fn(doc)
	if err != nil || !write {
		return err
	}
	doc.Version = 1
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *ownershipStore) Get(uid string) (*ownershipRecord, bool) {
	if s == nil || strings.TrimSpace(uid) == "" {
		return nil, false
	}
	var out *ownershipRecord
	err := s.withLock(func(doc *ownershipDoc) (bool, error) {
		if r, ok := doc.Accounts[uid]; ok && r != nil {
			cp := *r
			out = &cp
		}
		return false, nil
	})
	if err != nil {
		return nil, false
	}
	return out, out != nil
}

// MayRefresh 严格判定：本机 F2A 是否是这个 UID 的唯一合法 Writer。
func (s *ownershipStore) MayRefresh(uid string) bool {
	r, ok := s.Get(uid)
	return ok && r.Owner == roleF2A && r.WriterInstance == s.instanceID &&
		r.SessionState == stateActive && !r.NeedsRelogin
}

// ClaimFreshLogin 本机 F2A 全新扫码/浏览器登录成功：只有控制面里没有其它 Writer 时
// 才直接成为 owner=f2a；已经存在 wbsplus/reader/其它实例 Writer 时必须走显式接管。
func (s *ownershipStore) ClaimFreshLogin(uid, at, rt string, exp int64) (int64, error) {
	if s == nil || uid == "" {
		return 0, fmt.Errorf("ownership store not initialized")
	}
	var epoch int64
	err := s.withLock(func(doc *ownershipDoc) (bool, error) {
		now := time.Now().Unix()
		prev := doc.Accounts[uid]
		if prev != nil && !(prev.Owner == roleF2A && prev.WriterInstance == s.instanceID) {
			return false, fmt.Errorf("takeover required: uid already owned by %s/%s", prev.Owner, prev.WriterInstance)
		}
		if prev != nil {
			epoch = prev.Epoch + 1
		} else {
			epoch = 1
		}
		doc.Accounts[uid] = &ownershipRecord{
			Owner: roleF2A, WriterInstance: s.instanceID, Epoch: epoch,
			SessionState: stateActive, AccessToken: at, RefreshToken: rt,
			ExpiresAt: exp, RefreshedAt: now, UpdatedAt: now,
		}
		return true, nil
	})
	return epoch, err
}

// BeginTakeover 显式接管第一步：锁内把归属切到 f2a_pending 并 epoch++，wbsplus 立即停刷。
// 返回新 epoch 与接管前记录（取消时用于恢复）。
func (s *ownershipStore) BeginTakeover(uid string) (int64, *ownershipRecord, error) {
	if s == nil || uid == "" {
		return 0, nil, fmt.Errorf("ownership store not initialized")
	}
	var epoch int64
	var prevCopy *ownershipRecord
	err := s.withLock(func(doc *ownershipDoc) (bool, error) {
		prev := doc.Accounts[uid]
		if prev != nil {
			cp := *prev
			prevCopy = &cp
			epoch = prev.Epoch + 1
		} else {
			epoch = 1
		}
		doc.Accounts[uid] = &ownershipRecord{
			Owner: rolePending, WriterInstance: s.instanceID, Epoch: epoch,
			SessionState: statePending, UpdatedAt: time.Now().Unix(),
		}
		return true, nil
	})
	return epoch, prevCopy, err
}

// CancelTakeover 仅在尚未拿到新会话令牌之前恢复原归属；若 epoch 已变化则不动。
func (s *ownershipStore) CancelTakeover(uid string, epoch int64, prev *ownershipRecord) error {
	return s.withLock(func(doc *ownershipDoc) (bool, error) {
		cur := doc.Accounts[uid]
		if cur == nil || cur.Owner != rolePending || cur.Epoch != epoch || cur.WriterInstance != s.instanceID {
			return false, nil
		}
		if prev == nil {
			delete(doc.Accounts, uid)
		} else {
			cp := *prev
			doc.Accounts[uid] = &cp
		}
		return true, nil
	})
}

// CompleteTakeover 拿到全新 AT/RT 后完成接管：owner=f2a、active、新 token、epoch 保持。
func (s *ownershipStore) CompleteTakeover(uid string, epoch int64, at, rt string, exp int64) error {
	return s.withLock(func(doc *ownershipDoc) (bool, error) {
		cur := doc.Accounts[uid]
		if cur == nil || cur.Owner != rolePending || cur.Epoch != epoch || cur.WriterInstance != s.instanceID {
			return false, fmt.Errorf("takeover superseded (epoch=%d)", epoch)
		}
		now := time.Now().Unix()
		doc.Accounts[uid] = &ownershipRecord{
			Owner: roleF2A, WriterInstance: s.instanceID, Epoch: epoch,
			SessionState: stateActive, AccessToken: at, RefreshToken: rt,
			ExpiresAt: exp, RefreshedAt: now, UpdatedAt: now,
		}
		return true, nil
	})
}

// CommitRefresh 刷新前/后校验：仍归本实例且控制面里的 RT 仍是本次用于刷新的那把；
// 期间若发生显式接管（owner/epoch 变了）则拒绝写回，避免旧 Writer 覆盖新会话。
func (s *ownershipStore) CommitRefresh(uid, usedRT, newAT, newRT string, exp int64) bool {
	if s == nil || uid == "" {
		return false
	}
	ok := false
	_ = s.withLock(func(doc *ownershipDoc) (bool, error) {
		cur := doc.Accounts[uid]
		if cur == nil || cur.Owner != roleF2A || cur.WriterInstance != s.instanceID ||
			cur.SessionState != stateActive || cur.NeedsRelogin {
			return false, nil
		}
		if cur.RefreshToken != "" && cur.RefreshToken != usedRT {
			return false, nil
		}
		now := time.Now().Unix()
		cur.AccessToken = newAT
		if newRT != "" {
			cur.RefreshToken = newRT
		}
		cur.ExpiresAt = exp
		cur.RefreshedAt = now
		cur.UpdatedAt = now
		ok = true
		return true, nil
	})
	return ok
}

// SyncExternalTokens 只允许在无归属记录时由 F2A 记录收到外部最新令牌（不抢 Writer 身份）；
// 有 f2a/pending/reader 记录时绝不覆盖。返回是否可接受这次外部同步。
func (s *ownershipStore) AcceptExternalSync(uid string) bool {
	if s == nil {
		return true
	}
	r, ok := s.Get(uid)
	if !ok {
		return true
	}
	if r.Owner == roleF2A || r.Owner == rolePending || r.Owner == roleReader {
		return false
	}
	if r.Owner == roleWBSPlus && r.WriterInstance != s.instanceID {
		return true
	}
	return r.Owner == roleWBSPlus
}

// ReleaseToWBSPlus 同机显式让权：锁内把归属切回 wbsplus、epoch++，
// 并把当前最新 AT/RT/expiresAt 写入共享控制面。要求同机 wbsplus 已初始化实例 ID
// （owner dir/writer_instance.id）；跨机/没有共享文件时只能让 wbsplus 重新登录新会话。
func (s *ownershipStore) ReleaseToWBSPlus(uid string) error {
	if s == nil || uid == "" {
		return fmt.Errorf("ownership store not initialized")
	}
	wbIDPath := filepath.Join(filepath.Dir(s.path), "writer_instance.id")
	raw, err := os.ReadFile(wbIDPath)
	if err != nil {
		return fmt.Errorf("wbsplus 尚未在本机初始化实例 ID（%s）：跨机或没有共享文件时请直接在 wbsplus 重新登录新会话", wbIDPath)
	}
	wbID := strings.TrimSpace(string(raw))
	if wbID == "" {
		return fmt.Errorf("wbsplus 实例 ID 为空，请重启 wbsplus 后重试")
	}
	return s.withLock(func(doc *ownershipDoc) (bool, error) {
		cur := doc.Accounts[uid]
		if cur == nil || cur.Owner != roleF2A || cur.WriterInstance != s.instanceID ||
			cur.SessionState != stateActive {
			return false, fmt.Errorf("账号当前不是由本机 F2A 持有，无法交还")
		}
		now := time.Now().Unix()
		doc.Accounts[uid] = &ownershipRecord{
			Owner: roleWBSPlus, WriterInstance: wbID, Epoch: cur.Epoch + 1,
			SessionState: stateActive, AccessToken: cur.AccessToken, RefreshToken: cur.RefreshToken,
			ExpiresAt: cur.ExpiresAt, RefreshedAt: cur.RefreshedAt, UpdatedAt: now,
		}
		return true, nil
	})
}

// MarkRelogin 外部账本标记失效时同步 session_state（不改变 Writer 归属）。
func (s *ownershipStore) MarkRelogin(uid string) {
	_ = s.withLock(func(doc *ownershipDoc) (bool, error) {
		cur := doc.Accounts[uid]
		if cur == nil || cur.Owner != roleWBSPlus {
			return false, nil
		}
		cur.NeedsRelogin = true
		cur.SessionState = stateRelogin
		cur.UpdatedAt = time.Now().Unix()
		return true, nil
	})
}

// roleOf 返回账号的有效归属角色（无控制面记录返回空串）。
func (s *ownershipStore) roleOf(uid string) (string, *ownershipRecord) {
	r, ok := s.Get(uid)
	if !ok {
		return "", nil
	}
	return r.Owner, r
}