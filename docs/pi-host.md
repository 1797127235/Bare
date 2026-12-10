# Pi 宿主集成设计

> 状态：设计稿 v2，尚未实现
> 目标宿主：pi 1.8.0（`@earendil-works/pi-coding-agent`）
> 更新：2026-12-10
>
> 范围更新：外部宿主的会话上下文归宿主；本文 §6 的上下文桥不再属于目标范围，待删除。
> pi 插件只保留请求桥（替换 prompt / tools）、审批桥、归因桥。

## 1. 定位

Bare 是底层能力层：FUSE 命名空间、能力注册表、调用代理、策略、trace、上下文文件。
pi 是第一个宿主前端：模型循环、TUI、会话、模型 provider。

插件是**宿主侧的运行时转换器**，不是能力适配器。它把 pi 的模型请求改造成 Bare 宿主，
但“改造”不能只交出一个“单 bash + 一个挂载点”的空壳。仓库的三条主干必须在 pi 宿主里继续成立：

1. **管道内调用归因、熔断与人工审批挂起**
2. **模型自管理的上下文文件**：`context/transcript.md` 就是发给模型的上下文
3. **策略驱动的会话级活命名空间**

插件的职责是把这三条接到 pi 的运行时，而不是绕开它们。Bare 不为 pi 写专用能力代码；
pi 侧只做宿主桥，Go 侧只增加宿主无关的接口。

同时，插件必须可以被干净卸载：它不写 pi 的 `settings.json`、`SYSTEM.md`、`AGENTS.md`，
也不写 pi session 的 prompt / tool patch。它写的是 **Bare 自己的 transcript / snapshots /
数据目录**，那不是 pi 的状态。

## 2. 目标与非目标

### 2.1 目标

- 安装插件后，stock pi 的模型请求里只有 `bash` 一个工具；系统提示词整体替换为 Bare 的宿主 prompt。
- 模型通过 `$BARE_ROOT/tools`、`resources/`、`skills/` 按文件系统方式发现和调用能力。
- **审批**：policy 的 `ask` 真正挂起 bash 管道，由 pi 的 UI 询问用户；批准则继续，拒绝则返回非零退出码。
- **归因**：trace 记到 `(session, turn, cmd)`；cmd 由 bash 进程组标识，不需要改写命令文本。
- **上下文**：`context/transcript.md` 是该会话真正发给模型的上下文；模型可以编辑、删除整轮、回滚快照。
- Bare 的 `.bare/mcp.json`、`.bare/policy.yaml`、trace、meter 继续生效；插件不重复实现这些。
- 卸载插件（`pi remove` 或删除扩展）后，pi 下一次请求回到原生 prompt / tools / session，无需回滚配置。
- 插件失败时 fail open：pi 原样运行，不把用户卡在半改造状态。

### 2.2 非目标

- 不把每个 Bare tool 注册成 pi 原生 tool。
- 不把 Bare skills 喂进 pi 的 skill 系统。
- 不注册 MCP，不把 pi 的 MCP 当能力源；Bare 的 `.bare/mcp.json` 是唯一能力源。
- 不写 `settings.json`、`SYSTEM.md`、`APPEND_SYSTEM.md`、`AGENTS.md`。
- 不修改 pi 源码。
- 不提供 `bare pi` 这种宿主专用命令。
- 不改变 pi TUI 的工具列表显示（只改模型请求；理由见 §12）。
- 不把 pi 的 compaction 当作上下文管理；插件会取消它，由模型编辑 transcript 管理上下文。
- 不在 Go 里实现 pi 的启动逻辑、模型循环或 UI。

### 2.3 范围修正（v1 → v2）

v1 曾把下面三件事列为非目标或“后续工作”，它们与仓库要实现的三个主干直接冲突，v2 全部收回：

| v1 的非目标 | 与仓库的冲突 | v2 的决定 |
| --- | --- | --- |
| 不在 v1 做审批 UI | policy 的 `ask` 在 `bare mount` 下没有审批端，只会默认拒绝；第一根支柱缺一条腿 | v1 必做：`--approval-sock` + pi `ctx.ui.confirm` |
| turn 级归因可选 | 外部调用的 trace 退化为 `turn=mount`、`cmd=-`；第一根支柱只剩一半 | v1 必做：`BARE_TURN` + PGID cmd |
| 外部宿主模式下上下文归宿主 | `context/transcript.md` 不再是模型上下文，第二根支柱直接消失；prompt 还会主动声称上下文归宿主 | v1 必做：`bare context` + `context_with_system` 桥接 |

非目标只保留“明确不做、且不削弱三条主干”的项。凡是主干能力，即使实现成本高，也不再用“v1 先不做”降级。

## 3. 请求桥：`context_with_system`

### 3.1 为什么不用 `setActiveTools` / `forceSystemPrompt`

pi 会把工具选择变更持久化为 session 里的 system message patch（`toolsAdded` / `toolsRemoved`），
把提示词变更写入结构化的 prompt sections。`setActiveTools()` 和 `forceSystemPrompt` 都会进入这条持久化路径。

后果：用户卸载插件后 resume 同一个 session，pi 可能仍然只启用 bash；无法做到零影响。

### 3.2 用 `context_with_system`

`context_with_system` 在每次 LLM 调用前触发，`event.messages` 是**完整 transcript**，
包括开头的 system message 和会话中途的 prompt / tool patch。文档语义：

- 返回的 messages 就是这次请求实际发送的内容；
- 这个 hook 拥有该请求的 prompt 和 tool declarations；
- 必须在 index 0 保留一个 system message，否则 provider 读不到 prompt 和工具声明；
- 删掉某个 system message，就删掉了它携带的工具声明和 section patch。

插件在请求层做两件事：

1. 构造 head system message：Bare 的 prompt + 只声明 `bash`；
2. 用 **Bare transcript** 转换出的消息替换 pi 的会话消息。

不调用 `setActiveTools`，不写 pi session，不改 pi config。

```ts
const bash = getCurrentTools(event.messages).find((t) => t.name === "bash");
if (!bash) return; // 没有 bash 的请求（压缩/摘要等）不动

const head: SystemMessage = {
  role: "system",
  content: prompt,        // 来自 `bare prompt --cwd <ctx.cwd>`
  toolsAdded: [bash],     // 只声明 bash
  timestamp: 0,           // 稳定，利于 prompt cache
};

return { messages: [head, ...transcriptMessages] };
```

细节：

- 丢弃 pi 的所有 system message 和后续 patch；否则 pi 的 skills / context / tool patch 会在 head 之后重新生效。
- 不保留 `event.messages` 里的非 system 消息；它们已经被 Bare transcript 覆盖。当前轮的用户消息在 `before_agent_start` 已写入 transcript。
- `before_agent_start` 返回的 `systemPrompt` / `forceSystemPrompt` 会在 `context_with_system` 之后再次投影到请求上。
  插件不使用它们；如果其他扩展强行设置，可能覆盖 Bare 的 head（见 §12）。
- `getCurrentTools` 返回的是工具声明（name / description / parameters），不需要 executable 实现。

> 验证点：`context_with_system` 的返回值不应写回 pi session。文档语义是请求层生效，但这是卸载保证的前提，
> 必须用真实 session 验证（见 §16）。

### 3.3 历史兼容

整个改造期间，模型只会调用 stock `bash`。Bare 的 tools / resources / skills 都是 bash 里的可执行文件或普通文件，
不是 pi 的自定义 tool。因此 session 历史里只有 bash 的 tool call / tool result。
卸载插件后，原生 pi 仍然认识 bash，这段历史可以正常 resume。没有自定义 tool、没有自定义 prompt 状态需要清理。

## 4. 审批桥

目标：policy 里的 `ask` 不再默认拒绝，而是真的暂停调用，等用户决定。

### 4.1 现状

- `packages/proxy/policy.go` 已有 `Approval` 中间件和 `ApprovalFunc`；
- `bare run` 已接入终端 / TUI 审批；
- `bare mount` 传入 `nil`，所以 `ask` 走 `headless-denied`；
- `mountCmd` 没有 `--approval-sock`。

### 4.2 Bare 侧

新增 `bare mount --approval-sock PATH`：

- `MountOptions.ApprovalSock string`；
- policy 存在时，用 `proxy.UnixApproval(PATH)` 作为 `proxy.Approval` 的回调；
- 每次 `ask`：连 Unix socket，发一行 JSON，等一行决定；
- 连不上 / 连接关闭 / 无 UI：按拒绝处理，并给 bash 非零退出码。

请求/响应：

```json
{"id":"...","tool":"echo:echo","args":{"message":"hi"},"attr":{"session_id":"pi-...","turn_id":"3","cmd_id":"pgid-1234","pid":1234}}
{"id":"...","allow":true,"reason":""}
```

这是宿主无关的协议；任何宿主都能实现自己的审批端。

`proxy.UnixApproval` 要点：

- `net.Dialer.DialContext(ctx, "unix", sock)`，遵守调用方取消；
- 写一行请求后读一行响应；
- 响应中的 `id` 必须匹配，防止串话；
- 任何 I/O 错误都返回 `(false, err)`，由 `Approval` 中间件转成拒绝并记录。

现有 `proxy.handle` 给每条连接 10 分钟 deadline（`packages/proxy/proxy.go`），这也自然限制了人工审批的等待时间。
超时即拒绝，不会永久挂住 bash。

### 4.3 插件侧

- `session_start` 在临时目录建 `net.createServer`，监听 `approve.sock`；把路径传给 `bare mount`。
- 收到请求后：
  - `ctx.hasUI` 为真：`ctx.ui.confirm("Bare 审批", ...)`，展示 tool / args / turn / cmd；
  - print / JSON 模式：拒绝；
  - 用户取消：拒绝；
  - 回复 `{id, allow}`。
- 多个请求排队，一次只弹一个确认。
- `session_shutdown` 关闭 server、删除 socket。

审批是核心治理能力，不是可选项。

> 验证点：`ctx.ui.confirm` 在 bash 工具执行期间是否可用。它在一次 turn 内、bash 正在执行时被调用，
> 按 pi 的 RPC / TUI 语义应当可用；若不可用，降级为 Bare 的 `bare approvals` 终端（插件仍负责传 socket）。

## 5. 归因桥

目标：trace 记到 `(session, turn, cmd)`，并且不需要改写 bash 命令。

### 5.1 现状

- `Attribution` 已有 `SessionID`、`TurnID`、`CmdID`、`PID`、`PGID`；
- `attributor` 用 PGID 查“谁在跑哪条命令”的花名册；
- 只有内置 `bare run` 的 runner 会注册 PGID；
- 外部程序直接连进来时，查不到花名册，统一记成 `TurnID="mount"`、`CmdID="-"`。

### 5.2 turn

插件在 `turn_start` 设置：

```ts
process.env.BARE_TURN = String(event.turnIndex);
```

pi 的 bash 子进程继承 `process.env`（`getShellEnv()` 展开 `process.env`），
Bare 的 `__invoke` 读取 `BARE_TURN`，填进 `ipc.Request.TurnID`。

### 5.3 cmd

不需要插件注入命令 ID。Bare 的 attributor 已经通过 peer PID 得到 **PGID**；
同一条 bash 命令里的所有 tool stub 共享进程组。

在 `proxy.handle` 解析完请求、进入 middleware 链之前：

```go
if attr.TurnID == "mount" && req.TurnID != "" {
    attr.TurnID = sanitizeTurn(req.TurnID)
}
if attr.CmdID == "-" && attr.PGID > 0 {
    attr.CmdID = fmt.Sprintf("pgid-%d", attr.PGID)
}
```

`(session, turn, cmd=pgid)` 就成立了。后台脱离进程组的情况会退化，但不影响权限 / 熔断 / 审批。

### 5.4 透传字段

- `ipc.Request` 增加 `TurnID`（可选）；
- `toolcmd.Invoke` 从 `BARE_TURN` 读取并填入；
- `proxy.handle` 在进入 middleware 链之前合并到 `Attribution`；
- `Trace` 用 turn id 拼文件名前必须清洗 `/`、`..` 等字符，并限制长度。

客户端上报的 turn 只用于审计可读性，不作为权限依据；PID / PGID 仍来自 peer creds。

## 6. 上下文桥

目标：`context/transcript.md` 是真正的上下文；模型删掉的内容下一次就真的不发送；每次有效写入有快照。

### 6.1 持久上下文

`runtime.MountOptions.Persist` 已经存在，context 在 `Persist` 时落到
`~/.local/share/bare/sessions/<id>/context`；但 `mountCmd` 没有暴露它，`--session` 也没有隐含持久化。

需要：

- `bare mount --session ID` 隐含 `Persist: true`（与其 usage 文本“reuse one to resume”一致）；
- 插件用 pi 的 session id 生成 Bare session id：`pi-<sanitize(ctx.sessionManager.getSessionId())>`；
- 没有 session id 时用 `pi-<pid>`；
- mount target 仍可放在临时目录，`$BARE_ROOT/context` 指向持久 context。

这样 pi 重启后同一个 session 仍能 resume Bare 的上下文。

### 6.2 Bare 侧 context API

新增 `bare context` 子命令，读写 Bare 的 transcript，宿主无关：

```bash
bare context read  --dir DIR --json        # 校验/恢复后输出 neutral messages
bare context append --dir DIR --json FILE  # 追加一条/一批 neutral message，校验并快照
bare context check --dir DIR               # 校验，必要时恢复最近快照
```

- 内部复用 `contextguard.Guard`；
- 需要跨进程文件锁：daemon 的 guard 和 CLI 的 guard 都会写；给 `Commit` / `CheckBoundary` 加 `flock`（Linux），非 Linux 退化；
- `Commit` 在持锁后重新扫描 `snapshots/`，把 `seq` 设为已有最大编号，避免 CLI 与 daemon 生成同名快照；
- `--dir` 指向 ready 文件返回的**后端 context 目录**，不是 `$BARE_ROOT/context`（后者在 FUSE 下是挂载视图）。

`read` 的流程：

1. 持锁；
2. `CheckBoundary`：结构非法时恢复最近快照；
3. `ParseTranscript`：JSON 无法解析时也恢复最近快照再读（防御 dirfs 直接篡改）；
4. fantasy message → neutral JSON。

`append` 的流程：

1. 持锁；
2. 读当前 transcript，做**局部追加**：保留已有字节，只在末尾追加新块；需要合并当前 assistant 块时只重写那一块；
3. `Commit` 校验 + 快照 + 原子写。

这样追加不会重排已有 turn id，也不会制造 prompt cache 前缀断裂。

### 6.3 Neutral message schema

Go 侧把 fantasy message 转成 neutral JSON；TS 侧把 neutral 转成 pi-ai message。
这样 Bare 不需要知道 pi 的包，插件也不需要知道 fantasy 的内部结构。

```json
[
  {"role":"user","parts":[{"type":"text","text":"..."}]},
  {"role":"assistant","parts":[
    {"type":"reasoning","text":"...","signature":"..."},
    {"type":"text","text":"...","text_signature":"..."},
    {"type":"tool_call","id":"call_1","name":"bash","arguments":{"command":"ls"},"thought_signature":"..."}
  ]},
  {"role":"tool","parts":[
    {"type":"tool_result","id":"call_1","name":"bash","content":[{"type":"text","text":"..."}],"is_error":false}
  ]}
]
```

可选 part：`image`（base64 + mime_type）。签名类字段（`signature` / `text_signature` /
`thought_signature`）为 provider 多轮连续性保留；Go 侧存进 fantasy 的 `provider_options`，
插件读回时还原成 pi-ai 的对应字段。

v1 覆盖 text / reasoning / tool_call / tool_result / image。`namespace`、`argumentsError`、
provider 私有 raw 字段不在 v1（见 §12）。

### 6.4 插件读写流程

1. `session_start`
   - 起持久 mount（`--session pi-<id>`）；
   - 从 ready 文件拿到 `root` / `socket` / `context`；
   - 设 `BARE_ROOT`；建审批 socket；`active = true`。
2. `before_agent_start`
   - `event.messageType === "user"`：把 `event.prompt` + `event.images` 转成 neutral user message，append；
   - `event.messageType === "custom"`：把 `event.message` 的文本 append 成 user message。
3. `turn_start`
   - 设 `BARE_TURN`。
4. `context_with_system`
   - `bare context read --json`；
   - neutral → pi-ai messages；
   - 返回 `[Bare 系统头, ...transcript 消息]`；
   - 如果 read 失败（transcript 损坏且无法恢复），禁用宿主并 fail open（见 §6.8）。
5. `turn_end`
   - 把 `event.message` + `event.toolResults` 转成 neutral，append 成该轮的 assistant 块。
6. `session_before_compact`
   - 返回 `{ cancel: true }`；
   - 通知用户：“Bare 的上下文由 `context/transcript.md` 管理；删除整轮或编辑 JSON 来裁剪。”
7. 模型在 bash 里编辑 / 删除 transcript 块
   - FUSE：contextguard 在写路径校验；非法写入被拒绝；
   - dirfs：下一次 `bare context read/check` 调用 `CheckBoundary` 恢复最近快照；
   - 下一次请求读取的就是编辑后的文件。

### 6.5 为什么只需要在 `turn_end` 回写

pi 的 turn 定义是“一次模型请求 + 它产生的 tool calls”：

```text
turn_start -> model request -> tool execution -> turn_end -> 下一轮 turn_start
```

所以 `turn_end` 的 append 在下一轮模型请求之前完成；同一轮内不会有第二次模型请求。
不需要在 `message_end` 逐条收集，也不需要处理 assistant / tool result 的到达顺序：

- `event.message` 是本轮最终的 assistant message；
- `event.toolResults` 是本轮所有 tool result；
- 两者按顺序写进同一个 assistant 块。

当前轮的用户消息在 `before_agent_start` 已经写入，`turn_end` 不再写 user，天然没有重复。

### 6.6 并发与顺序

- 所有 context 读写走**同一条串行队列**；`context_with_system` 的读要等前面未完成的 append。
- 队列里的失败不能永久毒化后续操作：标记 `active = false`，后续请求不再转换。
- 模型在 turn 中途编辑 transcript 时，`turn_end` 的 append 要基于最新文件内容做局部追加；
  如果当前轮的 user 块被模型删掉，assistant 块会落到新的 turn id 上。
- steering / queued user 消息会在下一次 `before_agent_start` 触发时 append，作为新的 user 块。

### 6.7 压缩

pi 的自动 / 手动 compaction 与 Bare 的上下文模型冲突。插件取消 `session_before_compact`，
让模型通过删除 transcript 块来管理上下文。

代价：pi 的 footer / context 估算仍按它自己的 session 计算，可能和 Bare transcript 不一致；
Phase 3 可以把 Bare 的 token 估算上报给 pi 状态栏，或把 usage 写到 Bare meter。

**溢出**：`reason: "overflow"` 时取消 compaction 会让该轮失败。v1 的处理是提示用户裁剪 transcript；
不在插件里偷偷截断模型上下文——那会破坏“模型自管理上下文”。

### 6.8 失败处理

以下情况禁用宿主（`active = false`），并通知用户：

- mount 失败、ready 超时、prompt 获取失败、审批 socket 建立失败；
- `bare context read/append/check` 失败；
- transcript 无法解析且没有可用快照。

一旦禁用，后续请求使用 pi 原生 prompt / tools / session。pi 自己持久化了全部消息，
所以这不是数据丢失，只是上下文切回 pi 自己的记录。错误必须对用户可见。

### 6.9 快照与回滚

- contextguard 每次有效写入生成 `context/snapshots/vNNNN.md`；
- 模型可以把某个快照覆盖回 `transcript.md` 回滚；
- 非法编辑写到 `context/last_error`，并在下一个 turn 边界恢复最近快照；
- 这是仓库现有的上下文保护机制，插件不重复实现。

v2 需要补的 Go 侧保护：

- `Validate` 除了 turn marker，还要检查每个块的 JSON 形状（user 是对象、assistant 是数组），
  否则语法损坏会被 FUSE 接受；
- `Commit` 持 `flock` 并重扫快照编号；
- 暴露 `RestoreLatest`，供 `bare context read` 在解析失败时恢复。

### 6.10 pi session 与 Bare transcript 的关系

- pi 的 session 仍然是 TUI 历史、session 恢复、token 统计的宿主记录；
- 模型请求的上下文来自 Bare transcript；
- 模型删除 transcript 的整轮，pi 的 TUI 仍显示那段历史，但下一次请求不再发送——这是 Bare 的模型；
- 卸载后模型上下文回到 pi session；两套历史可能不同步，这是上下文切换，不是数据损坏；
- 在已有 pi session 上首次启用插件时，Bare transcript 是空的，pi 的旧历史不会自动导入。
  v1 建议从新 session 开始；自动 seed 作为后续选项（见 §16）。

## 7. 宿主契约

任何 coding agent 要接 Bare，需要满足：

1. 每次模型请求前可替换 system prompt 和 tool declarations；
2. 可以把工具收窄到只有 bash；
3. bash 继承宿主进程环境变量；
4. 挂载点对 bash 可见；
5. 有一个能给用户弹审批的 UI（或外部审批端）；
6. 有 turn / message 生命周期，用于 transcript 回写和归因；
7. 能在会话启动 / 关闭时管理外部 mount 进程。

pi 的对应关系：

| 契约 | pi 的实现 |
| --- | --- |
| 替换 prompt + tools | `context_with_system` |
| 只允许 bash | 请求头 `toolsAdded: [bash]` + `tool_call` 兜底 |
| 环境变量 | `process.env.BARE_ROOT` / `BARE_TURN`，pi 的 `getShellEnv()` 展开 `process.env` |
| 挂载点可见 | 临时目录（本地 pi）；沙箱宿主需放进共享路径 |
| 审批 UI | `ctx.ui.confirm` / RPC |
| 生命周期 | `session_start` / `before_agent_start` / `turn_start` / `turn_end` / `session_shutdown` |
| mount 生命周期 | `session_start` 起，`session_shutdown` 停；PDEATHSIG 兜底 |

## 8. 插件设计

### 8.1 形态

```text
integrations/pi/
  package.json          # pi package，声明 pi.extensions
  src/index.ts          # 插件：生命周期 + 请求桥 + 审批桥 + context 桥
  README.md
```

`package.json`：

```json
{
  "name": "@bare/pi",
  "pi": { "extensions": ["./src/index.ts"] },
  "peerDependencies": {
    "@earendil-works/pi-coding-agent": "*",
    "@earendil-works/pi-ai": "*"
  }
}
```

- 只用 Node 内置模块 + pi 宿主提供的包；不引入 npm 依赖。
- 所有 Bare 逻辑（mount、policy、contextguard、trace、meter、snapshot）在 Go；TS 只做宿主桥。
- `bare` 二进制是前置依赖；找不到时 fail open。

### 8.2 钩子

| 钩子 | 动作 |
| --- | --- |
| `session_start` | 起 mount；等 ready；取 prompt；建审批 socket；设 `BARE_ROOT` / `active` |
| `before_agent_start` | append 用户 prompt / custom message 到 transcript |
| `turn_start` | 设 `BARE_TURN` |
| `context_with_system` | 读 transcript → pi messages；替换系统头；只声明 bash |
| `turn_end` | 批量 append 本轮 assistant + tool results |
| `tool_call` | 本次请求已转换时只允许 bash，其余 block |
| `session_before_compact` | cancel；提示编辑 transcript |
| `session_shutdown` | 关 socket / 杀 mount / 清理临时目录 / 清环境变量 |

`session_start` 在 startup / new / resume / fork / reload 都会触发；每个会话独立 mount。

### 8.3 伪代码

```ts
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { getCurrentTools, type SystemMessage } from "@earendil-works/pi-ai";
import { spawn, type ChildProcess } from "node:child_process";
import { createServer } from "node:net";
import { openSync, closeSync } from "node:fs";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";

let child: ChildProcess | undefined;
let base = "";
let root = "";
let contextDir = "";
let prompt = "";
let active = false;
let transformed = false;
let approval: ReturnType<typeof createServer> | undefined;
let queue = Promise.resolve();

function enqueue<T>(fn: () => Promise<T>): Promise<T> {
  const run = queue.then(fn, fn);
  queue = run.then(() => undefined, () => undefined);
  return run;
}

export default function (pi: ExtensionAPI) {
  pi.on("session_start", async (_event, ctx) => {
    try {
      const bare = process.env.BARE_BIN || "bare";
      base = await mkdtemp(join(tmpdir(), "bare-pi-"));
      root = join(base, "root");
      const ready = join(base, "ready.json");
      const approveSock = join(base, "approve.sock");
      const log = join(base, "mount.log");
      const logFd = openSync(log, "a");

      const p = await pi.exec(bare, ["prompt", "--cwd", ctx.cwd], { cwd: ctx.cwd, timeout: 5000 });
      if (p.code !== 0 || !p.stdout.trim()) throw new Error(p.stderr || "empty prompt");
      prompt = p.stdout;

      approval = createServer((conn) => handleApproval(conn, ctx));
      await new Promise<void>((resolve) => approval!.listen(approveSock, resolve));

      const sid = `pi-${sanitize(ctx.sessionManager.getSessionId() || String(process.pid))}`;
      child = spawn(bare, [
        "mount",
        "--target", root,
        "--ready-file", ready,
        "--approval-sock", approveSock,
        "--middleware", "trace,context_guard",
        "--session", sid,
      ], { cwd: ctx.cwd, stdio: ["ignore", logFd, logFd], detached: true });
      closeSync(logFd);

      const info = await waitReady(ready, child, 15_000);
      contextDir = info.context;
      process.env.BARE_ROOT = root;
      active = true;
      ctx.ui.setStatus("bare", "Bare host");
      ctx.ui.notify("Bare host active", "info");
    } catch (err) {
      await teardown(ctx);
      ctx.ui.notify(`Bare host not active: ${err}`, "error");
    }
  });

  pi.on("before_agent_start", async (event, ctx) => {
    if (!active) return;
    const parts = event.messageType === "user"
      ? [{ type: "text", text: event.prompt }, ...(event.images ?? []).map(toNeutralImage)]
      : [{ type: "text", text: contentText(event.message) }];
    await enqueue(() => contextAppend(contextDir, [{ role: "user", parts }]));
  });

  pi.on("turn_start", (event) => {
    if (active) process.env.BARE_TURN = String(event.turnIndex);
  });

  pi.on("context_with_system", async (event) => {
    transformed = false;
    if (!active) return;

    const bash = getCurrentTools(event.messages).find((t) => t.name === "bash");
    if (!bash) return; // 压缩/摘要等没有 bash 的请求，不动

    const neutral = await enqueue(() => contextRead(contextDir));
    const head: SystemMessage = {
      role: "system",
      content: prompt,
      toolsAdded: [bash],
      timestamp: 0,
    };

    transformed = true;
    return { messages: [head, ...neutral.map(toPiMessage)] };
  });

  pi.on("turn_end", async (event) => {
    if (!active) return;
    const batch = [toNeutral(event.message), ...event.toolResults.map(toNeutral)];
    await enqueue(() => contextAppend(contextDir, batch));
  });

  pi.on("session_before_compact", (_event, ctx) => {
    if (!active) return;
    ctx.ui.notify("Bare: 编辑 context/transcript.md 来裁剪上下文；已取消 pi compaction。", "info");
    return { cancel: true };
  });

  pi.on("tool_call", (event) => {
    if (!active || !transformed || event.toolName === "bash") return;
    return { block: true, reason: "Bare host: only bash is available. Use $BARE_ROOT." };
  });

  pi.on("session_shutdown", async (_event, ctx) => {
    await teardown(ctx);
  });
}
```

`handleApproval` / `waitReady` / `contextRead` / `contextAppend` / `toPiMessage` / `toNeutral` /
`contentText` / `sanitize` / `teardown` 是插件内的小工具。生产实现还要处理：

- context 调用的失败 → `active = false` + 用户可见通知；
- 审批请求排队，一次只弹一个；
- `session_shutdown` 幂等；`child` 已退出、`base` 已删除时不报错；
- `teardown` 先关审批 server，再杀 mount 进程组，最后删临时目录；
- `detached: true` 让 mount 不接收终端的 Ctrl-C；退出时用 `process.kill(-child.pid, "SIGTERM")`。

### 8.4 mount 生命周期

```text
base = mkdtemp(/tmp/bare-pi-XXXX)
  root/                 <- bare mount --target
  ready.json            <- bare mount --ready-file（必须在 target 外，否则会被 FUSE 遮住）
  approve.sock          <- 审批 UDS
  mount.log
```

- `bare mount` 在 `cwd: ctx.cwd` 下启动，自动发现 `.bare/mcp.json`、`.bare/policy.yaml`、skills。
- ready 文件在 proxy socket 开始监听后写 JSON `{root, socket, session, context}`；插件等它。
- `--session pi-<id>` 隐含持久 context；mount target 仍是临时目录。
- 正常 shutdown：SIGTERM → `Mount.Close` 卸载 FUSE → 插件删 base。
- pi 被 SIGKILL：Bare 在 Linux 上用 `PR_SET_PDEATHSIG` 收到 SIGTERM，正常卸载。

### 8.5 fail open

以下情况保持 `active = false`，pi 原样运行：

- `bare` 不存在或版本不兼容；
- `bare mount` 失败、超时；
- `bare prompt` 失败或输出为空；
- 审批 socket 无法建立；
- pi 里没有 bash；
- context read/append 无法工作。

只在 mount、prompt、审批 socket 都成功后才设 `BARE_ROOT` / `active`。错误必须对用户可见。

## 9. Prompt 契约

插件调用：

```bash
bare prompt --cwd <ctx.cwd>
```

提示词是宿主无关的 Bare 宿主 prompt。大意：

```text
You are Bare, a minimal coding agent. You act through exactly one tool: bash.

Working directory: <cwd>. Every bash call starts here; cd does not persist.
Use `cd dir && ...` or absolute paths.

Your context is context/transcript.md, as JSON: one user block and one assistant
block per turn. What the file says is what is sent next. Delete whole turn blocks
to prune history, or edit the JSON text in place. Keep the session header and turn
markers; invalid edits are rejected and restored from the latest snapshot.
Snapshots are in context/snapshots/; copy one over transcript.md to roll back.

Capability namespace: $BARE_ROOT (exported in every bash call)
  tools/      executable controlled tools; run --help or cat for docs.
              Search with tools/search <query>.
  resources/  read-only data sources.
  skills/     read-only skill packs; read SKILL.md before use.
  context/    your context and snapshots (see above).
  trace/      audit log of controlled tool calls.
  meter       live capability call stats.

Discover with ls/cat; call tools by executing them; compose with pipes.
Use native Unix tools (rg, sed, awk, git, compilers, test runners) for code work.
Large outputs may be truncated by the host; inspect any saved path it reports.
A controlled tool call may pause for approval; a denial returns a non-zero exit code.
End each turn with a short summary.
```

约束：

- 不出现 pi 的名字，不写宿主专属说明。
- 明确 `context/transcript.md` 是模型上下文；不再说“上下文归宿主”。
- 不说 `meter` 是 token/cost；Bare 的 meter 在外部挂载下只统计能力调用，token 统计在 pi 的 footer。
- “每条命令从 cwd 开始、cd 不跨调用”是外部宿主的通用契约；宿主用新 shell 执行每条 bash 即可满足。
- `bare run` 的内置 prompt 与 `bare prompt` 共用 namespace / context 段落，避免漂移。

## 10. Go 侧改动

### 10.1 `bare prompt`

```bash
bare prompt [--cwd DIR]
```

- 输出 external-host prompt；不需要 mount、不需要配置。
- `--cwd` 用于插值工作目录。
- 实现放在 `packages/prompt`（或 `packages/agent/agent/prompt.go` 的导出 helper），
  与内置 agent 共用 namespace / context 文本。
- 这是宿主无关的文本契约，不出现 pi 专用分支。

### 10.2 `bare mount`

- `--ready-file`：proxy `net.Listen` 成功后写 JSON `{root, socket, session, context}`；必须在 target 外。
  实现上给 `proxy.Server` 增加 ready 回调，在 `net.Listen` 成功后调用，避免轮询 socket 文件。
- `--approval-sock`：审批 UDS；`MountOptions.ApprovalSock`；接线 `proxy.UnixApproval`。
- `--session` 隐含 `Persist: true`；`MountOptions.Persist` 已有，只需在 `mountCmd` 传入。
- Linux `PR_SET_PDEATHSIG`：`packages/runtime/pdeathsig_linux.go` + 其他平台 no-op；
  在 `mountCmd` 启动时调用。

### 10.3 `bare context`

- `read` / `append` / `check`；复用 `contextguard`。
- neutral schema 与 fantasy ↔ neutral 转换放在 `packages/context`（或 `packages/agent/transcript`）。
- contextguard 加跨进程 `flock`；`Commit` 持锁重扫快照编号；暴露 `RestoreLatest`。
- `Validate` 增加块级 JSON 形状校验。
- `--dir` 指向 ready 文件返回的后端 context 目录。

### 10.4 归因

- `ipc.Request` 增加 `TurnID`；
- `toolcmd.Invoke` 读 `BARE_TURN`；
- `proxy.handle` 合并到 `Attribution`；
- `Attribution.CmdID` 为空时用 `pgid-<n>`；
- `Trace` 文件名清洗 turn id。

### 10.5 审批

- `proxy.UnixApproval(sock)`；
- `bare mount --approval-sock` 接线；
- 失败 / 无 UI 拒绝；
- 审批决策经 `Trace` 外层中间件记录，不需要单独 sink。

### 10.6 meter（Phase 3）

- 插件在 `message_end` 拿 pi 的 usage；
- 通过 invoke socket 发 usage 请求，或 `bare usage --sock ...`；
- proxy `AddTokens` 更新 meter；
- context stats 由 daemon 的 guard 更新；CLI 的 append 走自己的 guard 时，Phase 3 再同步。

### 10.7 snapshot / undo（Phase 3）

- `bare snapshot begin|end|undo`；
- 插件 `turn_start` / `turn_end` 调用；
- 注册 pi 命令 `/bare-undo`。

### 10.8 不做

- 不加 `bare pi`；
- 不在 Go 里写 pi 启动逻辑；
- 不注册 pi 的 skill / MCP / tool 适配器；
- 不为了让 pi 好看而改 Bare 的目录契约。

## 11. 安装、卸载与清理

### 安装

```bash
pi install ./integrations/pi
# 或发布后
pi install npm:@bare/pi
```

前提：`bare` 在 PATH 中，或 `BARE_BIN` 指向二进制。

### 卸载

```bash
pi remove @bare/pi
# 或删除扩展文件/目录
# 然后 /reload 或重启 pi
```

### 卸载后的状态

- pi 的 `settings.json` / `SYSTEM.md` / `APPEND_SYSTEM.md` / `AGENTS.md` 没有被插件写入；
- pi session 的 prompt/tool patch 没有被插件写入；
- 下一次请求使用 pi 原生 prompt/tools/session 上下文；
- pi 自己持久化了全部消息，卸载后 resume 不丢历史；
- 模型上下文从 Bare transcript 切回 pi session；两套历史可能不同步，这是上下文切换；
- mount、审批 socket、临时目录在 shutdown 清理；SIGKILL 由 PDEATHSIG 兜底；
- Bare 的 transcript / snapshots / trace 留在 Bare 数据目录，用户可单独删除；
- 唯一留下的安装记录由 `pi remove` 删除。

### 已知限制

- 直接删除扩展目录而不用 `pi remove`，pi package settings 可能留下失效条目。
- 非 Linux / 无 PDEATHSIG 时，SIGKILL 可能残留 mount，需要手动清理。
- 卸载后在同一个 pi session 继续对话，模型上下文会从 Bare transcript 切回 pi session；建议新开 session。

## 12. 边界与限制

### TUI 工具列表

插件只改模型请求，不改 pi 的 TUI/tool 列表。`/tools`、启动信息或调试视图可能仍显示 read/edit/write/MCP，
但模型请求里只有 bash，`tool_call` 也会兜底拦截。

要连 UI 一起改，只能 `pi.setActiveTools()`，会持久化工具 patch，破坏卸载零回滚。
界面显示不是治理边界；模型请求与执行边界才是。v1 接受这个显示差异。

### MCP

pi 的 MCP server 仍可能连接，但工具不会出现在请求里；`tool_call` 兜底拦截。行为上模型用不到。
要减少连接开销，用户可以在 pi 配置里禁用 MCP；那是宿主配置，不是插件的必要条件。

### Skills

pi 的 skills 不会出现在请求里；Bare 的 `skills/` 通过 bash 读取。
用户仍可手动 `/skill:name`，pi 会把内容作为输入注入；插件不拦截，模型仍然只有 bash。

### 压缩 / 溢出

pi 的 compaction 被取消；上下文由 transcript 管理。pi 的 footer / context 估算可能和 Bare transcript 不一致。
`reason: "overflow"` 时取消 compaction 会让该轮失败，需要提示用户裁剪。

### provider metadata

neutral schema 会丢掉一部分 provider 私有字段。v1 用签名类字段覆盖 thinking / text / tool call 的连续性；
`namespace`、`argumentsError`、provider raw 字段不在 v1。目标 provider 需要这些字段时再扩展 schema。

### 旧 session

如果 session 里存在 read/edit 等原生工具的调用历史，provider 通常能接受“历史调用过、当前未声明”的工具结果；
不同 provider 不完全一致。建议启用插件时从新 session 开始。

在已有 session 上首次启用插件，Bare transcript 是空的，pi 的旧历史不会自动导入；
v1 不自动 seed（见 §16）。

### 冲突扩展

其他扩展也可能改 prompt/tools；`before_agent_start` 的 forced prompt 会在 `context_with_system` 之后投影，
可能覆盖 Bare 的 head。`tool_call` 仍能拦非 bash，但 prompt 可能被改。Bare host 模式应保持扩展集合最小。

### 沙箱宿主

pi 本地运行时挂载点在 `/tmp`，bash 可见。Gondolin 之类的沙箱可能让 bash 在另一个 mount namespace；
需要把挂载点放进共享 workspace，或在沙箱内启动 mount。v1 不覆盖。

### Windows / macOS

Bare 的 FUSE 是 Linux 能力；其他平台走 dirfs，动态投影和活节点降级。PDEATHSIG 为 no-op。

### 审批 UI

`ctx.ui.confirm` 在 bash 执行期间的可用性需要验证。如果 pi 不允许在 bash 执行中弹窗，
降级为 Bare 的 `bare approvals` 终端；插件仍负责把 socket 传过去。

### meter

trace/call 统计直接可用；token 统计要等插件上报 usage；context stats 在 CLI append 路径下可能滞后。

### snapshot / undo

工作目录快照是 Phase 3；上下文快照由 contextguard 直接提供。

## 13. 测试与验收

### 请求桥

- 模型请求只包含 bash；系统头是 Bare prompt；pi 的 skills/context/tool patch 不出现。
- 无 bash 的请求（压缩/摘要）不被改造。
- `context_with_system` 返回值不写回 session（检查 session 文件）。

### 审批

- policy 配 `ask`；模型调用该工具；
- pi 弹确认；批准 → 命令继续、退出码 0；
- 拒绝 → 命令非零退出、trace 记录 deny；
- print 模式 → 自动拒绝；
- 另一个并行请求排队，不交叉弹窗；
- 10 分钟连接 deadline 到期 → 拒绝，不永久挂住。

### 归因

- trace 的 `turn_id` 等于 pi 当前 turn；
- 同一条 bash 命令里的多次调用共享 `cmd_id=pgid-...`；
- 不同命令 PGID 不同；
- trace 文件名不含 `/`、`..`。

### 上下文

- 模型问“你的上下文在哪” → 指向 `context/transcript.md`；
- 模型删除一整轮 → 下一次请求不再包含该轮；
- 模型编辑 JSON 文本 → 下一次请求使用编辑后的内容；
- 非法编辑 → FUSE 拒绝或 dirfs 恢复快照，`last_error` 有记录；
- snapshot 覆盖 transcript → 下一次请求使用回滚后的上下文；
- pi 重启 / 同一 session resume → Bare transcript 继续；
- `/compact` 被取消并提示；
- 上下文桥写入不会在 pi session 里留下 prompt/tool patch；
- 两轮之间 `context/snapshots` 编号不冲突。

### 集成

- echo MCP：模型只看到 bash；`$BARE_ROOT/tools/echo:add` 可调用；trace 有记录；
- pi 原生 read/edit/MCP 不出现在请求里；强行调用被 `tool_call` block；
- `$BARE_ROOT/skills` 可通过 bash 读取。

### 卸载

- `pi remove` + `/reload`；
- 下一次请求恢复 pi 原生 prompt/tools/context；
- pi session 文件没有被 Bare prompt/tool patch 写入；
- mount、审批 socket、临时目录清理；
- `BARE_ROOT` / `BARE_TURN` 清除。

### 崩溃 / 多会话

- `kill -9` pi → mount 退出、FUSE 卸载（Linux PDEATHSIG）；
- 两个 pi 会话 → 独立 mount、独立 `BARE_ROOT`、独立审批 socket；
- 退出一个不影响另一个。

## 14. 实施顺序

**Phase 1：请求桥 + 审批 + 归因**

1. Go：`bare prompt`、`--ready-file`、`--approval-sock`、`--session` 隐含 persist、PDEATHSIG。
2. Go：`ipc.Request.TurnID`；PGID cmd id；trace 清洗；`proxy.UnixApproval`。
3. TS：`integrations/pi` 的请求头、审批 server、turn env、tool_call 兜底、fail open。
4. 验证：模型只有 bash；审批 allow/deny；trace `(session, turn, pgid)`。

**Phase 2：上下文桥**

1. Go：`bare context read/append/check`；neutral schema；contextguard flock + 快照编号 + JSON 校验 + `RestoreLatest`。
2. TS：`before_agent_start` / `turn_end` 回写；`context_with_system` 读取；取消 compaction。
3. 验证：编辑/删除 transcript、快照回滚、pi 重启 resume、非法编辑恢复。

**Phase 3：meter + snapshot/undo**

1. `bare usage` / proxy usage 请求；插件上报 pi usage。
2. `bare snapshot begin/end/undo`；插件 turn hooks；`/bare-undo`。

**Phase 4：第二个宿主**

用同一份宿主契约接第二个 agent，验证 Bare 不需要改。

## 15. 决策记录

| 决策 | 理由 | 被否决的方案 |
| --- | --- | --- |
| `context_with_system` 每次请求替换 | 不写 pi session，卸载零回滚 | `setActiveTools` / `forceSystemPrompt` 会持久化 |
| 请求头只声明 bash | 保持 Bare 单 bash 接口 | 注册每个 Bare tool，重新引入模型往返 |
| transcript 仍是上下文 | 仓库第二根支柱；模型可编辑/裁剪/回滚 | 宿主自己管上下文，丢失 Bare 的核心 |
| 审批走 socket | 宿主无关；插件只提供 UI | 在 Bare 里写 pi 弹窗，耦合宿主 |
| cmd id 用 PGID | 不改写命令、不做 bash override | 每条命令注入 `BARE_CMD`，污染命令文本 |
| 取消 pi compaction | 上下文由 transcript 管理 | 两套压缩机制互相打架 |
| `turn_end` 批量 append | pi 的 turn 是一次请求 + tool calls，下一轮请求前可见 | 逐条 `message_end` 写，快照过密且顺序复杂 |
| 不写 pi 配置 | 卸载零回滚 | 改 `SYSTEM.md` / `defaultTools` 需要回滚 |
| 不做 `bare pi` | 宿主专用命令把 Bare 耦合到 pi | 每个宿主一个 CLI |
| v1 必做审批 / 归因 / 上下文 | 三条主干不能靠“后续工作”降级 | v1 只做请求桥，主干缺两条腿 |

## 16. 待验证问题

1. `context_with_system` 返回值是否确实不写回 pi session（卸载保证的前提）。
2. `ctx.ui.confirm` 在 bash 工具执行期间是否可用；不可用时的 `bare approvals` 降级。
3. `turn_end` handler 的异步 append 是否一定在下一轮模型请求前完成（按 hook 语义应当如此）。
4. neutral schema 是否足够覆盖目标 provider 的 thinking signature / text signature / tool call thought signature。
5. `bare context` CLI 与 daemon guard 的 flock / 快照编号是否足够；context stats 如何同步到 meter。
6. pi 的 compaction 取消是否影响自动 overflow 恢复；长会话如何提示用户裁剪。
7. `--session` 隐含 persist 后，`bare mount` 的 resume 语义是否与 `bare run` 一致。
8. pi 1.8.0 之后 `context_with_system` / `getCurrentTools` / `turn_end` API 是否稳定。
9. 沙箱扩展（Gondolin）下挂载点和 approval/context socket 的可见性。
10. 是否需要在 `session_start` 把已有 pi session 导入空 transcript（seed）；v1 暂不做。