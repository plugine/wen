# wen —— 轻量级极速 Terminal Agent 产品与技术设计文档

版本：v0.1 设计稿（可直接作为开发依据）
读者：3 年左右经验的 Golang 工程师
目标：读完这份文档，不需要再问"这块怎么做"就能开工。文中不写代码，只给结构、协议、参数、状态机和边界条件。

---

## 0. 一句话定义

`wen` 是一个**单二进制、无会话服务、无沙箱、无项目文档依赖**的终端 Agent：把一句自然语言在 1~5 秒内变为"已执行且已验证"的结果，全过程可审计、可回溯、可简单续接。

它不是 Coding Agent 的缩水版，而是**另一个品类**：面向"每天几十次的琐碎小任务"的一次性 Agent（disposable agent）。

---

## 1. 产品定义

### 1.1 核心场景（验收用例来源）

| 类别 | 示例 | 期望 |
|---|---|---|
| 查询统计 | `wen 这里有多少个文件` | 1 次 shell，2s 内出数字 |
| 条件破坏性操作 | `wen 这里有多少个文件 如果有 js 文件就删除它` | 先统计→列出待删→一次确认→删除→复核 |
| 环境排查 | `wen 谁占了 8080` | 1~2 次 shell，直接给进程名+PID+建议 |
| 文件搬移 | `wen 把 storage 挪到上层 backup` | 确认→移动→复核→记录逆操作 |
| 指代续接 | `wen 算了，挪回来` | 依赖上一场会话摘要，无需重新解释 |
| 多模态 | `wen 看下这个截图里的报错 @err.png` | 路由到 vision 模型 |
| 管道 | `cat err.log \| wen 这什么错` | stdin 作为证据注入 |

### 1.2 明确非目标（写进 README，防止范围膨胀）

- 不做 sub agent / 不做 planner-executor 分层
- 不做 MCP、不做插件系统、不做 LSP、不做代码索引/embedding
- 不读 AGENTS.md / CLAUDE.md / .cursorrules
- 不做长沙箱、容器、seccomp、chroot
- 不做长会话（默认单次任务，最多 12 步）
- 不做交互式 TUI 全屏界面（只有一行状态 + 最终输出）
- 不追求"能改整个仓库"，超过预算就主动放弃并告诉用户改用重型 Agent

### 1.3 成功指标（本地埋点即可统计）

| 指标 | 目标 |
|---|---|
| 冷启动到发出首个 HTTP 请求 | ≤ 60ms（P95） |
| 单工具任务端到端 | ≤ 2.5s（P50）/ 4s（P95） |
| 三工具任务端到端 | ≤ 5s（P50） |
| 系统 prompt + 工具 schema 常驻 token | ≤ 1000 |
| 任务成功率（eval 集） | ≥ 90% |
| 破坏性操作误执行（未确认即执行） | 0，硬指标 |
| 单任务平均成本 | ≤ ¥0.01 |

---

## 2. 交互规范（这一层决定产品手感，优先实现）

### 2.1 输入形态：三种模式

**模式 A：argv 直传（默认）**

`wen` 把 `os.Args[1:]` 中"第一个非 flag token 之后的全部内容"用单空格拼接为任务文本。flag 只允许出现在自然语言之前。

> **必须正视的坑**：不打引号的时候，shell 会先吃掉元字符。`| > < & ; ( ) * ? [ ] $ \` # !` 都有语义；`*` 会被 glob 展开，`!` 在交互式 bash/zsh 会触发历史展开，`#` 在词首会注释掉后边全部内容。argv 传进来的已经是"被 shell 加工过的残余"，程序无法还原。

工程对策（三层，都要做）：

1. **安装 shell 包装**：`wen init` 向 `~/.zshrc` / `~/.bashrc` 追加一段函数。
   - zsh：函数内用 `noglob` 调用真实二进制，并局部关闭历史展开 → 彻底解决 glob 与 `!`。
   - bash：无 noglob，函数内先 `set -f`（禁用 glob）再调用，调用后恢复；同时提示用户 `set +H`。
   - 包装函数还负责把当前 cwd、shell 类型、`WEN_SESSION_HINT` 等通过环境变量传给二进制。
2. **模式 B：裸 `wen` 进入单行/多行 REPL**。自己读原始输入行（`golang.org/x/term` 或 readline 库），完全绕过 shell 解析，元字符 100% 安全。REPL 内保留同一进程，连接已热、上下文已经缓存，第二次提问延迟最低。这是"重度用户"的推荐路径。
3. **模式 C：`wen -` 或管道**。stdin 非 TTY 时读取全部内容：若 argv 有任务文本，stdin 作为"附加证据"（截断到 32KB）；若 argv 为空，stdin 整体作为任务文本。

**启发式告警**：若 argv 中出现明显被展开的痕迹（例如任务文本里出现大量存在的文件路径且原文可能含 `*`，无法判定就不猜），不做还原，只在最终输出末尾给一行灰字提示"复杂符号建议用裸 wen 交互模式"。宁可提示，不要自作聪明改写用户意图。

### 2.2 flag 集合（保持极少）

| flag | 含义 |
|---|---|
| `-y` / `--yes` | 本次全部操作免确认（仍保留硬红线） |
| `-n` / `--dry-run` | 只规划与只读执行，所有写操作一律拒绝并把"已拒绝"回喂模型 |
| `-c` / `--continue` | 载入上一场会话的完整消息尾部（而非仅摘要） |
| `-m` / `--model` | 覆盖模型 |
| `--json` | 机器可读输出（最终结果 +  usage + 审计 id），关闭 spinner |
| `-v` / `--verbose` | 每个工具调用打印一行永久日志（调试用） |
| `--no-audit` | 本次不落盘（仍打印 usage） |
| `--max-steps` / `--timeout` | 覆盖预算 |

子命令（与 NL 输入区分：这些是保留词，出现在第一个 token 时走子命令分支）：
`wen init` / `wen log [id]` / `wen sessions` / `wen undo [id]` / `wen memo [ls|search|edit|rm]` / `wen config` / `wen doctor` / `wen version`。

> 保留词冲突处理：`wen log 一下这个函数` 会被误判。规则：只有当保留词后**没有额外 token**，或者后续 token 全部是合法 flag/ID 时才当子命令；否则一律当自然语言。并提供 `wen -- <任意文本>` 强制 NL。

### 2.3 过程呈现：一行状态，不刷屏

TTY 下全程只占**一行**，用 `\r` + 清行重绘，80ms 一帧：

```
⠹ 删除 js 文件 · shell rm · 3/12 步 · 2.1s
```

组成：spinner + **当前动作短句** + 当前工具名 + 步数 + 耗时。

关键设计：**动作短句不额外调模型**。每一个工具的参数里强制带一个 `intent` 字段（≤ 16 个汉字，模型必填），状态行直接用它。这样"一句话总结带过"是零额外延迟、零额外成本的。

- 宽度处理：按终端宽度截断，CJK 用 `go-runewidth` 计算列宽，避免折行导致多行残留。
- 终端宽度变化：监听 SIGWINCH 更新宽度。
- 非 TTY / `--json`：不输出 spinner，只在结束时输出一行结果（或 JSON）。
- 审批的时候状态行让位给审批行，审批结束之后恢复。
- 退出前必须清行，保证 shell 提示符干净（panic 路径也要用 defer 恢复终端状态）。

### 2.4 审批交互（核心体验，按需求精确定义）

只读操作**永不询问**。涉及创建/修改/删除文件、或者副作用命令的时候，暂停并打印一行（最多两行）：

```
? 删除 3 个文件: ./a.js ./b.js ./c.js  [Enter=允许 a=本类全允许 A=全部允许 n=拒绝]
```

按键语义（读取单字节，无需回车以外的确认）：

| 输入 | 语义 | 作用域 |
|---|---|---|
| Enter / `y` | 允许这一次 | 单次 |
| `a` | 允许**这一类**操作（如"删除文件"、"修改文件"、"网络写"） | 本次进程 |
| `A` | 允许全部副作用操作 | 本次进程 |
| `n` / Esc | 拒绝 | 单次 |
| `d` | 展开详情（完整命令 / diff 预览）后再问 | — |
| Ctrl-C | 中止整个任务 | — |

- `a` / `A` **绝不持久化**，进程退出即失效。想长期免确认只能显式改配置或 `-y`。
- 拒绝时不是简单中止：把"用户拒绝了此操作，原因：未提供"作为工具结果回喂模型，让它改用只读方案或给出结论。若模型连续两次被拒，直接结束并输出"已取消"。
- 非 TTY 且无 `-y`：遇到副作用操作直接失败，退出码 3，stderr 说明原因。**默认 fail-closed**。
- 批量合并：同一类别、同一目录、同一批次的操作允许模型合并成一次调用（如一次 `rm` 删 3 个文件），审批只问一次。系统 prompt 里明确要求"破坏性操作尽量合并为一次调用，并在 intent 中写清数量"。

### 2.5 最终输出规范

- 默认 ≤ 10 行、≤ 400 字。先给结论/数字，再给必要明细。
- 禁止输出思考过程、禁止复述用户需求、禁止"好的，我来帮你…"、禁止结尾套话。
- 轻量 markdown 渲染（粗体、行内 code、列表、简单表格），不引入重型渲染库；非 TTY 输出纯文本。
- 末尾一行灰色 footer：`2.3s · 3 tools · 1.4k tok · ¥0.003 · wen log 01J…`
- 有文件变更时追加一行：`变更: 3 删除 / 1 修改（wen undo 01J…）`

### 2.6 退出码

`0` 成功；`1` 任务失败（模型判定未完成或工具不可恢复错误）；`2` 用法错误；`3` 需要确认但无法确认；`4` 预算耗尽；`5` 网络/鉴权错误；`130` 用户中断。

---

## 3. 系统架构

### 3.1 进程模型

单进程、单任务、无常驻 daemon。并发只用于三件事：启动预热、UI 渲染、审计异步落盘。Agent 主循环严格串行（工具串行执行，保证审批与因果顺序）。

### 3.2 模块图（逻辑分层）

```
cmd/wen            入口、flag、子命令分发、退出码、信号
 └─ app            一次任务的编排器（Orchestrator）
     ├─ input      argv/REPL/stdin 归一化、@file 展开、保留词判定
     ├─ config     配置加载/合并/校验、凭证解析
     ├─ context    ContextBuilder：system prompt + 环境快照 + 会话摘要 + 记忆片段
     ├─ llm        OpenAI 兼容客户端：流式、tool_calls 累积、usage、重试、模型路由
     ├─ agent      ReAct 状态机、预算、循环检测、验证阶段
     ├─ tools      shell / read / write / edit / delete / ls / memo
     ├─ policy     风险分级、硬红线、审批会话状态
     ├─ ui         spinner、审批、渲染、TTY 能力探测
     ├─ audit      events.jsonl、meta、index、blob、脱敏、GC
     ├─ session    最近 10 场摘要读取与压缩、undo 记录
     └─ memory     markdown 记忆写入/检索/去重/衰减
```

依赖方向单向向下，`agent` 只依赖接口（`LLMClient`、`ToolRegistry`、`Approver`、`Recorder`），便于用 fake 做无网络单测。

### 3.3 一次任务的时序（含预热）

1. **T+0ms**：解析 argv；判定 TTY；启动 spinner（先转起来，用户立刻看到反馈）。
2. **并行启动**（goroutine）：
   - 加载配置 + 凭证
   - 建立 HTTPS 连接（提前 TCP+TLS 握手，甚至发一个极小的 warmup 请求或是直接 pre-connect；连接池保活）
   - 采集环境快照（cwd、git 分支/dirty、OS、目录条目数上限 200）
   - 读 index.jsonl 尾部 → 会话摘要
   - grep 记忆（用任务文本关键词，命中则取 top 5 行）
3. **T+40ms**：ContextBuilder 组装消息数组，落 `request` 审计事件。
4. **T+50ms**：发起流式 chat 请求。
5. **首 token 到达**：若模型先输出 `intent`/工具调用，立刻更新状态行。
6. 工具调用 → policy 分级 → 必要时审批 → 执行 → 结果截断 → 落审计 → 回喂。
7. 循环一直到模型给出最终答案或是触发终止条件。
8. **验证阶段**（见 4.6.4）：工具级后置校验已在每步做完；此处按需做一次 LLM 复核。
9. 输出结果 + footer；异步写 meta/index/memory；进程退出（不等异步完成，但用带超时的 flush，最多 150ms）。

---

## 4. 模块详细设计

### 4.1 配置与凭证

**优先级**：flag > 环境变量 > 项目级 `.wen.toml`（可选，仅允许非安全项）> `~/.wen/config.toml` > 内置默认。

安全相关项（`auto_allow`、`hard_block` 关闭、`yes`）**不允许**来自项目级配置，防止克隆一个恶意仓库就被提权。

凭证：`WEN_API_KEY` 优先；否则 `~/.wen/credentials`（0600）；否则 `wen init` 引导写入。任何日志/审计中 API key 一律替换为 `sk-***`。

关键配置项见附录 A。

### 4.2 模型客户端（OpenAI 兼容）

**端点**：`{base_url}/chat/completions`，`base_url` 形如 `https://dashscope.aliyuncs.com/compatible-mode/v1`。

**模型名**：用户说的"qwen 3.8 flash"以实际服务为准，配置项 `model` 默认写 `qwen-flash`，`wen doctor` 会拉 `/models` 校验模型名是不是存在并给出可用列表。别在代码里硬编码模型名。

请求要点：

| 字段 | 取值 | 原因 |
|---|---|---|
| `stream` | true | 首 token 即可驱动状态行 |
| `stream_options.include_usage` | true | 流式下拿 usage，用于成本与审计 |
| `tools` | 7 个 function schema | 见 4.4 |
| `tool_choice` | `auto`（验证阶段用 `none`） | |
| `parallel_tool_calls` | false | 串行执行 + 审批顺序可控，且降低模型出错率 |
| `temperature` | 0.2（验证阶段 0） | 稳定优先 |
| `max_tokens` | 1024（最终答案 512） | 抑制废话，控延迟 |
| `enable_thinking` | false | **关键**：Qwen3 系列混合思考，必须显式关闭；OpenAI 兼容模式下作为顶层/extra body 字段传（DashScope 兼容模式接受该字段）。若服务端报未知字段，降级为不传并改用非思考型号 |
| `stop` | 不设 | 避免截断 tool_call |

**流式解析细节（容易踩坑，务必写单测）**：
- `tool_calls` 分片到达：按 `index` 聚合，`function.name` 只在首片出现，`arguments` 是**字符串拼接**，可能是不完整 JSON，必须等 `finish_reason=tool_calls` 后再解析。
- 有的实现会在 `arguments` 里夹带空串/空白，解析前 trim。
- `reasoning_content` 字段若出现（思考没关干净），**只落审计，不显示、不回喂**。
- 一次响应里可能同时有 content 和 tool_calls：content 当作"过程说明"，只取首句用于状态行，不进最终输出。
- usage 在最后一个 chunk（`choices` 为空数组）里，注意不要越界。
- 服务端 SSE 心跳/`: comment` 行要忽略；`data: [DONE]` 结束。

**重试策略**：
- 可重试：连接错误、429、5xx、流中断（未产出任何 tool_call 时）。指数退避 200ms/600ms，最多 2 次，带 jitter。
- 不可重试：401/403（直接提示检查 key）、400（打印服务端 message，通常是 schema 或参数问题）。
- **流已产出部分 tool_call 后中断**：不重试整轮，而是把"上一轮工具调用未完成"作为一条 system 提示注入，重新发起本轮（幂等风险由 policy 保证：副作用工具重试前必须重新审批）。
- 首字节超时 8s，整体单轮超时 30s（可配）。

**多模态路由**：
- `read` 工具遇到图片（按魔数判定 png/jpg/webp/gif，且 ≤ 5MB）时，返回文本说明"图片已加载"，同时把图片以 base64 data URL 形式**追加为一条 user 消息**（`content` 数组含 `image_url`）。原因：OpenAI 协议中 `role=tool` 消息不支持图片内容，必须走 user 消息。这是必须实现的 workaround。
- 该轮及后续轮切换到 `vision_model`（默认 `qwen-vl-flash` 或 `qwen3-vl-flash`，配置项）。
- `@path` 语法：输入层扫描 `@` 开头的存在路径，文本文件直接内联（≤ 8KB），图片走上边的路径。
- 若用户未配 vision 模型而任务含图片：明确报错并给配置提示，不要静默丢弃图片。

**成本计算**：本地 `pricing.toml`（模型 → 输入/输出/缓存命中单价，单位元/千 token），usage 里有 `prompt_tokens_details.cached_tokens` 时按缓存价计。价格表可以更新，缺失的时候成本显示 `—` 而不是 0。

### 4.3 上下文构建器（ContextBuilder）

消息数组结构（顺序固定，为了 prompt cache 命中）：

| # | role | 内容 | 是否稳定 | 预算 |
|---|---|---|---|---|
| 1 | system | 核心人格 + 规则 + 工具使用纪律 + 输出规范 | **字节级稳定** | ≤ 500 tok（v3 实测 ≈490，见 design-fast.md §4.1） |
| 2 | system | 环境快照（OS/shell/cwd/git 分支/顶层目录概览 + 本次预算上限） | 易变 | ≤ 250 tok |
| 3 | system | 最近会话摘要（分级，见 4.8） | 易变 | ≤ 900 tok |
| 4 | system | 记忆命中片段（grep top 5，每条一行） | 易变 | ≤ 200 tok |
| 5 | user | 任务文本（+ stdin 证据 + @file 内联） | — | ≤ 8k tok |

**为何把易变内容放在 1 之后**：隐式前缀缓存只能命中"从头开始完全一致"的部分。把稳定规则放最前，环境和会话放后面，能够让第 1 段稳定命中缓存，降低首 token 延迟。

**system prompt 写作纪律**（这是产品资产，需要反复打磨，给出骨架要点）：
- 身份一句话：终端里的一次性执行 Agent，直接动手，不解释计划。
- 硬规则 6~8 条：能一条命令解决就一条；破坏性操作合并成一次调用；每个工具必填 intent（≤16 字）；改完必须验证；不确定就先只读探查；超出能力/预算就明说做不到；最终答案 ≤ 8 行、无寒暄、无思考过程；别臆造路径与数字，数字必须来自工具输出。
- 不写 few-shot 长示例（吃 token 吃延迟）。最多 1 个 3 行的极短示例演示"统计+条件删除"的调用节奏。
- 工具纪律靠 schema description 承载，而不是 system prompt 重复。

**环境快照采集**（全部有超时，总预算 30ms）：
- cwd、HOME、OS/arch、shell 名
- git：`git rev-parse --abbrev-ref HEAD` + `--show-toplevel`（超时 20ms，失败即跳过，不报错）
- 顶层条目：`os.ReadDir` 取前 60 个名字 + 目录标记，超过则标注 `…(+N)`
- **不递归、不算大小、不读文件内容**。这是与重型 Agent 的关键差别。
- 结果按 cwd+mtime 缓存 5s（REPL 模式复用）。

### 4.4 工具层（7 个，schema 见附录 B）

统一约定：
- 每个工具都有 `intent`（string，必填，≤16 字，用于状态行）。
- 返回统一结构：`ok`、`summary`（一行，给模型看）、`data`（结构化文本）、`error`、`meta`（耗时/截断标记/退出码）。
- 所有路径参数：相对路径基于 cwd 解析；解析后取绝对路径；**不做 chroot**，但越界（cwd/git root 之外）会被 policy 升级风险等级。
- 输出截断：单工具输出上限 8KB（head 2KB + tail 5KB + 中间省略提示，并告知模型"可用更精确命令缩小范围"）。完整输出落审计 blob，模型可通过 `read` 该 blob 路径拿全文（这是个很实用的逃生阀）。

**① shell** —— 主力工具
- 参数：`command`、`timeout_ms`（默认 20000，上限 120000）、`cwd`（默认任务 cwd）。
- 执行：`bash -c`（**不用 `-l`**，登录 shell 会加载 profile，慢 100~300ms 且环境不可预测；需要的时候配置开启），启用 `pipefail`。
- 环境净化：注入 `PAGER=cat GIT_PAGER=cat NO_COLOR=1 TERM=dumb CI=1 DEBIAN_FRONTEND=noninteractive`，stdin 接 /dev/null，防止 pager/交互卡死。
- 进程组：`Setpgid=true`，超时/取消时 `kill(-pgid, SIGTERM)` → 200ms 后 `SIGKILL`，避免留下孤儿子进程。
- 返回：exit code、stdout/stderr 合并（保留交错顺序）、耗时。非 0 退出**不是致命错误**，作为观察结果回喂模型让它自纠。
- 风险：由 policy 静态分析决定（4.5）。

**② read**
- 参数：`path`、`offset`（行，1-based）、`limit`（默认 400 行）。
- 文本：带行号返回（`  12→内容`），便于后续 `edit` 精确定位；二进制检测（前 8KB 含 NUL 或非 UTF8 比例高）则拒绝并提示。
- 图片：走多模态路径。
- 大文件：> 1MB 只读指定范围，并告知总行数。
- 风险：只读（但读 `.env`、`id_rsa`、`~/.aws/credentials` 等敏感路径要审批，且审计脱敏）。

**③ write**
- 参数：`path`、`content`、`mode`（`create`/`overwrite`/`append`，默认 create）。
- `create` 时若文件已经存在 → 返回错误，让模型改用 overwrite（防误覆盖）。
- 自动创建父目录（这本身是副作用，审批文案要写明"将创建目录 X"）。
- 原子写：同目录临时文件 + `fsync` + `rename`，保留原文件权限；overwrite 前把原内容存入审计 blob（供 undo）。
- 后置校验：写完 `stat` 比对大小 + 内容 hash，不一致即报错。
- 审批展示：新建显示行数/字节数；覆盖显示 unified diff（最多 20 行，超出折叠）。

**④ edit**
- 参数：`path`、`old`、`new`、`replace_all`（默认 false）。
- `old` 必须在文件中**唯一匹配**（否则报错并返回候选行号，让模型补充上下文）。允许配置"忽略首尾空白差异"的宽松匹配。
- 存在的意义：改一行不必重写整文件，**省 token 省延迟**，这是极速 Agent 的关键工具，别为了"工具少"砍掉它。
- 后置校验：替换后重新读取确认命中次数与预期一致。
- 审批：展示 diff。

**⑤ delete**
- 参数：`paths`（数组，支持一次多个）、`recursive`（默认 false）。
- **默认移入回收站**：`~/.wen/trash/<session-id>/<原绝对路径哈希>/`，同时记录原路径与元数据。这让 `wen undo` 和"算了，挪回来"变得可靠。
- 目录删除需 `recursive=true`；符号链接只删链接不动目标。
- 硬红线：cwd 与 git root 之外的路径、`/`、`$HOME` 本身、`.git` 目录 → 直接拒绝（不是审批，是拒绝）。
- 后置校验：原路径必须不存在，回收站条目必须存在。
- 注意：模型也可能用 `shell rm` 绕过回收站。policy 对 `rm` 一律按 destructive 处理并审批，审批文案提示"不可恢复"，但**不静默改写用户/模型命令**。

**⑥ ls**
- 参数：`path`、`depth`（默认 1，上限 3）、`glob`（可选）、`include_hidden`。
- 返回：条目名 + 类型 + 大小 + 修改时间（相对时间），上限 300 条，超出给统计与截断提示。
- 存在的意义：比 `shell ls` 输出更结构化、更省 token、跨平台一致，且天然只读免审批。

**⑦ memo** —— 记忆读写
- 参数：`action`（`search`/`append`）、`query` 或 `content`、`scope`（`project`/`global`）。
- `search`：对 `~/.wen/memory/*.md` 做 grep（优先 `rg`，无则内置正则逐行扫），返回命中行 + 文件名 + 行号，上限 20 行。
- `append`：追加一条带时间戳和作用域的单行条目。写 `~/.wen` 内部**不需要审批**（自己的状态目录）。
- 为什么不用 shell grep：专用工具让模型行为更稳定，schema 比"教它拼 grep 命令"更省 prompt。

> 工具总数 7，schema 总量控制在 ~550 token。任何新工具提案的门槛：能否用现有 7 个组合完成？能，就不加。

### 4.5 风险引擎和审批（policy）

**分级**：`ReadOnly` / `Mutating`（创建、修改、移动）/ `Destructive`（删除、覆盖、不可逆）/ `External`（网络写、安装、git push、sudo）/ `Blocked`。

**shell 命令静态分析**（用 `mvdan.cc/sh/v3/syntax` 解析 AST，不要用正则硬撸）：
1. 解析失败（语法怪/动态构造）→ 保守判为 `Destructive`。
2. 遍历所有命令节点，包括管道、`&&`/`||`、子 shell、命令替换、`eval`、`xargs`、`find -exec`。**任一子命令等级最高者决定整体等级**。
3. 只读白名单（命令 + 参数双重判定）：`ls cat head tail wc rg grep find(无 -delete/-exec) fd stat file du df ps lsof netstat ss which env printenv date echo pwd tree jq yq sed(无 -i) awk(无重定向) git(status/log/diff/show/branch/rev-parse) docker(ps/images/logs/inspect) npm(ls/view) go(list/version/env) ruby(-v) python(--version)` 等。
4. 重定向：`>` / `>>` 目标路径存在即视为写操作，按目标路径判级。
5. 升级触发：`sudo`、`su`、`chmod`、`chown`、`kill`、`mv`（跨目录）、`rm`、`dd`、`mkfs`、`curl|wget` 管道到 shell、`npm i -g`、`pip install`、`git push/reset --hard/clean -fd`、`docker rm/rmi/system prune`、`truncate`、`>` 覆盖已有文件。
6. **硬红线（Blocked，`-y` 也不放行）**：`rm -rf /` 及其等价形式、对 `/dev/sd*`/`/dev/nvme*` 写、`mkfs`、`dd of=/dev/*`、fork bomb、`shutdown/reboot`、`chmod -R 777 /`、`git push --force` 到 main/master、删除 `.git`、`curl … | sh` 且域名不在白名单。命中直接拒绝并把原因回喂模型。
7. 路径作用域：写/删目标在 cwd 或 git root 之外 → 至少 `Destructive` 且审批文案高亮"越界路径"。`A`（全允许）也不能跳过越界提示的**显示**，但可跳过等待——这点做成配置 `outside_cwd: ask|allow_with_A|block`，默认 `ask`（即 A 也仍要问，安全兜底）。

**审批会话状态**：`allowAll bool`、`allowCategories set`、`allowedPaths set`（可选，`a` 时记录目录）。进程内内存态，不落盘。

**审计**：每一次审批决策（含按键、等待耗时、展示文案）都是一条事件。这是"易审计"的核心价值之一。

### 4.6 Agent 循环（严谨性的落点）

#### 4.6.1 状态机

```
Init → BuildContext → RequestLLM → (StreamReceive)
   ├─ 有 tool_calls → For each: Policy → [Approve] → Execute → PostVerify → Record → 回喂 → RequestLLM
   ├─ 无 tool_calls 且有 content → VerifyGate
   └─ 错误 → Retry / Degrade / Fail
VerifyGate → (need_repair? → 注入一条修复指令 → RequestLLM，最多 1 次) → Finalize
Finalize → 输出 + 异步落盘（meta/index/memory/undo）
```

#### 4.6.2 预算（超了必须优雅收尾，不是崩）

| 预算 | 默认 | 超限行为 |
|---|---|---|
| 工具调用步数 | 12（软阈值 8） | 软阈值时注入"还剩 4 步，请尽快收敛"；硬阈值时强制 `tool_choice=none` 让模型总结现状 |
| 墙钟时间 | 60s | 同上，强制收尾 |
| 累计 token | 40k | 强制收尾 |
| 单任务成本 | ¥0.10 | 强制收尾 + 提示 |
| 同一错误自纠次数 | 2 | 放弃该子目标，如实报告 |

强制收尾的措辞要求：明确说"未完成"和"已完成到哪一步"，绝不假装成功。

#### 4.6.3 循环检测

对 `工具名 + 归一化参数`（路径绝对化、空白折叠、命令去注释）做 hash：
- 同 hash 第 2 次且上次结果相同 → 注入提示"你在重复同一操作且结果未变，请换方法或结束"。
- 第 3 次 → 直接终止，退出码 1，输出"检测到循环，已中止"。
- 额外检测"只读探查打转"：连续 4 次只读工具且无新增信息（输出 hash 相同）→ 同样注入收敛提示。

#### 4.6.4 二次验证（三层，成本递增，按需启用）

**第 1 层：工具级后置校验（永远开启，零 LLM 成本）**
- write/edit：重读 + hash/命中数校验
- delete：原路径消失 + 回收站存在
- shell 中的 `mv`/`cp`：由 policy 解析出源/目标，执行后自动 stat 两端（这是"轻量严谨"的关键小技巧）
- 校验失败 → 工具结果标 `ok=false` 并附具体差别，模型自然会修。

**第 2 层：声明式证据校验（廉价，规则驱动）**
最终答案里若出现数字/路径断言，检查这些数字是不是出现在本轮某个工具输出中。没出现 → 判为"无证据断言"，注入一次提示要求核实。用正则抽数字 + 在工具输出全文里查找即可，误报可接受（只多一轮）。

**第 3 层：LLM 复核（`verify: auto` 默认）**
触发条件（满足任一）：
- 本轮有 Mutating/Destructive 操作
- 步数 ≥ 3
- 任务文本含"删除/移动/覆盖/替换/全部/所有"等批量语义词

不触发（保延迟）：纯查询、单工具、只读。

复核实现：**同一次请求里完成**优先——在系统 prompt 中要求模型在给出最终答案前先自行核对；仅当上述触发条件命中且 `verify=always` 或高风险（Destructive）时，才发一次独立的轻量复核请求：
- 输入：任务目标 + 动作清单（工具名+关键参数+结果摘要，≤ 800 token）+ 最终答案 + 后置校验结论
- `tool_choice=none`、`max_tokens=120`、`temperature=0`
- 输出固定 JSON：`{"pass":bool,"issue":"…","repair":"…"}`
- `pass=false` → 把 `repair` 作为一条 user 指令注入，回到主循环，**最多 1 次**修复轮。修复后不再复核（防无限）。
- 复核耗时目标 ≤ 600ms；`verify=off` 可关。

审计里必须能看出"验证做了什么、结论是什么"，这是产品可信度的来源。

### 4.7 终端 UI

- TTY 探测：`term.IsTerminal(stdout)`；`TERM=dumb` 或 `NO_COLOR` 时降级为无 ANSI 纯文本。
- 渲染器持有一个"当前行状态"，所有输出（审批、最终结果）都必须先清行再打印，避免残留。
- spinner 帧率 80ms，独立 goroutine + channel 更新文案，退出用 context 取消并等候最后一帧清理完成。
- 信号：SIGINT 第一次 → 取消当前工具/请求，打印"已中断（部分完成）"并落审计；1s 内第二次 → 立即 `os.Exit(130)`。SIGTERM 同第一次行为。
- panic recover：恢复终端（退出 raw mode、显示光标、清行），打印简短错误 + 审计 id，退出码 1。**终端状态绝不能被搞坏**。
- 宽度/CJK：所有截断按显示列宽算。
- Windows：v0.1 只保证 macOS/Linux；Windows 走 WSL，代码里保留 `runtime.GOOS` 分支点（shell 用 `cmd /c`、进程组用 Job Object）但不在首版实现。

### 4.8 会话上下文（最近 10 场）

**存储**：`~/.wen/index.jsonl`，每场任务结束追加一行（含 flock 排他锁，防并发 REPL/多终端相互踩）。字段见附录 C。

**读取**：从文件尾部反向扫描（按块读，不整文件加载），取最近 30 行，接着按作用域筛选：
- 优先同 `project`（git root，无 git 则 cwd）
- 不足 10 条时补最近的其它项目条目，并标注 `[其它项目]`
- 上一场会话**不管项目**都优先纳入（"算了，挪回来"可能发生在 cd 之后）

**分级注入（关键设计，控 token 又保指代能力）**：

| 层级 | 内容 | 预算 |
|---|---|---|
| 最近 1 场 | 目标原文 + 结果 + **结尾提问与短回复指引** + **最终答复**（≤500 字节）+ **完整动作清单**（命令/路径/变更前后）+ **逆操作提示** + 时间距今 | ≤ 500 tok |
| 最近 2~3 场 | 目标 + 结果 + 涉及路径（最多 5 个） | 各 ≤ 80 tok |
| 最近 4~10 场 | 一行：`[3h前] 目标 → 结果(成功/失败)` | 各 ≤ 30 tok |

**逆操作提示（undo hint）**：Finalize 时由规则生成，不靠模型：
- move：记录 `from → to`，逆操作 = 反向 move
- delete：记录回收站路径，逆操作 = 还原
- write/edit：记录 blob 路径，逆操作 = 还原原内容
- create：逆操作 = delete

`wen undo [id]` 直接按逆操作清单执行（仍需审批，且先做"当前状态是否与预期一致"的前置检查，不一致就拒绝并说明）。

**`-c/--continue`**：除摘要外，额外载入上一场最后 6 条消息（含工具结果，截断后 ≤ 2k token），用于真正的多轮追问。

**"算了，挪回来"的解析路径**：最近 1 场的动作清单里有 `mv storage ../backup/storage` 与逆操作提示 → 模型直接生成反向操作 → 审批 → 执行 → 后置校验。全程不需要额外 LLM 调用，1~2s 完成。

**"要"的解析路径（短回复续接）**：索引除首行 `result` 外还存完整最终答案 `answer`（≤900 字节）。上一场若以提问结束（末行以 ？/? 结尾或含"需要我/要不要/请确认"等），tier1 在"结果"行后紧跟`上一场以提问结束: …`与短回复指引——位置先于答复与动作清单，整块被预算截断时提问仍存活。系统规则 10 要求模型把"要/好/不用/继续"等短回复理解为对该提问的答复并直接执行，不反问。

### 4.9 记忆机制

**文件布局**：
```
~/.wen/memory/global.md
~/.wen/memory/<project-slug>.md      # slug = git root 绝对路径的短哈希 + basename
```
纯 markdown，人类可读可手改，一行一条，格式：
`- [2025-06-01T12:00Z] [scope] [tag] 内容`

**自动写入（Finalize 后异步）**：
- 触发条件：任务成功且满足任一——用户显式讲"记住/以后/都这样"；发生了文件变更；模型在最终答案里给出了可复用结论；出现了环境事实（如"本项目用 pnpm 不用 npm"）。
- 抽取方式：**不额外调模型**。优先用规则（变更清单、用户原话中的偏好句式）；只有当任务步数 ≥ 3 且无规则命中的时候，才发一次 `max_tokens=100` 的抽取请求（异步，不阻塞用户看到结果）。
- 每条 ≤ 120 字，只记"事实/偏好/位置/坑"，不记流水账（流水账在 index.jsonl 里）。
- 去重：归一化后计算 simhash 或简单 trigram 相似度，> 0.85 视为重复，只更新时间戳与命中计数。
- 容量：每文件上限 200 条 / 32KB。超限淘汰"最久未命中 + 最旧"的条目，淘汰前归档到 `memory/archive-<year>.md`。
- 敏感信息过滤：命中密钥/token/密码正则的条目一律不写。

**检索**：
- 启动时用任务文本提取关键词（去停用词、保留标识符/路径/技术词，最多 6 个），grep 记忆文件，取 top 5 注入上下文（4.3 第 4 段）。
- 命中即更新该条的 `last_hit`（异步、批量，避免每次任务都重写文件）。
- 模型也可主动 `memo search`。
- 用户可 `wen memo ls/search/edit/rm`，`edit` 直接 `$EDITOR` 打开文件。

**记忆写入不需要审批**（写自己的状态目录），然而要在 footer 提示 `+1 记忆`，让用户知道发生了什么——透明比静默更重要。

### 4.10 审计与存储

**目录**：
```
~/.wen/
  config.toml
  credentials              0600
  index.jsonl              会话索引（追加）
  index.lock
  sessions/2025-06-01/01J…/
    meta.json              目标、结果、状态、usage、成本、耗时、模型、变更清单、undo
    events.jsonl           全过程事件流（唯一真相源）
    messages.json          最终消息数组快照（便于复现/回放）
    blobs/001.txt …        被截断的完整工具输出、文件覆盖前原文
  trash/01J…/…             回收站
  memory/*.md
  cache/env.json
  logs/wen.log             程序自身错误日志（非任务过程）
```

**events.jsonl 事件类型**（每行一个 JSON，带单调序号 + 相对起始毫秒）：
`task_start` / `context_built`（含各段 token 估算）/ `llm_request`（模型、参数、消息摘要 hash）/ `llm_first_token` / `llm_response`（content、tool_calls、usage、finish_reason）/ `tool_call` / `policy_decision`（等级、命中规则）/ `approval`（展示文案、按键、等待时长）/ `tool_result`（截断标记、blob 引用、耗时、exit code）/ `post_verify` / `verify_gate`（结论 JSON）/ `budget_warning` / `loop_detected` / `final` / `memory_write` / `error` / `task_end`。

**原则**：
- 事件**先写后执行**（`tool_call` 落盘再执行），保证崩溃也能够看到"打算做什么"。
- 追加写 + 每事件 flush（文件小，开销可忽略）；大输出走 blob 不进 jsonl。
- 脱敏：正则库覆盖 `sk-`、`ghp_`、`AKIA`、`Bearer …`、`password=`、`-----BEGIN … PRIVATE KEY-----`、`.env` 内容中的值。**脱敏在写入前**，原始敏感内容永不落盘。
- 权限：目录 0700，文件 0600。
- `wen log <id>`：默认渲染人类可读时间线（每步一行，含耗时与审批）；`--raw` 输出 jsonl；`--replay` 用 messages.json 重放一次请求（调试用）。
- GC：启动的时候异步执行，保留 30 天 / 500 场 / 200MB（三者任一触发），trash 保留 7 天。`wen audit purge` 手动清理。
- `--no-audit` 时仍写一条极简 index 行（否则"最近 10 场"会断链），但不留事件与内容——这点要在文档和 `--help` 里说清。

---

## 5. 性能工程（延迟预算表）

| 阶段 | 目标 | 手段 |
|---|---|---|
| 进程启动 → 首请求 | ≤ 60ms | Go 静态二进制；配置/环境/会话/记忆**并行**加载；git 调用 20ms 超时即放弃；不做任何网络校验（`doctor` 才做） |
| 连接建立 | ~0ms | 启动即 pre-connect（TCP+TLS 与本地加载并行）；HTTP/2 或 keep-alive；REPL 模式复用连接 |
| 首 token | 300~700ms | 关闭 thinking；system+tools ≤ 1000 tok；稳定前缀吃 prompt cache；`max_tokens` 小 |
| 单工具执行 | 10~300ms | 不用登录 shell；ls/read/write 走原生 Go 不走 shell；超时+进程组清理 |
| 每额外轮次 | +400~800ms | 工具结果精简（截断 + 结构化）；不回喂 reasoning；历史消息只保留必要字段 |
| 验证 | 0 或 ≤ 600ms | 后置校验用规则；LLM 复核仅高风险触发 |
| 收尾 | ≤ 20ms（用户感知） | 记忆抽取/index 写入异步，flush 上限 150ms |

**额外优化（P2，但收益明显）**：
- **只读快路径**：任务文本命中高置信度模式（"多少个文件"、"谁占了端口"）时，不额外调模型，而是在 system prompt 里附一条"这类任务优先单命令完成"的极短提示。不要做本地 NL→命令模板库，那会退化成老式 shell assistant。
- **工具结果差分**：同一命令重复执行且输出未变，只回喂"输出同上"，省 token。
- **消息裁剪**：超过 6 轮后，把最早的只读工具结果压缩为一行摘要（保留路径与关键数字），控制上下文膨胀。

---

## 6. 无沙箱下的安全边界（必须写进 README 的诚实声明）

`wen` **不提供隔离**。它的安全模型是：**静态分析 + 人类确认 + 硬红线 + 可回收 + 全审计**。

补偿控制清单：
1. 只读免确认，副作用必须确认（非 TTY fail-closed）。
2. 硬红线不可绕过（含 `-y`）。
3. 删除默认进回收站，覆盖前留原文，move 记录逆操作 → `wen undo`。
4. 越界路径（cwd/git root 外）默认单独确认。
5. 敏感文件读取需要确认，审计脱敏。
6. 项目级配置不能提权。
7. 不执行模型给出的"下载并执行"类命令（`curl|sh` 域名白名单外一律 Blocked）。
8. 全事件审计，事后可查"谁在什么时候允许了什么"。

**已知残余风险（要明说）**：静态分析可被混淆命令绕过（base64、变量拼接、写脚本再执行）→ 对策是"解析不确定即升级为 Destructive"，以及"检测到 `eval`/命令替换/写脚本后立即执行"的模式直接升级审批。这不是密码学级保证，是工程级够
