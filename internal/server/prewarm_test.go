package server

import "time"

// 用例里的假上游按「只有当前用例在调用」写计数（裸 map / 裸 int，不加锁）。
// 而 NewHandler 会按 creditsPrewarmDelay 在后台预热一次余额，给池里每个账号各起一个
// goroutine 打上游——用例早已跑完，这些 goroutine 才并发写进同一个 map，一旦撞上就是
// fatal error: concurrent map writes（进程直接退出，整个包的测试结果一起作废）。
// 本机实测：go test -count=8 ./internal/server/ 在第 1 轮 11 秒处即退出。
// 没有任何用例依赖这次启动预热（成本/目录的预热都是用例自己显式发请求做的），
// 所以测试里把它推到实际上不会触发。
func init() { creditsPrewarmDelay = time.Hour }
