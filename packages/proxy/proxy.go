// Package proxy 是所有外部工具调用的“门卫和总前台”。
//
// 当 AI 在命令行里运行一个挂载出来的工具（比如 tools/echo:echo）时，
// 这个工具文件并不会自己直接干活，而是通过本机通信通道把请求发到这里。
// 每次调用都会按顺序走完下面 4 步：
//  1. 查清来源：向操作系统核实是哪一个进程发来的请求，再反推出它属于
//     哪次会话、第几轮对话、哪一条命令。
//  2. 走安全检查（按需开启）：记日志、查权限、防刷爆、高危操作暂停等人工确认；
//     如果没开任何检查，就直接放行。
//  3. 真正干活：把通过检查的请求交给工具注册表，去调用背后的真实工具。
//  4. 更新统计面板：把调用次数、出错次数、耗时和模型消耗写进 meter 文件，
//     方便人或界面随时查看。
//
// 这样设计的好处是：就算某个工具跑得很慢，或者正停在那里等你点“允许/拒绝”，
// 也只会等这一个请求，不会把整个虚拟文件夹卡死。
package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/1797127235/bare/packages/capability/capability"
	"github.com/1797127235/bare/packages/ipc"
)

// Attribution 记录一次工具调用的“身份名片”：
// 属于哪次会话、第几轮对话、哪一条命令行、以及发起调用的进程编号和进程组编号。
type Attribution struct {
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id"`
	CmdID     string `json:"cmd_id"`
	PID       int    `json:"pid"`
	PGID      int    `json:"pgid"`
}

// Handler 表示处理一次工具调用的函数：收进一个请求，返回一个结果。
type Handler func(ctx context.Context, req *ipc.Request, attr Attribution) *ipc.Response

// Middleware 表示一道“关卡”（中间件），可以在真正调用工具前后插入额外逻辑，
// 比如记日志、拦权限或弹出人工审批。排在列表最前面的关卡最先检查请求。
type Middleware func(next Handler) Handler

// Options 用来配置这个代理服务需要用到的路径和关卡列表。
type Options struct {
	SessionID   string
	SockPath    string       // 本机通信文件（socket）的存放路径
	MeterPath   string       // 统计面板文件（meter）的路径；留空则不写统计
	TraceDir    string       // 审计日志存放目录
	Middlewares []Middleware // 要启用的检查关卡列表；为空时直接放行
}

// Server 是常驻后台的工具调用服务端，负责接收请求、串联各道关卡并维护统计数据。
type Server struct {
	reg   *capability.Registry // 存放所有可用外部工具的注册表
	opts  Options
	chain Handler     // 把所有关卡和真正执行逻辑串成的一整条处理线
	attr  *attributor // 用来把“进程组编号”翻译成“第几轮、哪条命令”的对照表

	mu    sync.Mutex // 锁：防止多个请求同时改统计数据时写乱
	stats meterStats
	wg    sync.WaitGroup // 记录当前还有多少个未结束的请求，关机时用来等它们收尾
}

// meterStats 是写进 meter 统计文件里的完整数据，包含工具调用、对话消耗和上下文记录。
type meterStats struct {
	SessionID       string        `json:"session_id"`
	Calls           int           `json:"calls"`
	Errors          int           `json:"errors"`
	TotalDurationMS int64         `json:"total_duration_ms"`
	LastCall        *lastCall     `json:"last_call,omitempty"`
	Tokens          *tokenStats   `json:"tokens,omitempty"`
	Context         *contextStats `json:"context,omitempty"`
}

// contextStats 记录对话上下文文件的保护情况（存了多少份快照、有没有被改坏开头等）。
type contextStats struct {
	Snapshots    int    `json:"snapshots"`
	PrefixBreaks int    `json:"prefix_breaks"`
	LastWrite    string `json:"last_write"`
}

// tokenStats 记录整个会话累计花掉的大模型字数（Token）和已经聊了多少轮。
type tokenStats struct {
	Input         int64 `json:"input"`
	Output        int64 `json:"output"`
	Reasoning     int64 `json:"reasoning"`
	CacheRead     int64 `json:"cache_read"`
	CacheCreation int64 `json:"cache_creation"`
	Turns         int   `json:"turns"`
}

// lastCall 记录最近一次工具调用的简短摘要。
type lastCall struct {
	Tool       string `json:"tool"`
	TS         string `json:"ts"`
	DurationMS int64  `json:"duration_ms"`
	ExitCode   int    `json:"exit_code"`
}

// New 创建一个新的代理服务端，并把所有检查关卡套在真正的执行函数外面。
// 从后往前套，这样列表里的第 1 个关卡就处在最外层，最先拿到请求。
func New(reg *capability.Registry, opts Options) *Server {
	s := &Server{
		reg:  reg,
		opts: opts,
		attr: newAttributor(opts.SessionID),
	}
	h := s.core
	for i := len(opts.Middlewares) - 1; i >= 0; i-- {
		h = opts.Middlewares[i](h)
	}
	s.chain = h
	s.stats.SessionID = opts.SessionID
	return s
}

// RegisterCmd 登记“某条正在运行的命令行”对应的进程组编号。
// 这样一来，不管这条命令后面又启动了多少个子命令，只要工具被调用了，
// 我们都能查出是哪一轮对话里的哪条命令干的。
func (s *Server) RegisterCmd(pgid int, turnID, cmdID string) { s.attr.register(pgid, turnID, cmdID) }

// UnregisterCmd 在命令行运行结束后擦掉登记，避免以后系统把同一个编号分给别的程序造成张冠李戴。
func (s *Server) UnregisterCmd(pgid int) { s.attr.unregister(pgid) }

// ListenAndServe 打开本机通信窗口并一直等待工具请求，直到收到退出信号。
func (s *Server) ListenAndServe(ctx context.Context) error {
	// 目录权限设为 0700，只允许当前登录用户自己访问，别人连不上来。
	if err := os.MkdirAll(filepath.Dir(s.opts.SockPath), 0700); err != nil {
		return err
	}
	// 如果上次程序意外崩掉留下了旧的通信文件，先删掉再重新建，免得启动报错。
	_ = os.Remove(s.opts.SockPath)
	ln, err := net.Listen("unix", s.opts.SockPath)
	if err != nil {
		return err
	}
	// 另开一个协程盯着退出信号：一旦要求退出，就关闭窗口，让下面的等待循环立刻结束。
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				s.shutdown()
				return nil
			default:
				return err
			}
		}
		// 每来一个工具请求，就单独开一条线去处理，互相不耽误。
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.handle(ctx, conn) }()
	}
}

// shutdown 做退场清理：删掉通信文件，并最多等 3 秒让正在跑的请求收完尾。
func (s *Server) shutdown() {
	_ = os.Remove(s.opts.SockPath)
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

// handle 处理一条具体的工具调用连接：读入一行 JSON 请求，走完关卡后写回一行 JSON 结果。
func (s *Server) handle(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	// 单次连接最长给 10 分钟：既防止永远卡死，也留足时间让用户慢慢看弹窗点审批。
	_ = conn.SetDeadline(time.Now().Add(10 * time.Minute))
	// 先直接向系统查证“对面是谁”，绝不轻信请求里自己填的身份。
	attr := s.attr.attribute(peerPID(conn))
	// 限制单条请求最多 4MB，避免超大数据把内存撑爆。
	line, err := bufio.NewReader(io.LimitReader(conn, 4<<20)).ReadBytes('\n')
	if err != nil {
		return
	}
	var req ipc.Request
	if err := json.Unmarshal(line, &req); err != nil {
		writeResp(conn, &ipc.Response{Error: "bad request: " + err.Error(), ExitCode: 2})
		return
	}
	start := time.Now()
	resp := s.chain(ctx, &req, attr)
	// 查使用说明（--help）不算真正干活，不计入调用次数和报错统计。
	if !req.Help {
		s.recordMeter(&req, resp, time.Since(start))
	}
	writeResp(conn, resp)
}

func writeResp(conn net.Conn, resp *ipc.Response) {
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}
	_, _ = conn.Write(append(data, '\n'))
}

// core 是所有检查通过后的最后一站：要么返回工具说明文档，要么真正去执行工具。
// 退出码约定：0 表示成功，1 表示工具执行本身出错，2 表示找不到工具或参数有问题。
func (s *Server) core(ctx context.Context, req *ipc.Request, _ Attribution) *ipc.Response {
	if req.Help {
		doc, ok := s.reg.Doc(req.Tool)
		if !ok {
			return &ipc.Response{Error: fmt.Sprintf("unknown tool %q", req.Tool), ExitCode: 2}
		}
		return &ipc.Response{OK: true, Text: doc}
	}
	res, err := s.reg.Invoke(ctx, req.Tool, req.Args)
	if err != nil {
		return &ipc.Response{Error: err.Error(), ExitCode: 2}
	}
	if res.IsError {
		return &ipc.Response{Error: res.Text, ExitCode: 1}
	}
	return &ipc.Response{OK: true, Text: res.Text}
}

// recordMeter 把这次工具调用的次数、是否出错、花了多久累加上去，并刷新统计文件。
func (s *Server) recordMeter(req *ipc.Request, resp *ipc.Response, dur time.Duration) {
	if s.opts.MeterPath == "" {
		return
	}
	s.mu.Lock()
	s.stats.Calls++
	if !resp.OK {
		s.stats.Errors++
	}
	s.stats.TotalDurationMS += dur.Milliseconds()
	s.stats.LastCall = &lastCall{
		Tool: req.Tool, TS: time.Now().UTC().Format(time.RFC3339Nano),
		DurationMS: dur.Milliseconds(), ExitCode: resp.ExitCode,
	}
	data, err := json.MarshalIndent(s.stats, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return
	}
	writeAtomic(s.opts.MeterPath, append(data, '\n'))
}

// AddTokens 每结束一轮对话，把这一轮消耗的模型字数（Token）加到总账里。
func (s *Server) AddTokens(input, output, reasoning, cacheRead, cacheCreation int64) {
	if s.opts.MeterPath == "" {
		return
	}
	s.mu.Lock()
	if s.stats.Tokens == nil {
		s.stats.Tokens = &tokenStats{}
	}
	t := s.stats.Tokens
	t.Input += input
	t.Output += output
	t.Reasoning += reasoning
	t.CacheRead += cacheRead
	t.CacheCreation += cacheCreation
	t.Turns++
	data, err := json.MarshalIndent(s.stats, "", "  ")
	s.mu.Unlock()
	if err == nil {
		writeAtomic(s.opts.MeterPath, append(data, '\n'))
	}
}

// SeedTokens 在接着聊旧会话时，把之前已经花过的字数先填进总账里。
func (s *Server) SeedTokens(input, output, cacheRead int64) {
	if s.opts.MeterPath == "" {
		return
	}
	s.mu.Lock()
	s.stats.Tokens = &tokenStats{Input: input, Output: output, CacheRead: cacheRead}
	data, err := json.MarshalIndent(s.stats, "", "  ")
	s.mu.Unlock()
	if err == nil {
		writeAtomic(s.opts.MeterPath, append(data, '\n'))
	}
}

// AddContextStats 把上下文文件的快照数量等信息同步写到统计文件里。
func (s *Server) AddContextStats(snapshots, prefixBreaks int, lastWrite string) {
	if s.opts.MeterPath == "" {
		return
	}
	s.mu.Lock()
	s.stats.Context = &contextStats{Snapshots: snapshots, PrefixBreaks: prefixBreaks, LastWrite: lastWrite}
	data, err := json.MarshalIndent(s.stats, "", "  ")
	s.mu.Unlock()
	if err == nil {
		writeAtomic(s.opts.MeterPath, append(data, '\n'))
	}
}

// writeAtomic 用来安全更新文件：先完整写到一个临时文件，再瞬间改名替换原文件。
// 这样别人正好在读这个文件时，要么读到旧的完整版，要么读到新的完整版，绝不会读到写了一半的乱码。
func writeAtomic(path string, data []byte) {
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0644) != nil {
		return
	}
	_ = os.Rename(tmp, path)
}
