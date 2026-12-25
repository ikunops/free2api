package webui

import (
	"strings"
	"testing"
)

// TestPoolDialogActionsAreWired 回归：账号池弹窗里的按钮/表单必须真的接到处理逻辑。
// 之前 #delOk 没有任何点击绑定（点了像假按钮），#noteForm 没有 submit 监听，
// #credRefresh 没有 data-action，三处都是「前端有按钮、后端或脚本没接线」。
func TestPoolDialogActionsAreWired(t *testing.T) {
	html := string(Page())
	for _, want := range []string{
		`id="delOk" data-action="account-delete"`,
		`id="credRefresh" data-action="credits-refresh"`,
		`f.id === "noteForm"`,
		`act === "account-delete") return deleteAccount()`,
		`if (credDlg && credDlg.open) drawCredits()`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html 缺少接线片段: %s", want)
		}
	}
}
