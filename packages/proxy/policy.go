package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sync"

	"github.com/1797127235/bare/packages/config"
	"github.com/1797127235/bare/packages/ipc"
)

// Policy 是负责“查权限”和“防刷爆”的关卡。
//
// 权限判断按严格程度从高到低排：明确禁止 > 需要人确认 > 允许放行；
// 如果规则里压根没提某个工具，默认放行（不配规则时保持零打扰）。
//
// 如果某个调用命中了“需要人确认”，这里只负责在请求上贴个“待确认（ask）”的标签，
// 真正暂停弹窗问人的活交给下一关 Approval 来干，各管一摊事。
func Policy(p *config.Policy) Middleware {
	var mu sync.Mutex
	counts := map[string]int{} // 记录“某条命令里，某个工具已经被按了多少次”
	var order []string         // 按先后顺序记下所有记录，满了以后好清理旧数据
	const maxKeys = 4096
	return func(next Handler) Handler {
		return func(ctx context.Context, req *ipc.Request, attr Attribution) *ipc.Response {
			// 看使用说明（--help）直接放行，不拦权限、不弹窗、也不占调用次数。
			if req.Help {
				return next(ctx, req, attr)
			}
			decision := evaluate(p, req)
			if decision == "deny" {
				return &ipc.Response{Error: fmt.Sprintf("denied by policy: %s", req.Tool), ExitCode: 1, Decision: "deny"}
			}
			// 防刷爆检查：如果设置了“单条命令最多调用次数”，超了直接拉闸拦停，
			// 防止 AI 写个死循环把外部接口刷崩。
			if p.MaxCallsPerCmd > 0 {
				key := attr.CmdID + "|" + req.Tool
				mu.Lock()
				if _, seen := counts[key]; !seen {
					order = append(order, key)
					if len(order) > maxKeys {
						// 每条命令的编号只用一次，最先放进来的肯定早就跑完了；
						// 删掉最老的一半，避免程序一直开着时内存越占越多。
						drop := len(order) - maxKeys/2
						for _, k := range order[:drop] {
							delete(counts, k)
						}
						order = append([]string(nil), order[drop:]...)
					}
				}
				counts[key]++
				n := counts[key]
				mu.Unlock()
				// 次数大于命令的最大调用次数
				if n > p.MaxCallsPerCmd {
					return &ipc.Response{
						Error:    fmt.Sprintf("circuit breaker: %d calls of %s in one command (limit %d)", n, req.Tool, p.MaxCallsPerCmd),
						ExitCode: 1, Decision: "deny",
					}
				}
			}
			req.Decision = decision
			resp := next(ctx, req, attr)
			// 把这次的放行/拦截结论留下来，方便外层的日志关卡记账。
			if resp.Decision == "" {
				resp.Decision = decision
			}
			return resp
		}
	}
}

// evaluate 对照规则文件，算出这次工具调用应该怎么处理：禁止(deny)、问人(ask) 还是放行(allow)。
// 每一档都是先查带参数条件的精细规则，再查只看工具名字的简写名单。
func evaluate(p *config.Policy, req *ipc.Request) string {
	for _, r := range p.Rules {
		if !globMatch(r.Tool, req.Tool) || !argsMatch(r.Args, req.Args) {
			continue
		}
		if r.Decision == "deny" {
			return "deny"
		}
	}
	for _, pattern := range p.Deny {
		if globMatch(pattern, req.Tool) {
			return "deny"
		}
	}
	for _, r := range p.Rules {
		if r.Decision == "ask" && globMatch(r.Tool, req.Tool) && argsMatch(r.Args, req.Args) {
			return "ask"
		}
	}
	for _, pattern := range p.Ask {
		if globMatch(pattern, req.Tool) {
			return "ask"
		}
	}
	for _, r := range p.Rules {
		if r.Decision == "allow" && globMatch(r.Tool, req.Tool) && argsMatch(r.Args, req.Args) {
			return "allow"
		}
	}
	for _, pattern := range p.Allow {
		if globMatch(pattern, req.Tool) {
			return "allow"
		}
	}
	return "allow"
}

// Visible 决定某个工具要不要出现在 tools/ 文件夹里给 AI 看到。
//
// 原则很简单：彻底禁止的工具，干脆藏起来让 AI 连看都看不见。
// 但如果是“按参数决定禁不禁”（比如允许查普通表、禁止删核心表），在真正调用前还不知道参数是什么，
// 所以工具还是会显示出来，等真调的时候再由上面的 Policy 关卡按参数拦。
// 如果配置里写了允许白名单（p.Allow 不为空），那就只显示名单里允许或需要问人的工具。
func Visible(p *config.Policy, tool string) bool {
	if p == nil {
		return true
	}
	// 无条件禁止的工具直接隐藏。
	for _, r := range p.Rules {
		if r.Decision == "deny" && len(r.Args) == 0 && globMatch(r.Tool, tool) {
			return false
		}
	}
	for _, pattern := range p.Deny {
		if globMatch(pattern, tool) {
			return false
		}
	}
	// 没设白名单的话，除了上面被禁止的，其他全部可见。
	if len(p.Allow) == 0 {
		return true
	}
	for _, pattern := range p.Allow {
		if globMatch(pattern, tool) {
			return true
		}
	}
	for _, pattern := range p.Ask {
		if globMatch(pattern, tool) {
			return true
		}
	}
	for _, r := range p.Rules {
		if len(r.Args) == 0 && (r.Decision == "allow" || r.Decision == "ask") && globMatch(r.Tool, tool) {
			return true
		}
	}
	return false
}

// globMatch 按通配符比对工具名（比如规则写 "echo:*"，就能匹配所有 echo 开头的工具）。
func globMatch(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// argsMatch 检查工具收到的参数是不是全符合规则里写的条件。
// 如果参数值不是文字（比如数字或列表），会先转成文字再拿去比对。
func argsMatch(want map[string]string, raw json.RawMessage) bool {
	if len(want) == 0 {
		return true
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	for key, pattern := range want {
		v, ok := m[key]
		if !ok {
			return false
		}
		s, ok := v.(string)
		if !ok {
			data, _ := json.Marshal(v)
			s = string(data)
		}
		re, err := regexp.Compile(pattern)
		if err != nil || !re.MatchString(s) {
			return false
		}
	}
	return true
}

// ApprovalRequest 是弹窗问你“同不同意”时，拿给你看的信息（工具名、参数、谁触发的）。
type ApprovalRequest struct {
	Tool string
	Args json.RawMessage
	Attr Attribution
}

// ApprovalFunc 是真正把问题抛给人的回调函数：会一直停住等用户点“允许”或“拒绝”。
// 只停住当前这一条调用，不会拖慢其他操作或卡住界面。
type ApprovalFunc func(ctx context.Context, ar ApprovalRequest) (bool, error)

// ApprovalRecord 记录一次人工审批的最终结果，方便事后存档查账。
type ApprovalRecord struct {
	Tool     string
	Args     json.RawMessage
	Attr     Attribution
	Decision string // approved(已允许) | denied(已拒绝) | headless-denied(没人值守自动拒绝)
}

// Approval 是“危险操作暂停喊人拍板”的关卡。
// 只有上一关贴了“待确认（ask）”标签的请求才会被拦下来问人，其他请求直接过。
// 如果现在旁边没人盯着（fn 为空，比如纯后台独立挂载），为了安全一律自动拒绝。
func Approval(fn ApprovalFunc, sink func(ApprovalRecord)) Middleware {
	record := func(req *ipc.Request, attr Attribution, decision string) {
		if sink != nil {
			sink(ApprovalRecord{Tool: req.Tool, Args: req.Args, Attr: attr, Decision: decision})
		}
	}
	return func(next Handler) Handler {
		return func(ctx context.Context, req *ipc.Request, attr Attribution) *ipc.Response {
			if req.Decision != "ask" {
				return next(ctx, req, attr)
			}
			// 没人值守时，宁可错杀也不能放过危险操作。
			if fn == nil {
				record(req, attr, "headless-denied")
				return &ipc.Response{Error: "approval required but no approval client attached; denied", ExitCode: 1, Decision: "deny"}
			}
			ok, err := fn(ctx, ApprovalRequest{Tool: req.Tool, Args: req.Args, Attr: attr})
			if err != nil || !ok {
				record(req, attr, "denied")
				return &ipc.Response{Error: fmt.Sprintf("approval denied: %s", req.Tool), ExitCode: 1, Decision: "deny"}
			}
			record(req, attr, "approved")
			// 你点允许之后，改标成放行，继续去执行工具并把结果正常传回去。
			req.Decision = "allow"
			resp := next(ctx, req, attr)
			resp.Decision = "allow"
			return resp
		}
	}
}
