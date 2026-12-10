# wen

轻量级极速 Terminal Agent：把一句自然语言在 1~5 秒内变为"已执行且已验证"的结果。
单二进制、无会话服务、无沙箱、无项目文档依赖、**零审批**。面向"每天几十次的琐碎小任务"的一次性 Agent。

v0.2 哲学（学 pi）：**默认完全信任模型**。只拦截三条灾难红线，其余一切直接执行；
安全来自可恢复性（回收站/原文 blob/undo）+ 全审计，不来自事前询问。

```
wen 这里有多少个文件
wen 谁占了 8080
wen 把 storage 挪到上层 backup
wen 算了，挪回来          # 依赖上一场会话摘要
cat err.log | wen 这什么错
wen 看下这个截图里的报错 @err.png
wen                      # 裸交互模式：元字符 100% 安全，连接已热
```

## 安装

克隆后一条命令搞定（构建 + 安装到 `~/.local/bin` + 初始化）：

```
git clone <repo> && cd wen
./install.sh
```

脚本会检查 Go、构建二进制、安装到 `~/.local/bin`、检查 PATH，并运行 `wen init`
（写入凭据 + 安装 zsh/bash 包装）。可选：

```
PREFIX=/usr/local ./install.sh   # 自定义安装目录
./install.sh --no-init           # 只构建安装，不初始化
```

手动安装：

```
go build -o wen ./cmd/wen
install -m 755 wen ~/.local/bin/wen   # 确保 ~/.local/bin 在 PATH 中
wen init                              # 写入凭据 + 安装 zsh/bash 包装
wen doctor                            # 真实请求校验模型连通性
```

凭据优先级：`WEN_API_KEY` 环境变量 > `~/.wen/credentials`（0600）> `wen init` 引导。
配置：`~/.wen/config.toml`（项目级 `.wen.toml` 仅允许非安全项，不能提权）。

## 明确非目标

- 不做 sub agent / planner-executor 分层
- 不做 MCP、插件系统、LSP、代码索引/embedding
- 不读 AGENTS.md / CLAUDE.md / .cursorrules
- 不做长沙箱、容器、seccomp、chroot
- 不做风险分级、命令白名单、逐命令审批、审批持久化配置
- 不新增任何运行时机制（无检查点/快照/预备份/后台任务）
- 不做长会话（默认单次任务，最多 12 步）
- 不做交互式 TUI 全屏界面（只有一行状态 + 最终输出）
- 不追求"能改整个仓库"，超过预算就主动放弃并建议改用重型 Agent

## 安全边界（诚实声明）

wen **不提供隔离，也不提供逐命令监督**。安全模型是：
**灾难红线 + 可恢复性 + 全审计 + 对模型的完全信任。**

1. 三条灾难红线硬编码、不可配置关闭（`-y` 也不放行）：
   - 递归 `rm`/delete 指向 `/`、`/*`、`$HOME` 本身、cwd 本身、`.git`；
   - `sudo`/`su`（任何形式）；
   - `chmod`/`chown` 777。
   命中即拒绝并回喂模型换方案；连续两次命中直接终止。**其余命令全部直接执行**——
   包括未知二进制、任意脚本、`curl|sh`、`pip install`、`git push --force`、越界读写。
2. 删除默认进回收站（`~/.wen/trash/`），覆盖前留原文，move 记录逆操作 → `wen undo`。
3. 全事件审计（写入前脱敏）：`wen log <id>` 可查每一步做了什么。零审批 ≠ 零记录。
4. 项目级配置不能触碰 policy（防恶意仓库提权）。
5. 解析失败的命令**也执行**（审计标记）：红线门是防模型犯傻的安全带，不是对抗攻击者的边界。

**已知残余风险（明说，不粉饰）**：
- 模型可以删项目内普通文件（shell rm 绕过回收站，**不可恢复**）、联网外传数据、
  force push、安装任意软件。红线防的是灾难，不是错误。
- 读敏感文件（.env、私钥）不询问：内容会进入模型上下文（审计落盘仍脱敏）。
- 红线可被混淆绕过（base64、写脚本再执行）——信任哲学下不为此加码。
- 建议：在 git 仓库里干活（**你自己的 git 习惯就是安全网，wen 不为此增加任何动作**）；
  不要指向 $HOME；不可信任务放容器/VM。

## 交互

- **没有任何审批按键**。红线拒绝会回喂模型自行换方案；连续两次被拒直接结束。
- 过程只占一行状态（spinner + intent 短句 + 工具 + 第N步 + 耗时），intent 由模型在工具参数里必填，零额外调用。
- 最终输出 ≤10 行，末尾灰色 footer：耗时 · 工具数 · token · 成本 · 审计 id；有变更时附 `wen undo` 提示。
- `-n` dry-run：write/edit/delete 被禁用，shell 为提示性约束（prompt 规则，非强制）。

## 子命令

```
wen init / doctor / version
wen sessions            最近会话
wen log [id]            审计时间线（--raw 输出 jsonl，--replay 重放请求）
wen undo [id]           按逆操作清单撤销（前置状态检查 + 一行 y/N 确认，-y 跳过）
wen memo ls|search|edit|rm
wen config [edit]
wen audit purge
```

## 退出码

`0` 成功 · `1` 失败 · `2` 用法错误 · `4` 预算耗尽 · `5` 网络/鉴权 · `130` 中断

## 存储布局

```
~/.wen/
  config.toml  credentials(0600)  index.jsonl  pricing.toml(可选)
  sessions/<日期>/<id>/{meta.json, events.jsonl, messages.json, blobs/}
  trash/<id>/…  memory/*.md  cache/  logs/
```

GC：保留 30 天 / 500 场 / 200MB（任一触发），trash 保留 7 天。
`--no-audit` 不留事件与内容，但仍写一条极简索引行（保证"最近 10 场"不断链）。

## 开发

```
go build ./...
go test ./...        # 少量关键单测；主要靠真实场景验证
```

平台：macOS / Linux（Windows 请走 WSL）。