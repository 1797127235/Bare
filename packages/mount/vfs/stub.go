package vfs

import (
	"strings"

	"github.com/1797127235/bare/packages/capability/capability"
)

// Stub 生成可执行的工具桩：说明文档写成注释（cat/--help 直接显示，
// 不会触发调用），执行时通过 UDS 代理到 daemon。
func Stub(t capability.Tool, bin, sock string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	for _, line := range capability.ToolDoc(t) {
		b.WriteString("# " + line + "\n")
	}
	b.WriteString("exec " + shQuote(bin) + " __invoke --sock " + shQuote(sock) +
		" --tool " + shQuote(t.Name) + " -- \"$@\"\n")
	return b.String()
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
