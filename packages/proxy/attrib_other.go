//go:build !linux

package proxy

import "net"

// 在非 Linux 电脑（比如 macOS 或 Windows）上，暂时不反查具体的进程来源，
// 统一记成默认会话。以后需要支持别的系统时，再把对应平台的查进程代码补在这里。
func peerPID(net.Conn) int { return 0 }
func pgidOf(int) int       { return 0 }
