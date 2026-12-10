//go:build linux

package proxy

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// peerPID 向 Linux 操作系统直接打听“对面连过来的那个程序，真实进程编号是多少”。
// 因为是操作系统亲自核实的，调用方自己没法撒谎或冒充别人。
func peerPID(conn net.Conn) int {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0
	}
	var pid int
	_ = raw.Control(func(fd uintptr) {
		ucred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err == nil {
			pid = int(ucred.Pid)
		}
	})
	return pid
}

// pgidOf 从 Linux 的进程信息文件（/proc/<编号>/stat）里读出这个进程属于哪个“进程组”。
// 这个文件里是一行用空格隔开的数据，长得像："1234 (程序名) S 1000 1000 ..."。
// 因为括号里的“程序名”自己可能带空格或括号，直接按空格切容易切歪，
// 所以先找到最后一个右括号 ')'，从它后面再数第 3 项，就是准确的进程组编号。
func pgidOf(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[i+2:])
	if len(fields) < 3 {
		return 0
	}
	pgid, _ := strconv.Atoi(fields[2])
	return pgid
}
