package proxy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/1797127235/bare/packages/ipc"
)

// TraceRecord 是一条“黑匣子”操作记录：记下 AI 什么时候按了哪个工具、传了什么参数、
// 花了多久、成功没、以及最后是被放行还是被拦下。
type TraceRecord struct {
	TS         string          `json:"ts"`             // 什么时候开始调的
	Tool       string          `json:"tool"`           // 调了哪个工具
	Args       json.RawMessage `json:"args,omitempty"` // 传了什么参数
	DurationMS int64           `json:"duration_ms"`    // 一共花了多少毫秒（包括等人点审批的时间）
	OK         bool            `json:"ok"`             // 最终有没有成功
	ExitCode   int             `json:"exit_code"`      // 返回给命令行的退出状态码（0 表示成功）
	Decision   string          `json:"decision"`       // 门卫的决定（allow 放行 | deny 拦下）
	Attribution
}

// Trace 是记流水账的关卡（一般放在最外层，这样连被权限拦掉的调用也能一并记下来）。
//
// 每次工具调用结束（查 --help 说明不算）会做三件事：
//  1. 如果接了外部存档回调（sink），先同步发一份过去；
//  2. 把这一条覆盖写进 trace/latest.json，方便界面或人一眼看“刚才最后干了啥”；
//  3. 把这一条追加写进 trace/turns/<轮次>.json，按对话轮次串成完整的操作记录。
func Trace(dir string, sink func(TraceRecord)) Middleware {
	var mu sync.Mutex // 排队写文件，防止两个工具同时结束时把账本写串行或写丢
	return func(next Handler) Handler {
		return func(ctx context.Context, req *ipc.Request, attr Attribution) *ipc.Response {
			start := time.Now()
			resp := next(ctx, req, attr)
			if req.Help || dir == "" {
				return resp
			}
			decision := resp.Decision
			if decision == "" {
				decision = "allow"
			}
			rec := TraceRecord{
				TS: start.UTC().Format(time.RFC3339Nano), Tool: req.Tool, Args: req.Args,
				DurationMS: time.Since(start).Milliseconds(), OK: resp.OK,
				ExitCode: resp.ExitCode, Decision: decision, Attribution: attr,
			}
			if sink != nil {
				sink(rec)
			}
			mu.Lock()
			defer mu.Unlock()
			if data, err := json.MarshalIndent(rec, "", "  "); err == nil {
				writeAtomic(filepath.Join(dir, "latest.json"), append(data, '\n'))
			}
			appendTurn(filepath.Join(dir, "turns", attr.TurnID+".json"), rec)
			return resp
		}
	}
}

// appendTurn 把新一条记录加到本轮对话的日志文件末尾。
// 现在的写法是把整个文件读出来、加上一条再写回去，适合一轮几十次调用的常规场景；
// 以后如果单轮要狂调上千次，可以改成一行一条直接往文件末尾追加。
func appendTurn(path string, rec TraceRecord) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return
	}
	var recs []TraceRecord
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &recs)
	}
	recs = append(recs, rec)
	if data, err := json.MarshalIndent(recs, "", "  "); err == nil {
		writeAtomic(path, append(data, '\n'))
	}
}
