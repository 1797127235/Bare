# Bare

> A minimal, governable agent runtime in Go where Linux FUSE is the interface.

**Bare** 是一个用 **Go** 编写的极简智能体运行时与能力挂载层。它基于 **Linux FUSE** 把多源外部能力（MCP 服务、本地 Skill 技能包、自定义工具与只读数据源）和运行时状态挂载到同一棵文件系统命名空间。

## 前置工作与差异定位

Bare 站在两个前沿工作的基础上：

- [openai/mcpfs](https://github.com/openai/mcpfs)：将 MCP Server 的 `tools/`、`resources/`、`skills/` 挂载为只读 Linux FUSE / virtio-fs 文件系统（开发者演示原型，无运行循环、会话隔离与权限边界）。
- [microsoft/FreeHand](https://github.com/microsoft/FreeHand)：将 Agent Harness 精简为单 `bash` 工具、极简提示词、可编辑历史文件与每轮计量器（无原生 MCP 挂载、无调用级安全拦截与审批）。

现代 Coding Agent 已经普遍具备大输出落盘、Skill 渐进披露与日志持久化。Bare 聚焦“单 `bash` + FUSE 统一挂载能力”范式下缺失的 3 项系统能力：

1. **管道内调用归因、熔断与人工审批挂起**
   在保留 shell 管道零 LLM 中转组合能力的前提下，Bare 在 FUSE 与本地调用代理层把一条 `bash` 内部嵌套触发的每一次受控工具调用（MCP 工具及自定义工具）归因到具体 `(session, turn, cmd)`，支持工具/参数级 ACL、批量调用熔断，以及命中高危策略时挂起进程等待客户端人工审批（批准则管道继续，拒绝则返回非零退出码）。
2. **模型自管理的上下文文件**
   `context/transcript.md` 就是发给模型的上下文。每轮结束把整段对话（用户、助手、工具调用、工具结果）以 JSON 写进文件，每轮开始读文件，模型删掉的内容下一次就真的不再发送。写入提交前做结构校验，每次有效修改生成一份不可变快照（`context/snapshots/`），用快照覆盖即可回滚。
3. **策略驱动的会话级活命名空间**
   按会话策略动态投影 `tools/`、`resources/` 与 `skills/` 的目录可见性（未授权能力对模型不可见且不可调用），并类似 Linux `/proc` 实时投影 `meter`、`trace/` 等内存态活文件。

## 命名空间设计

```text
$BARE_ROOT/
├── tools/                # [只读/可执行] 按会话策略投影的受控工具（MCP 工具 / 自定义工具），经本地代理审计与审批
├── resources/            # [只读]        按会话策略投影的只读数据源（MCP 资源 / 外部受控数据源）
├── skills/               # [只读]        按会话策略投影的技能目录（本地 Skill 包与 MCP Skills，含 SKILL.md）
├── context/
│   ├── transcript.md     # [受控可写]    模型的上下文：JSON，一轮一个 user 块和一个 assistant 块
│   └── snapshots/        # [只读]        每次有效写入自动生成的不可变快照
├── meter                 # [只读/活节点] 实时投影当前会话 Token、缓存、耗时与调用统计
└── trace/                # [只读/活节点] 按轮次与命令归因的工具调用链与审计视图
```

## 架构概览

```text
外部 Agent (单 bash 工具) / 内置参考 Host CLI (会话 / 审批 / 观测)
         │  POSIX 文件操作 / shell 管道      │ Local IPC / UDS
         ▼                                  ▼
   Linux VFS (/dev/fuse)                Bare CLI
         │                                  │
         └──────────────┬───────────────────┘
                        ▼
            Bare Daemon (单二进制 Go 运行时)
            ├── FUSE VFS 层 (动态投影 / 写校验 / 活节点)
            ├── 能力代理与治理层 (归因 / ACL / 熔断 / 审批挂起)
            ├── Agent Runtime (主循环 / 计量 / 上下文文件 / 工作目录快照)
            └── 本地状态目录 (会话目录 / 上下文快照 / 私有 git 快照仓库)
                        │ Adapter (MCP / Local Skill / Custom Tool)
                        ▼
         MCP Servers / 本地 Skills / 自定义工具与数据源
```

## 目录结构

```text
cmd/bare/            CLI 装配
packages/
  mount/             vfs 抽象 · fuse 后端 · dirfs 后端
  capability/        统一能力模型 · adapters/mcp · adapters/skill
  proxy/             归因 · ACL · 熔断 · 审批
  ipc/               工具桩与代理之间的 UDS 协议
  config/            配置与策略
  agent/             内置 agent：agent 主循环 · runner 执行 bash · model 解析模型
                     · contextguard 上下文写保护 · snapshots 工作目录快照
  runtime/           会话编排：挂载 · 模型 · agent · 快照（内置参考 Host 共用）
  toolcmd/           隐藏的 __invoke / __search 工具桩入口
docs/                设计文档（pi 宿主集成设计稿）
scripts/             端到端测试脚本
```

## 技术栈

- **核心语言**：Go（零 CGO 单二进制交付）
- **文件系统**：Linux FUSE（`hanwen/go-fuse`）+ 本地目录调试后端（共享 VFS 抽象）
- **协议与模型**：官方 MCP Go SDK（`modelcontextprotocol/go-sdk`）+ 多模型提供商 SDK（`charm.land/fantasy`）
- **交互**：内置参考 Host 的 Go 行式 REPL（外部宿主经 `bare mount` 接入）
- **工作目录快照**：系统 git，私有仓库放在数据目录下，项目自己的仓库只读借用
- **评测对比**（规划中，v0.1 推迟）：`benchmarks/` 将提供统一任务集与脚本，在公平基线（开启输出落盘与按需加载的传统 MCP Tool Calling）下量化对比 Token、轮次与成功率边界

## 安装与快速开始

需要 Linux（`/dev/fuse` + `fusermount3`；缺失时自动降级 dirfs 后端）与 Go 1.27+。

```bash
go build -o bin/bare ./cmd/bare
ln -sf "$PWD/bin/bare" ~/.local/bin/bare   # 或 go install ./cmd/bare
```

配置模型（全局 `~/.config/bare/config.yaml`，项目 `.bare/config.yaml` 可覆盖；含 key 的文件建议 chmod 600）：

```yaml
model: myprofile
profiles:
  myprofile:
    model: compat/deepseek-v4.1-flash      # provider/model-id
    base_url: https://your-openai-compatible-endpoint/v1
    api_key: sk-...
```

也可命令行直给：`bare run -m compat/<model> --base-url <url> --api-key <key>`（key 亦可用提供商环境变量）。

```bash
cd your-repo
bare run                           # 行式 REPL；-p "任务" 单轮执行后退出
bare mount --target /tmp/bare-test  # 独立挂载，供外部 bash Agent 复用
```

REPL 内：`/model` `/meter` `/trace` `/snapshots` `/undo` `/session` `/help` `/exit`；Ctrl-C 中断当前轮，空闲时退出。

- `/undo` 把上一轮改过的文件还原成那一轮开始前的样子，新增的文件删掉。快照存在数据目录下的私有 git 仓库里，项目自己的仓库保持原样。
- 恢复会话：`bare run --session <id>`；会话 ID 在 REPL 里用 `/session` 查看。
- 同一个会话同时只允许一个进程运行，第二个进程会直接报错退出。
- MCP 与 Skill 源经 `--mcp mcp.json` / `--skills DIR` 接入（默认探测 `.bare/mcp.json`、`.agents/skills` 等）。

## 当前状态

- [x] 定位收敛与技术选型
- [x] VFS 抽象与 FUSE 挂载原型（`tools/`、`resources/`）
- [x] 能力代理层：调用归因、策略 ACL、熔断与审批挂起
- [x] 上下文文件即上下文：`context/transcript.md` 存整段对话，模型删改即生效，写入有校验与快照
- [x] 会话级动态视图与 `meter`、`trace/` 活节点
- [x] 内置参考 Host：行式 REPL（实时审批 / Trace / 计量 / `/undo`）
- [x] 内置极简 Coding Agent（`bare run`）：bash 工具、模型请求重试、每轮状态行、会话锁
- [x] 工作目录快照与 `/undo`
- [ ] pi 宿主插件（`docs/pi-host.md` 设计稿 v2，尚未实现）
- [ ] 公平基线对比实验（推迟）

## License

MIT
