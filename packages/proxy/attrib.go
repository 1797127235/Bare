package proxy

import "sync"

// cmdRef 记录一条命令行属于“第几轮对话”以及它的“命令编号”。
type cmdRef struct{ turnID, cmdID string }

// attributor 是一张“谁在跑哪条命令”的实时花名册。
//
// 当我们替 AI 执行一条命令行时，会给这条命令分配一个独立的进程组编号并记在这里；
// 等工具被调用时，根据发来请求的进程所属的组编号，就能顺藤摸瓜找到对应的对话轮次和命令。
//
// 已知局限：如果是外部程序直接连过来（独立挂载模式），或者命令里故意另起炉灶脱离了原进程组，
// 花名册里会查不到它，这时会统一记成默认会话（TurnID="mount", CmdID="-"）。
// 注意这只影响日志记录得够不够细，不会绕过权限拦截、限流和人工审批；
// 将来如果要防进程“另起炉灶”，可以升级成按 Linux 的进程分组目录（cgroup v2）来查。
type attributor struct {
	mu      sync.Mutex
	session string
	reg     map[int]cmdRef // 键是进程组编号，值是对应的轮次和命令编号
}

func newAttributor(session string) *attributor {
	return &attributor{session: session, reg: map[int]cmdRef{}}
}

// register 把一条刚启动的命令行记进花名册。
func (a *attributor) register(pgid int, turnID, cmdID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reg[pgid] = cmdRef{turnID, cmdID}
}

// unregister 在命令跑完后把它从花名册里划掉。
func (a *attributor) unregister(pgid int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.reg, pgid)
}

// attribute 根据系统查出的真实进程编号，反推出它属于哪次会话、哪一轮、哪条命令。
// 哪怕一条命令行里用管道串了好多程序，它们都在同一个进程组里，所以全都能精准对上号。
func (a *attributor) attribute(pid int) Attribution {
	attr := Attribution{SessionID: a.session, TurnID: "mount", CmdID: "-", PID: pid}
	if pid <= 0 {
		return attr
	}
	attr.PGID = pgidOf(pid)
	a.mu.Lock()
	ref, ok := a.reg[attr.PGID]
	a.mu.Unlock()
	if ok {
		attr.TurnID, attr.CmdID = ref.turnID, ref.cmdID
	}
	return attr
}
