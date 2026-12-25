package pool

import (
	"strings"
	"testing"

	"free2api/internal/auth"
)

func TestSetNoteTrimsTruncatesAndPersists(t *testing.T) {
	dir := t.TempDir()
	fp := dir + "/state.json"
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})

	if !p.SetNote("u1", "  主号  ") {
		t.Fatal("SetNote 已存在账号应返回 true")
	}
	if st, _ := p.Status("u1"); st.Note != "主号" {
		t.Fatalf("note=%q want 主号", st.Note)
	}

	// 超长按字符截断（中文按字算），上限与前端 maxlength=24 对齐。
	long := strings.Repeat("号", 30)
	p.SetNote("u1", long)
	st, _ := p.Status("u1")
	if got := []rune(st.Note); len(got) != maxNoteRunes {
		t.Fatalf("截断后 rune 数=%d want %d (%q)", len(got), maxNoteRunes, st.Note)
	}
	p.SetNote("u1", "  主号  ")
	p.Flush()

	// 重启后从 state.json 恢复
	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	if st, _ := p2.Status("u1"); st.Note != "主号" {
		t.Fatalf("重启后 note=%q want 主号", st.Note)
	}
}

func TestSetNoteClearAndMissing(t *testing.T) {
	p := New(t.TempDir() + "/state.json")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetNote("u1", "小号")
	if !p.SetNote("u1", "   ") {
		t.Fatal("清备注应返回 true")
	}
	if st, _ := p.Status("u1"); st.Note != "" {
		t.Fatalf("清空后 note=%q want empty", st.Note)
	}
	if p.SetNote("missing", "x") {
		t.Fatal("不存在账号应返回 false")
	}
}
