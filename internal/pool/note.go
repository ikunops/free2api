// note.go 账号备注（运维给账号起的好记名字：「主号」「小号 2」）。
package pool

import "strings"

// maxNoteRunes 备注长度上限（按字符数，不是字节：中文一个字算一个）。
// 与管理页输入框 maxlength=24 对齐，避免前端截断后后端又出现不同口径。
const maxNoteRunes = 24

// SetNote 写/清账号备注（纯展示用，不参与选号）。空串 = 清除；超长截到 maxNoteRunes。
// 返回 uid 是否在池里。
//
// 为什么存在号池状态而不是凭证文件里：凭证文件（auths/*.json）会被 token 刷新整文件
// 重写（auth.SaveAtomic 只认它自己的那几个键），放那里的备注下次刷新就没了。号池状态
// 随 state.json 落盘，和账号的冷却/余额一起恢复。
func (p *Pool) SetNote(uid, note string) bool {
	note = strings.TrimSpace(note)
	if r := []rune(note); len(r) > maxNoteRunes {
		note = string(r[:maxNoteRunes])
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	if e.note != note {
		e.note = note
		p.dirty.Store(true)
	}
	return true
}
