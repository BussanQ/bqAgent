# bqagent 文档

[English Documentation](./en/doc.md)

<a id="中文文档"></a>

# 中文文档

这是一个面向本地工作流的小型 Go 智能体。现在它在保留极简执行循环的同时，增加了工作区上下文、Markdown 技能定义、轻量记忆、持久会话、请求级上下文管理、基于 checkpoint 的压缩恢复，以及最小后台模式。

## 它现在能做什么

内置 Agent 通常按以下步骤处理任务。确定性查询、文件预读和交付检查的分支见[核心架构与主循环](#一轮请求如何执行)。

1. 通过 OpenAI Chat Completions、OpenAI Responses 或 Anthropic Messages 接口发送消息
2. 让模型选择工具
3. 在本地执行工具
4. 把工具结果回传给模型
5. 重复直到任务结束

新增的能力主要来自对 `agent-claudecode.py` 和 OpenClaw 思路的吸收：

- 基于 workspace 的 system prompt 装配
- 以 `.agent/AGENT.md`、`SOUL.md`、`USER.md` 作为主布局
- 继续支持 `.agent/rules/*.md` 和 `.agent/skills/*/SKILL.md`
- 无任务启动时，在 stdin/stdout 均为 TTY 且 `TERM` 不是 `dumb` 的终端中进入始终流式的内联 TUI；有任务则一次执行后退出
- [Herdr 自动集成](#herdr)：异步状态上报、会话恢复及退出释放，失败不阻塞主功能
- [Magpie Agent 插件](#magpie)：在 Magpie 中选择模型，通过统一网关接入，关闭接入后恢复原有配置
- 使用 `--resume` 恢复持久会话
- 对长对话做请求时上下文裁剪
- 可选地对旧对话做请求时摘要压缩
- 通过 checkpoint 进行紧凑恢复，同时保留原始会话历史
- 使用 `--background` 启动最小后台会话
- 使用 `--server` 启动常驻 HTTP 对话服务，并可选通过 ServerChan 推送回复

## 安装

安装 Go 1.26.2+、Node.js 24+ 和 npm 11+，然后通过 Makefile 构建 CLI：

```bash
make build
```

`make build` 会根据 `internal/server/webui/package-lock.json` 安装前端依赖，执行 TypeScript 严格检查和 Vite 生产构建，再把 `internal/server/webui/dist` 嵌入 Go 可执行文件。`dist` 和 `node_modules` 不提交到仓库；最终运行和分发仍只需要一个 `bqagent` 文件，不依赖 Node.js、Vite、CDN 或磁盘静态文件。Linux amd64 和 Windows amd64 分别使用 `make build-amd`、`make build-windows`。

运行 `bqagent -v`、`bqagent -V` 或 `bqagent --version` 查看版本，命令输出后立即退出。TUI 首行的 `Harness` 旁和 WebUI 的「设置 → 关于」显示同一版本。项目构建脚本按北京时间的构建日期和 Git 短提交号生成版本，例如 `v20261213-e7038c0`。缺少 Git 信息时，提交号显示为 `unknown`。如果绕过构建脚本直接执行 `go build`，则使用 Go 内嵌的提交日期和提交号，缺少这些信息时显示 `dev`。

仅开发 WebUI 时，可在 `internal/server/webui` 中运行 `npm run dev`；Vite 会把 `/api` 代理到 `http://127.0.0.1:8080`。全新检出后不要直接运行原始 `go build`，应先执行 `make webui-build` 或直接使用上述 Makefile 构建目标。

### 定向单元测试

本地需已有 Go 模块缓存。涉及 `internal/server` 或引用该包的命令，还需先用 `make webui-build` 生成嵌入资源。默认按改动选择具体用例，例如验证会话压缩和回滚。

```sh
GOPROXY=off GOSUMDB=off go test ./internal/session -run '^TestExplicitCompactionVerifiesBackupAndProtectsNewWrites$' -count=1
```

`make test` 的范围更广，仅在明确要求全量测试时使用。

## 外部应用集成

### Herdr

在 Herdr 窗格中启动 `bqagent` 即可自动接入，无需安装插件。仅当 `HERDR_ENV=1`，且 `HERDR_PANE_ID`、`HERDR_BIN_PATH`、`HERDR_SOCKET_PATH` 均存在时启用。

前台 TUI 和单次任务会异步上报工作状态与会话恢复信息，退出时释放窗格；TUI 的 Provider 配置等待选择时会上报 `blocked`。上报失败不阻塞模型工作，不发送提示词、回答或工具输出。HTTP/Bot 服务、后台任务和内部 worker 不接管窗格。

从 Herdr 恢复对话要求 **Herdr 0.9.2+**，并确保 `bqagent` 在 `PATH` 中。恢复命令为 `bqagent --resume <会话ID>`，无任务时进入交互 TUI，保留原有会话上下文。协议条件、状态映射和退出行为见 [TUI 指南中的 Herdr 集成](./TUI.md#herdr-集成)。

### Magpie

仓库提供 [bqa-magpie Agent 插件](../plugins/bqa-magpie/README.md)。使用包含 Magpie 后台适配的 bqagent 版本，并确保 `bqagent` 在 `PATH` 中；在仓库根目录添加插件：

```sh
magpie plugin add ./plugins/bqa-magpie
```

也可以在 Magpie 插件页面添加该文件夹的绝对路径。随后在 Magpie 的 Agent 页面找到 **bqAgent**，开启接入、选择模型，再启动 bqagent。切换模型或关闭接入后，需要重启运行中的 bqagent，包括 WebUI 服务；旧版 bqagent 不读取此接入配置。

插件使用独立的 `~/.agent/magpie.json` 保存网关地址、此 Agent 的专属 key、选中的模型及可用模型列表。后台通过 OpenAI Responses（`openai-response`，`/v1/responses`）请求网关，模型 ID 保持 `供应商/模型` 形式，TUI、WebUI 和单次任务使用同一配置读取逻辑。启动时的优先级为：**有效的 Magpie 接入配置 → 全局当前 Provider → 环境变量**。

原有 `~/.agent/config.json` 及 Provider 加密密钥不被改写。关闭接入时，Magpie 恢复原来的键值或删除首次接入时新增的键；没有完整的 Magpie 接入配置时，bqagent 回到原有 Provider 或环境变量。若此前手动配置过 `magpie.json`，关闭接入会恢复那份配置。该文件内的网关 key 为明文，不应提交到仓库。

Magpie 资源库可同步 `~/.agent/AGENT.md` 和 `~/.agent/skills`。当前插件未声明 MCP 同步，因为 bqagent 仅支持 Streamable HTTP，不能完整接收通用 MCP 配置中的 stdio 服务。插件安装方式、配置行为和定向测试命令见 [插件说明](../plugins/bqa-magpie/README.md)。

## 环境变量配置

bqagent 会读取进程环境变量和工作区根目录的 `.env` 文件；进程中已经存在的同名变量优先于 `.env`。加载到的 `.env` 值也会写入进程环境，使 shell 工具和外部智能体子进程能够继承这些变量。

推荐使用工作区 `.env`：

```dotenv
LLM_API_TYPE=openai
LLM_API_KEY=your-key-here
LLM_BASE_URL=https://api.openai.com/v1
LLM_MODEL=gpt-4o-mini
LLM_MODELS=gpt-4o-mini,fast=gpt-5.1
```

也可以直接在 shell 中设置：

**macOS/Linux:**
```bash
export LLM_API_KEY='your-key-here'
```

**Windows (PowerShell):**
```powershell
$env:LLM_API_KEY='your-key-here'
```

**Windows (CMD):**
```cmd
set LLM_API_KEY=your-key-here
```

### LLM 供应商

启动时，单次任务、TUI、后台任务、子任务和 Server 优先使用有效的 [Magpie 接入配置](#magpie)；未启用时读取全局 `~/.agent/config.json` 中的当前 Provider，再回退到环境变量。

交互式 TUI 中可使用 `/provider` 打开分步配置向导；WebUI 可通过右下角的 Provider 设置入口完成同样的配置。两者共用加密配置存储和模型自动发现逻辑。

首次启动会自动创建全局 `~/.agent/config.json`，它是 bqagent 的系统级全局配置文件，不局限于 Provider。默认内容如下，WebUI 初始登录密码为 `admin123`：

```json
{
  "version": 1,
  "providers": [],
  "webui": {
    "password": "admin123"
  }
}
```

初始化只补充缺失文件，不会覆盖已有的 `config.json`。已有 Provider 配置时，`webui` 与 `providers` 位于同一层。请在首次使用后立即修改默认密码；登录成功后浏览器使用 24 小时有效的 HttpOnly、SameSite=Strict 会话 Cookie。页面右上角的账户菜单提供“修改密码”和“退出登录”：修改密码需输入当前密码、新密码及确认密码，新密码须为 6–128 个字符、首尾不能有空格且不能与原密码相同。保存只更新全局配置中的 `webui.password`，立即生效，无需重启，并使当前服务的全部浏览器登录会话失效；请用新密码重新登录。直接手动编辑配置文件仍需重启 bqagent 才会生效。`config.json` 默认以 `0600` 权限创建并包含明文登录密码，请始终确保它仅当前用户可读。登录保护覆盖 WebUI 使用的聊天、工作区、Provider、状态、停止和 Trace API，不影响微信、QQ、ServerChan 等独立 Channel 的入口。将 `webui.password` 留空或删除 `webui` 后重启可关闭登录验证，此时不显示账户菜单。

通用 `LLM_*` 配置优先于供应商兼容变量。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `LLM_API_TYPE` | `openai` | 接口协议：`openai`、`openai-response` 或 `anthropic`。 |
| `LLM_API_KEY` | — | 通过环境变量接入时使用的通用 API Key；已配置有效的 Provider 或 Magpie 接入时无需重复设置。 |
| `LLM_BASE_URL` | 供应商默认值 | 通用供应商端点覆盖。 |
| `LLM_MODEL` | 空 | 内置 LLM 使用的模型 ID，需要显式配置。 |
| `LLM_MODELS` | 空 | 同一供应商下可切换的模型列表，逗号分隔；支持 `别名=模型ID`。聊天中使用 `/model` 查看，`/model <名称或别名>` 切换当前会话，`/model default` 恢复默认。 |
| `LLM_STREAM_IDLE_TIMEOUT` | `5m` | 流式模型请求连续无响应头或响应体字节时的 idle watchdog；使用 Go duration 格式，设为 `0` 禁用。 |
| `LLM_STREAM_PROGRESS_TIMEOUT` | `10m` | 普通模型生成流连续无正文、推理或工具调用进展时终止当前请求尝试；心跳和空增量不续期。超时与网络瞬时错误共享最多 4 次自动重试额度，按 1、2、4、8 秒指数退避并附加 0–250 毫秒随机抖动，每次尝试重新计时；用户取消或外层截止不重试。使用 Go duration 格式，`0` 禁用；不影响原生搜索流。停滞 30 秒后显示等待时长，`[ModelWait]` 日志记录最近网络活动、心跳和流事件。 |
| `OPENAI_API_TYPE` | — | `LLM_API_TYPE` 的兼容别名。 |
| `OPENAI_API_KEY` | — | OpenAI 兼容 API Key 回退值。 |
| `OPENAI_BASE_URL` | 供应商默认值 | OpenAI 兼容端点回退值。 |
| `OPENAI_MODEL` | — | OpenAI 兼容模型回退值。 |
| `ANTHROPIC_API_KEY` | — | `anthropic` 协议使用的 Key 回退值。 |
| `ANTHROPIC_BASE_URL` | 供应商默认值 | Anthropic 端点回退值。 |
| `ANTHROPIC_MODEL` | — | Anthropic 模型回退值。 |

OpenAI Responses API 示例：

```dotenv
LLM_API_TYPE=openai-response
LLM_API_KEY=your-key-here
LLM_BASE_URL=https://api.openai.com/v1
LLM_MODEL=gpt-5
```

Anthropic Messages API 示例：

```dotenv
LLM_API_TYPE=anthropic
LLM_API_KEY=your-key-here
LLM_BASE_URL=https://api.anthropic.com/v1
LLM_MODEL=claude-sonnet-4-5
```

有效模型和 API 类型会注入每次内置 LLM 调用的 system prompt，并通过不包含密钥的 `GET /api/v1/status` 返回。

### 搜索

| 变量 | 默认值 | 说明 |
|---|---|---|
| `AGENT_NATIVE_WEB_SEARCH` | `auto` | 原生搜索：`auto` 按协议启用，包含兼容网关；`on` 显式启用；`off` 仅使用搜索 API。原生搜索支持 `openai-response` / `anthropic`；Magpie 另支持供应商代搜。 |
| `SEARCH_API_KEY` | — | Tavily 兼容搜索 Key，优先于 Firecrawl 配置。 |
| `SEARCH_BASE_URL` | 供应商默认值 | Tavily 兼容端点覆盖。 |
| `FIRECRAWL_API_KEY` | — | 未配置 `SEARCH_*` 时使用的 Firecrawl Key。 |
| `FIRECRAWL_BASE_URL` | 供应商默认值 | Firecrawl 端点覆盖。 |

`web_search(query)` 在普通供应商上优先使用当前会话模型的原生搜索：单独发送带搜索工具的模型请求，将摘要和来源链接返回给主模型。Responses 使用 `web_search`，Anthropic 使用 `web_search_20250305` 并支持 `pause_turn` 续行。TUI、WebUI、Ask/Run 和命令行使用同一入口，切换模型或供应商后重新判断能力。

原生搜索复用模型的 API 凭据，即使没有 `SEARCH_API_KEY` / `FIRECRAWL_API_KEY` 也会开放 `web_search`；这不代表免除模型供应商的搜索及 token 费用。默认 `auto` 根据 `openai-response` / `anthropic` 协议开放原生搜索，不限制官方端点、模型名称或本地网关的认证方式；Magpie 等兼容网关无需额外设置 `on`。实际搜索能力由供应商决定，不支持时按下述规则回退。Responses 使用流式请求并保留搜索事件与来源，兼容 Codex 经 Magpie 转发时结束事件的空 `output`，也兼容返回普通 JSON 的网关。

通过 `~/.agent/magpie.json` 接入或当前 Provider ID 为 `magpie` 时，Responses 会话的搜索子请求直接使用同一网关、同一模型和凭据的 `/v1/responses`，声明 `web_search`，不再绕到 `/v1/messages`。显式选择 Anthropic 协议时仍使用 Messages；Chat Completions 保留 Messages 代搜兼容路径。具体搜索供应商由 Magpie 的联网搜索配置决定，无需配置 MCP，两个搜索 API Key 均为空时仍开放搜索。不依据模型名称或端口猜测 Magpie。

搜索子请求及其回退不设置强制 `tool_choice`，避免与 thinking 模式冲突，也让 Magpie 内部取得搜索结果后能够结束工具调用并返回摘要。提示词要求先搜索、有相关来源后结束搜索；最终仍校验实际搜索记录和来源 URL，不接受未搜索的普通回答。

Magpie 的 Messages 搜索使用流式请求。收到完整、相互匹配的搜索调用和结果块，且结果包含有效来源 URL 后，立即将来源列表返回主模型并关闭该搜索请求，不再等待网关继续搜索或生成摘要。主模型可按需抓取来源页面作答；搜索前的计划文字不会冒充搜索结论。仍兼容网关返回完整 JSON；不完整结果、无来源或服务端搜索错误继续走原有回退。提前返回时仅累计流中已经上报的 token 用量。

Magpie Responses 搜索失败时，直接回退到已有的 Tavily / Firecrawl 配置，不再尝试 Messages。Anthropic 和 Chat Completions 的 Messages 搜索失败后也直接回退到搜索 API。原生搜索不额外设置固定总超时，各次尝试继承调用方的取消信号和主动设置的 deadline；任务取消或调用方 deadline 到期时不再回退。流式请求复用 `LLM_STREAM_IDLE_TIMEOUT`（默认 `5m`，`0` 禁用）：等待响应头或连续收不到响应体字节时触发，数据和心跳会续期；空闲超时仍可触发搜索回退。非流式请求保留 HTTP 客户端自身的超时。原生搜索明确不受支持的结果在当前客户端内按模型缓存 30 分钟，Magpie Responses 同样遵循该缓存；其他协议保留的 Magpie Messages 代搜入口不受该缓存影响。缺少可用搜索能力且两个搜索 Key 均为空时禁用 `web_search`；限流、网络故障和单次无结果不缓存为不支持。非 Magpie 的 Chat Completions 仍使用搜索 API，`web_fetch` 不受影响。

Responses 默认请求最多 3 次内置工具调用和 4096 个输出 token。若 Codex 或兼容网关明确以 HTTP 400/422 拒绝 `max_tool_calls` / `max_output_tokens`，只移除被拒绝的参数并重试，每个参数最多重试一次，合计最多 3 次请求；兼容结果按当前客户端和模型缓存 30 分钟。这类参数拒绝不会禁用搜索能力；被省略的限制改用服务端默认值。Anthropic 每次请求最多搜索 3 次，`pause_turn` 最多续行 2 次，合计最多 3 次请求。结果必须包含实际搜索记录和有效来源 URL，普通模型回答不会被当作搜索结果。模型侧搜索请求返回的 token 用量计入当前对话统计。

协议参考：[Responses 原生搜索](https://developers.openai.com/api/docs/guides/tools-web-search)、[Anthropic 原生搜索](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)。

### MCP

| 变量 | 默认值 | 说明 |
|---|---|---|
| `MCP_ALLOWED_ENV` | 空 | 进程级、逗号分隔的 allowlist，用于 `.agent/mcp.json` header 值中 `${NAME}` / `$NAME` 引用。 |

使用 `.agent/mcp.json` header 中的占位符前，须设置 `MCP_ALLOWED_ENV`，例如 `MCP_ALLOWED_ENV=DASHSCOPE_API_KEY`。URL 值不会展开环境变量；未获授权、未定义或格式错误的占位符只会使对应 MCP server 被跳过。

### Server 与渠道

| 变量 | 默认值 | 说明 |
|---|---|---|
| `WEBUI_ENABLED` | `true` | 设为 `false`、`0`、`no` 或 `off` 时关闭 `GET /`。 |
| `SERVERCHAN_BOT_TOKEN` | — | ServerChan Bot webhook 回复使用的 Token。 |
| `SERVERCHAN_BOT_WEBHOOK_SECRET` | — | 必填且不能全为空白；请求必须携带 `X-Sc3Bot-Webhook-Secret`，否则 bot webhook 端点返回 `503`。 |
| `QQ_BOT_ENABLED` | 自动 | 凭据存在时自动启用；false-like 值可强制关闭。 |
| `QQ_BOT_APP_ID` | — | QQ Bot 应用 ID。 |
| `QQ_BOT_CLIENT_SECRET` | — | QQ Bot Client Secret。 |
| `QQ_BOT_TOKEN_BASE_URL` | `https://bots.qq.com` | QQ Token 端点覆盖。 |
| `QQ_BOT_API_BASE_URL` | `https://api.sgroup.qq.com` | QQ API 与 Gateway 端点覆盖。 |
| `WEIXIN_ILINK_ENABLED` | `true` | 设为 false-like 值时关闭微信 iLink 渠道。 |
| `WEIXIN_ILINK_BASE_URL` | `https://ilinkai.weixin.qq.com` | iLink API 端点覆盖。 |
| `WEIXIN_ILINK_CHANNEL_VERSION` | `1.0.2` | iLink 渠道协议版本。 |
| `WEIXIN_ILINK_CDN_BASE_URL` | `https://novac2c.cdn.weixin.qq.com/c2c` | 入站媒体 CDN 覆盖。 |

### 调查收敛与恢复

调查预算按模型工具批次计数，不按同批工具个数计数。重复读取、新关键词和任务记录不会重置升级；新的成功 `edit_file` / `write_file`（排除绝对路径 `/tmp/`、`/private/tmp/`）降低一级，之后独立成功的可靠验证重置阶段。该判断是保守启发式，不等同于证明改动满足验收目标；无法确认的 shell 写入不用于重置。

第三次触发时，提醒模型根据证据直接采取最小实施步骤、做针对性调查、交付分析结论或说明具体阻塞。调查提醒不禁用工具，不要求单独的 JSON 决策，也不因决策格式而暂停任务。此后若继续调查，按初始阈值再次提醒。总迭代预算、超时和用户取消仍然生效。

内置 Agent 返回的工作历史在 CLI、TUI、WebUI 中原样保存，成功和失败均不在回合结束后再次无摘要裁剪；下一次请求仍由上下文管理器执行预算检查和压缩。外部 Agent 与快捷命令保留本地裁剪。调查提醒和工具证据因此可在恢复会话时继续使用。

### 运行时、上下文、Session 与 Trace

| 变量 | 默认值 | 说明 |
|---|---|---|
| `AGENT_MAX_ITERATIONS` | `1000` | 全局循环失控保险上限。 |
| `AGENT_INVESTIGATION_ROUND_LIMIT` | `12` | 调查升级的首段轮数 N，随后分别为 max(1,N/2)、max(1,N/4) 轮（整数除法）；默认 12 → 6 → 3。依次提醒总结证据、缩小当前交付范围、决定并执行下一步。此后持续调查每 N 轮提醒一次，工具照常可用。`0` 关闭，负数或非法值使用默认值。 |
| `BASH_OUTPUT_MAX_BYTES` | `1048576` | `bash` 保留的 stdout/stderr 合并输出字节上限；超额输出仍会被消费并丢弃，结果末尾会附加截断标记。非正数或非法值使用默认值。 |
| `BASH_YIELD_TIMEOUT` | `30s` | `bash` 等待命令的时长；超时后命令转入后台，返回 `status=running` 与 `job_id`（不代表成功），可用 `bash_wait`/`bash_kill` 处理。必须为正 duration，非法值使用默认值。后台任务不跨 turn，turn 结束时回收。 |
| `BASH_MAX_TIMEOUT` | `0` | 单个 bash 任务的最长存活时间；`0` 表示禁用。不得为负，非法值使用默认值。无进展不会自动 kill。 |
| `BASH_MAX_CONCURRENT` | `3` | 单 turn 内同时运行的后台 bash 任务上限。非正数或非法值使用默认值。 |
| `READ_FILE_MAX_BYTES` | `1048576` | `read_file` 返回的文件内容字节上限；超额内容仍会被消费并丢弃，结果末尾会附加截断标记。非正数或非法值使用默认值。 |
| `CHANNEL_AGENT_MAX_ITERATIONS` | `30` | QQ、iLink、ServerChan Bot 等消息渠道的单轮最大迭代数；不限制 WebUI。 |
| `CHANNEL_TURN_TIMEOUT` | `10m` | QQ、iLink、ServerChan Bot 等消息渠道的整轮超时；不限制 WebUI。 |
| `CHANNEL_STAGE_MAX_ITERATIONS` | `20` | QQ/iLink 生成阶段 checkpoint 前的迭代预算。 |
| `CHANNEL_STAGE_TIMEOUT` | `90s` | QQ/iLink 阶段时间预算。 |
| `WEBUI_STAGE_MAX_ITERATIONS` | `0`（默认禁用） | 可选的 WebUI 阶段 checkpoint 迭代预算；仅正值启用。 |
| `WEBUI_STAGE_TIMEOUT` | `0`（默认禁用） | 可选的 WebUI 阶段时间预算；仅正 duration 启用。 |
| `GROUP_EXTERNAL_AGENT_TIMEOUT` | `10m` | 群聊中每次外部 Agent 调用的独立超时；超时后取消并作废该群聊的 ACP session。 |
| `WEBUI_WORKSPACE_ROOTS` | — | WebUI 可额外浏览和选择的服务端目录根列表，使用操作系统路径列表分隔符（Unix/macOS 为 `:`，Windows 为 `;`）；用户主目录和启动工作区始终允许。 |
| `CONTEXT_MANAGEMENT_ENABLED` | `true` | 启用请求时上下文预算管理。 |
| `CONTEXT_MAX_INPUT_TOKENS` | `200000` | 上下文 token 估算总预算（总预算 200K），包含回复预留。 |
| `CONTEXT_COMPRESSION_TRIGGER_PERCENT` | `85` | 压缩触发占总预算的百分比，范围 1..100，非法值回退 85；默认 200000 × 85% = 170000。 |
| `CONTEXT_COMPRESSION_TRIGGER_TOKENS` | 自动派生 | 默认由 `min(总预算×百分比/100, 总预算−回复预留)` 派生（默认 170000，达到该值即触发压缩）；显式设置正数时覆盖派生值。 |
| `CONTEXT_TARGET_INPUT_TOKENS` | `18000` | 裁剪或摘要后的输入目标，为总预算 200K 的 9%；不会作为提前压缩的触发条件。 |
| `CONTEXT_RESPONSE_RESERVE_TOKENS` | `4000` | 为模型回复预留的 token。 |
| `CONTEXT_KEEP_LAST_TURNS` | `6` | 压缩时保留的最近轮次。 |
| `CONTEXT_EXACT_COUNT_TRIGGER_PERCENT` | `100` | 独立于压缩比例的历史配置：完整请求的本地/usage 估算达到压缩触发阈值的该百分比后（默认 100，即仅到压缩触发点才精确计数），尝试调用 Provider 精确计数（OpenAI Responses、Anthropic）；不支持或失败时自动回退估算。计数端点返回 404/405/501 时，按客户端和模型停用精确计数 30 分钟，并在停用时记录一条日志。 |
| `CONTEXT_SUMMARIZATION_ENABLED` | `true` | 启用旧对话摘要。 |
| `CONTEXT_SUMMARY_TRIGGER_TOKENS` | 跟随压缩触发 | 默认跟随实际压缩触发阈值（170000）；显式设置正数时覆盖。已进入压缩流程后，达到此值才尝试摘要；失败时回退裁剪。 |
| `CONTEXT_SUMMARY_MODEL` | 主模型 | 可选的低成本摘要模型。 |
| `SESSION_TRANSCRIPT_MODE` | `compact` | 新会话默认模式。`compact` 使用有界工作上下文，`full` 另存追加式审计历史。已登记模式的会话按自身元数据恢复。 |
| `SESSION_OUTPUT_MAX_BYTES` | `1048576` | 每个 `output.log` 保留的尾部大小；`0` 禁用裁剪。 |
| `RUN_TRACE_ENABLED` | `false` | 保存 `.agent/runs/<run-id>/` Trace 并启用运行反馈接口。 |
| `ENABLE_TASK_TOOL` | `false` | 启用 `task_update` / `task_scope` 持久化任务记录、任务提示、会话恢复与 TUI/WebUI 任务进度；关闭时不暴露这些工具、不注入已保存任务、不读写 `task.json`（已有文件原样保留）。 |
| `ENABLE_DELIVERY_REVIEW` | `false` | 默认关闭交付前的模型复核。设为 `true` 后按需调用复核模型，文件检查独立生效。 |

Bash 命令在 Linux/macOS 上使用独立进程组，在 Windows 上使用 Job Object 管理 Shell 及其子孙进程。Windows 命令先挂起启动，加入 Job Object 后才执行；加入失败则终止命令并报错。`bash_kill`、取消、最大运行时限和 turn 结束都会回收受管进程；Shell 正常退出后也会清理残留后代。Windows 清理会等待 Job Object 内的进程退出，最多等待 5 秒，并使用关闭 Job 句柄时终止进程作为兜底。

默认总预算 200K，压缩触发自动取 85% = 170000（达到即触发），压缩到 18K（总预算的 9%）目标；精确计数默认比例 100，仅在到达压缩触发点时尝试。固定系统指令不会被裁剪，因此系统指令或工具定义本身超过目标时无法保证压到 18K。压缩始终保留最新用户请求；若保留它和固定内容后仍超过输入上限（总预算减回复预留），或压缩结果丢失了最新请求，则本地报错 `context budget too small`（或拒绝发送仅含提示词的请求），不会把超限请求发给模型。摘要只覆盖较早的历史；保留的最近轮次会原样发送，仅当它们本身也需要裁剪或只有当前一轮时，才一并交给摘要。TUI 状态栏展示最近请求的上下文占比（相对于上下文总预算），以 `45%/200K` 格式显示，数值可能为估算，压缩后刷新；它不同于累计 `in/out` 用量。

### 外部编码 Agent

WebUI 单聊的输入框下方有「对话 Agent」下拉框。在 Run 模式中选择当前工作区已检测到的 Agent，例如选 `codex` 后直接输入“解释这个函数”，无需再加 `/codex`。下一轮可选 `pi` 征求另一个意见，也可选 `bqagent` 让内置模型直接回答。回复标注实际回答者；重新打开历史会话会恢复上次使用的 Agent。安装后未出现在列表中，可在「系统诊断」查看探测结果，并重启服务重新探测。

切换时，各外部 Agent 保留各自的会话 ID；切回时使用自己的上下文，不会自动获得另一位 Agent 的完整对话。手写 `/pi <任务>` 等路由优先于下拉选择。`/default` 是显式重置，会清除该单聊保存的外部绑定；仅想临时使用内置模型时，选 `bqagent` 即可。Ask 模式只由 bqagent 回答；群聊由 bqagent 按需调度，也可通过 `@成员名` 指定回答者。

选中外部 Agent 后，「对话 Agent」旁边的「模型」菜单会读取实际回答者的模型列表。例如，选中 Codex 后输入 `/pi 检查这个函数`，菜单会显示 Pi 的模型。删掉 `/pi` 就能继续选择 Codex 的模型。每个 Agent 在同一单聊里分别沿用上次成功使用的模型。回复生成期间也可以预选模型与推理强度，下一条发给该 Agent 的普通消息会使用这组设置。Pi 的选项包含 provider，便于区分同名模型。模型目录为空或读取失败时可点击「重试」。CLI 和 Codex App Server 的新会话与已有会话都支持在目录加载期间选择「输入模型 ID…」。ACP 的模型选项由该会话公布。

切回 Agent 后，如果会话当前使用的接口只接受目录中的模型，WebUI 会核对草稿里的自定义 ID。目录中有这个 ID 时会继续使用它，否则会保留草稿并提示重新选择。

使用 Codex App Server 或 Claude CLI 的单聊，在模型旁可以选择「执行」或「规划」。也可以单独输入 `/codex /plan` 或 `/claude /plan`，再发送要规划的任务。Claude 会先确认权限模式，再接收任务正文和图片。切回「执行」时会沿用当前会话的执行权限。模式与模型、推理强度独立。回复期间预选的模式用于下一轮，排队消息保留入队时的模式。

Claude 在单聊中调用 `AskUserQuestion` 时，问题会显示在同一张卡片里。可以修改各题的选择，多选题还能补充文字。点击「提交回答」后，Claude 会在当前回合继续。点击「停止本轮」会取消这组问题。重新打开历史会话时，卡片会显示已选的预设选项，自由填写的内容通过原请求传给 Claude。

Claude 请求退出规划模式时，选择「批准计划」会让主会话恢复进入规划前报告的执行权限，选择「继续规划」会把计划交回 Claude 修改。

在 Run 单聊里选择外部 Agent 后输入 `/`，候选项会标明归属。Pi 提供扩展命令、提示模板和 Skill，Claude 提供其 CLI 公布的命令，ACP 提供目标会话公布的命令与参数提示。Codex App Server 提供当前工作区启用的 Skill。例如，选中 Pi 的 `/skill:review` 后，输入框会补全为 `/pi /skill:review `；补上参数再发送。也可以直接输入 `/codex /` 浏览 Codex 的 Skill，选中后以 `/codex $名称` 调用。目录读取失败时仍可手动输入命令。

发送 `/codex /compact`、`/pi /compact` 或 `/claude /compact`，可压缩该 Agent 在本次单聊中的上下文。选好 Agent 后也可以直接输入 `/compact`。Pi 和 Claude 支持附加说明，例如 `/pi /compact 保留已修改的文件名和未完成的测试`。Codex 只接受无参数命令。正在生成时可从 `/` 候选中选取命令，点击「排队压缩」；空闲时直接发送即可。WebUI 会把结果记入聊天历史，保留下一轮预选的模型和推理强度。还没有原生会话时，会提示当前没有可压缩的内容。

在 Run 单聊中发送 `/clear` 会在原会话插入「上下文已清空」分隔线。分隔线上方的消息、图片和工具卡仍可查看，下一条消息会开启新的模型上下文。可以先选 Agent，或输入 `/pi /clear` 指定接下来使用 Pi。会话保留各 Agent 上次成功使用的模型和推理强度。正在生成时，请先停止或等待回复结束。清空后，已排队的普通消息和附件会等待「继续队列」或下一条普通消息，旧上下文的排队压缩命令会移除。

Run 单聊中，Agent 正在回答时，可以为下一条消息选择另一位回答者。例如 Codex 正在修改代码时，在「对话 Agent」选择 Pi，在旁边选择 Pi 的模型，输入「复核这次修改」，点击「排队发送」（Ctrl/Cmd + Enter）。也可以用 `/pi 复核这次修改` 指定回答者。Codex 会继续完成当前回复，服务端按入队顺序开新回合。队列显示每条消息的目标、模型设置和附件。关掉标签页后服务端仍会处理队列，重新打开会话可接回正在运行的回合。

排队消息也可以只含附件。从输入框的「＋」选择图片、本地文件或工作区路径；图片还可粘贴或拖入。携带附件时按 Enter 会排队发送。工作区文件以入队时的内容为准，后续修改或删除原文件不会改变这条消息。支持图片的 Agent 会收到原生图片输入。点击队列中的图片或文件名可以预览或下载。附件沿用单聊的数量和大小限制，`/compact` 只接受文本。

点击「停止」或某条消息执行失败时，后面的条目会暂停。可撤回其中一条、点击「继续队列」，或发一条新的 Run 消息，在该消息结束后继续。服务重启后，尚未发送的条目等待恢复；已经交给 Agent 但结果无法确认的条目显示「执行结果未确认」，可以移除。

点击单条消息的「立即发送」可以越过队首。当前 Agent 支持纠偏且模型、推理强度与卡片一致时，文字和入队时保存的附件会送入本轮。选择了另一位 Agent 或其他模型时，卡片显示「已优先提交」，当前回复结束后使用原设置开新回合。空闲时可以直接发送一条暂停的卡片。正在编辑的卡片会发送队列里已保存的版本，编辑器保留本地草稿。

Agent 等待权限或其他回答时，需要先处理请求；压缩命令只能在空闲时立即发送。Agent 明确退回的卡片可以点击「重新发送」。如果连接中断，服务端只知道请求可能已送达，聊天记录会保留这条消息和附件，标记「执行结果未确认」。恢复队列时不会自动重发。

等待中的消息可点击「编辑」修改文字、移除原附件或添加新的图片和文件，回答者和模型沿用入队时的选择。Pi 和 Claude 的排队压缩命令也可以修改附加说明。队首正在编辑时，后面的消息会等它保存、取消或编辑超时。点击「上移」或「下移」可调整发送顺序。两页同时编辑同一条消息时，页面会显示另一页已经保存的内容，并保留本页草稿，供核对后继续编辑。撤回带附件的消息时，空输入框会取回文字、附件及模型选择。输入框已有草稿时，条目显示「已撤回 · 待取回」，之后可点击「放回输入框」或「移除」。

模型提供推理强度时，模型菜单旁会显示该模型可用的档位。选择后随下一条消息生效，并跟随当前会话中的 Agent 保存。切换模型时菜单会更新。例如 Pi 可以提供 `off`，Codex 的部分模型可以提供 `xhigh`。ACP 的选项取决于适配器，浏览另一个模型的强度时使用临时会话。

单聊支持向外部 Agent 附上图片，也可以只发图片。Codex App Server、Pi RPC 和支持图片的 ACP 适配器接收结构化图片块，Claude CLI 从标准输入读取图片块。Pi JSON 兼容模式和 Codex CLI 使用私有临时文件，本轮结束后清理。选用的模型需要支持图片。重新打开历史会话时，WebUI 会按需加载已发送的图片。

外部 Agent 上报工具调用后，单聊会立即显示卡片。展开卡片可查看参数和输出预览，回复结束后可从历史会话重新打开。若中断时工具还没有上报最终状态，卡片显示「结果未知」。Codex App Server、ACP、Pi JSON、Claude stream-json 和 Codex 的 JSON CLI 可提供这些事件，具体内容取决于 Agent 上报的数据。

Codex 或 ACP 上报工作计划时，WebUI 根据最新步骤更新同一张卡片，显示每一步的状态以及 Agent 给出的优先级。Codex 的文字方案支持流式显示。断线重连或重新打开历史时，计划会出现在原来的位置。若本轮回复只有方案，点击方案下的复制按钮即可取得全文。

新产生的外部单聊按首次出现的顺序记录公开回复、工具卡片和交互请求。例如，Agent 先说明要检查哪个文件，调用工具，再给出结论，重新打开历史时仍按这个顺序显示。迟到的工具结果和带原生消息 ID 的文字修订会更新原位置。交互请求的历史卡片显示标题和处理结果。编辑器预填内容与自由输入由原生 Agent 处理。没有消息 ID 的文本接口按连续文字和新出现的工具或请求分段。旧会话继续按当时保存的数据展示，历史保留范围由现有会话存储模式决定。

使用 Codex App Server 单聊时，原生回合开始后，输入框下方会出现「纠偏」。输入补充指令并按 Enter，Codex 会在当前回合接收它。WebUI 在 Codex 确认后显示「已应用」，并保存纠偏前的回复和工具调用。回合已结束或指令被拒绝时，文字会回到输入框。中途纠偏支持文本。

Codex 或 Pi 正在回答时，如果在菜单里另选模型或推理强度，输入普通消息后按 Enter 会显示「排队发送」。这条消息会在新回合使用所选设置，正在生成的回复继续使用原模型。

Pi RPC 单聊提供「纠偏」和「本轮追加」。Pi 开始处理当前请求后，按 Enter 补充当前任务，点击「本轮追加」通过 Pi 的原生 follow-up 接口交给本轮处理。Pi 接收后先显示「已排队」，实际消费时才显示「已应用」。停止时，本轮尚未消费的追加文字会恢复到输入框。「排队发送」会创建独立的新回合，可单独选择模型。Pi 扩展发出的选择、确认、文本输入和编辑器请求会显示在对话里，提交后返回给发起请求的 Pi 会话。

WebUI 生成期间可以刷新页面、切换对话或新建单聊。服务端会继续执行原回合，侧栏以「生成中」标记活跃会话。切回会话即可接上原回复、工具卡片、输入队列和待回答的请求。短暂断线时，页面会从最后收到的完整事件接着读取。同一标签页按工作区和会话保留文字草稿。要中止执行，请点击「停止」。

服务进程会在回合结束后保留十分钟的事件回放，之后通过普通历史打开会话。删除会话会清除它的回放。服务进程退出后，重新打开会话可读取已写入的历史。

对 `CLAUDE`、`CODEX`、`CURSOR`、`OPENCODE`、`PI` 中的每个名称，可使用 `AGENT_<NAME>_ACP_CMD` 和 `AGENT_<NAME>_ACP_ARGS` 覆盖 ACP 启动命令。CLI 传输目前为 Claude、Codex 和 Pi 实现，可通过 `AGENT_<NAME>_CLI_CMD` 和 `AGENT_<NAME>_CLI_ARGS` 覆盖。

Claude 默认使用 `claude -p --output-format json`；Codex 默认优先复用共享 App Server，旧版兼容的 CLI 后备命令是 `codex exec --json --skip-git-repo-check`。Cursor 默认通过 `cursor-agent acp` 使用 ACP，OpenCode 默认通过 `opencode acp` 使用 ACP。启动 bqAgent 的进程必须能从 PATH 找到对应的可执行文件；安装外部 Agent 或修改传输环境变量后，需要重启常驻 chat/server 进程以重新探测。

在 TUI 或 `--server` 会话中，使用 `/opencode <任务>` 将当前轮次路由到 OpenCode；后续普通消息会保持绑定，直到通过 `/default` 返回内置 Agent。OpenCode 仅支持 ACP；配置 `AGENT_OPENCODE_CLI_CMD/ARGS` 不会启用 CLI 传输。

Codex 默认自动探测共享 App Server，无需设置环境变量。bqAgent 先通过 `codex app-server proxy` 连接已有服务；连接失败时调用幂等的 `codex app-server daemon start`，成功后重新连接。旧版 Codex 不支持 daemon/proxy，或共享服务不可用时，尝试独立的 `codex app-server` stdio 进程，再回退到 ACP/CLI。探测只进行协议初始化，不创建线程或发送模型任务。关闭 bqAgent 只关闭代理连接，不停止共享服务。

也可以显式指定连接已有共享服务，设置后重启 bqAgent：

```bash
export AGENT_CODEX_APP_SERVER_CMD=codex
export AGENT_CODEX_APP_SERVER_ARGS='app-server proxy'
```

显式配置 `AGENT_CODEX_APP_SERVER_CMD/ARGS` 后按指定命令执行，不自动启动 daemon 或替换成独立 App Server；启动探测失败仍可回退到 ACP/CLI。只设置 CMD 时，ARGS 保持兼容默认值 `app-server`；只设置 ARGS 时，CMD 默认为 `codex`。需要独立进程时设置 `AGENT_CODEX_APP_SERVER_ARGS='app-server'`。要恢复自动探测，取消设置这两个变量。已有自定义 `AGENT_CODEX_ACP_CMD/ARGS` 或 `AGENT_CODEX_CLI_CMD/ARGS` 且未显式配置 App Server 时，保持原有 ACP/CLI 路径；例如设置 `AGENT_CODEX_CLI_CMD=codex` 可继续使用原 CLI 模式。

适配器继承 Codex 的登录、模型和安全配置，共享模式使用服务端配置。通过 `thread/start`、`thread/resume` 和 `turn/start` 运行，接收流式事件并以 `turn/completed` 的状态确认结果，取消时发送 `turn/interrupt`。命令、文件修改和权限请求复用现有审批界面；没有审批接收端时不自动批准。其他服务端交互请求（例如结构化提问）暂不支持，会明确返回协议错误。

已有 Codex CLI 的 thread ID 可用于 App Server 恢复；已有 ACP 会话仍使用其 ACP 适配器，以免混用会话 ID。任务开始后不会因报错或断线自动重跑或改走 CLI；新建线程的失败轮次也保留 thread ID，供后续继续。群聊、普通外部路由和子任务共用 Broker，会话状态继续按原方式保存。

WebUI 单聊优先使用 `pi --mode rpc`。如果发送任务前的只读探测未能取得原生会话 ID，会改用 JSON 模式。CLI 群聊成员和普通命令行调用使用 `pi --mode json`。两种方式都通过 `--session <ID>` 延续 Pi 会话。安装并配置 Pi 后，重启 bqAgent 即可在新群聊中使用 `@pi`；已有群聊可通过“添加成员”加入 Pi。普通会话可使用 `/pi <任务>`，通过 `/default` 返回内置 Agent。可用 `AGENT_PI_CLI_CMD` 指定可执行文件；`AGENT_PI_CLI_ARGS` 覆盖参数时需保留 `--mode json`，不要使用 `--no-session`、`--continue`、`--resume` 或指定固定 session，以免破坏群聊之间的会话隔离。

WebUI 的“新会话”菜单还可以创建群聊。外部 Agent 在服务启动后异步检测，不阻塞服务启动；需要检测结果的请求会等待后台探测完成，再将可用 Agent 与 bqagent 一起加入初始成员名单。成员栏的“添加成员”按钮可以把创建时未加入、当前已检测可用的 Agent 追加到现有群聊；鼠标悬停在外部成员上会显示删除按钮。成员变更会持久化，删除成员不会清除其历史发言和外部 session，重新添加后仍可延续上下文；调度员 bqagent 不可删除。

群聊中可以直接描述任务，也可以用 `@` 指定回答者。

- 不带 `@` 时，bqagent 根据意图决定自己回答或调度群成员。例如“让大家介绍下自己”会要求各成员分别发言，“请 Claude 和 Pi 分别审查这次改动”会要求这两位成员参与。普通问候和仅汇总已有结论的请求可由 bqagent 直接回答。
- 只 `@` 外部成员时，服务按点名顺序调用这些成员，bqagent 不再额外汇总。
- 只 `@bqagent` 时，调度员可以邀请群内任一外部成员。若同时点名外部成员，例如 `@bqagent @claude @pi 分别审查并汇总`，服务先依次调用 Claude 和 Pi，bqagent 只能追问这两位成员并负责汇总。

成员在同一个 workspace 中依次执行，共享群聊上下文，并以各自的身份在群里回复。群聊仅支持 Run 模式；普通会话中的 `/codex`、`/opencode` 粘性路由保持不变。群聊编排属于通用服务能力，本期仅 WebUI 提供入口。

## 系统诊断与就绪检查

WebUI 顶栏的“系统诊断”入口可查看全局配置、存储、外部 Agent、MCP 和对话渠道的状态、失败原因及处理建议。默认读取快照；“主动检测”由用户手动触发，不自动轮询。

```bash
# 本地只读诊断：不创建配置，不启动会话，也不连接运行中的服务器
bqagent --doctor

# 机器可读报告
bqagent --doctor --doctor-json

# 显式执行存储写入、外部 Agent 初始化与 MCP 工具发现探测（可能启动 Codex 共享服务）
bqagent --doctor --doctor-active
```

`--doctor-active`、`--doctor-json` 必须配合 `--doctor`，可同时使用；诊断不能与聊天、后台、服务模式或任务文本混用。退出码：`0` 表示服务就绪（可以有降级项），`1` 表示未就绪，`2` 表示参数错误、取消、超时或诊断执行失败。

| 接口 | 用途 | 认证 |
| --- | --- | --- |
| `GET /healthz` | 进程存活检查，原有语义不变 | 无 |
| `GET /readyz` | 最小就绪结果 `{"ready":true/false}`；就绪 200，未就绪 503 | 无，不返回配置详情 |
| `GET /api/v1/webui/doctor` | 详细诊断快照 | 遵循 WebUI 登录设置 |
| `POST /api/v1/webui/doctor` | 显式主动探测 | 遵循 WebUI 登录及同源检查 |

doctor 接口接受可选的 `workspace_id` 查询参数，只读取已打开工作区，不隐式创建工作区运行时。`/readyz` 检查服务启动时的默认工作区。CLI 检查当前本地环境，不读取另一进程的实时连接状态；未观察到的渠道连接明确标记为“未验证”。

就绪是**服务级**判断：核心配置无法读取或解析、核心存储存在明确故障时未就绪；未配置默认模型、可选 MCP 或外部 Agent 异常会显示降级，不阻止进入设置页。就绪不保证模型可以生成回复。快照不执行写入，存储检查会注明写入未实测；尚未创建的会话、记忆目录检查其最近的已有父目录。

主动检测最多 15 秒，普通外部 Agent 单项最多 3 秒、MCP 单项最多 5 秒；Codex 自动发现可使用剩余的整体时间预算。存储仅使用并清理临时文件；外部 Agent 仅进行协议初始化并关闭探测连接，Codex 自动发现可能启动共享服务，但不停止已有服务；MCP 仅初始化和获取工具列表，不改变正在使用的工具目录。不发送模型生成请求，不执行 MCP 工具，不发送渠道消息，不触发登录或重连。没有无副作用探测接口的渠道仍显示运行时快照。同一服务实例不重复并发执行主动检测。

报告区分可用、异常、禁用、检测中及未验证，包含检测时间和证据来源；不会返回密码、API Key、敏感请求头、二维码、命令参数或带凭据的 URL。

全局配置由内部 `globalconfig` 模块统一管理。用户仍使用 `~/.agent/config.json`，首次启动仍初始化 `version: 1`、`webui.password: "admin123"`、空 `providers`，已有文件不覆盖；Provider 密文及 `.config.key` 不需要迁移。Provider 和 WebUI 更新各自配置段，进程内串行保存，避免覆盖其他模块配置。

## 快速开始

```bash
# 单次任务
go run ./cmd/agent "列出当前仓库里的所有 Go 文件"

# 无任务时启动交互式 TUI（需要 stdin/stdout 为 TTY 且 TERM 不是 dumb）
go run ./cmd/agent

# 启动后台会话
go run ./cmd/agent --background "读取 README.md 并总结"

# 启动常驻 HTTP 服务
go run ./cmd/agent --server

# 后台启动 HTTP 服务
go run ./cmd/agent --server --background

# 等价的快捷方式
go run ./cmd/agent -d

# 通过运行中的服务发起微信 iLink 登录
go run ./cmd/agent --ilink-login

# 查询微信 iLink 登录状态
go run ./cmd/agent --ilink-status

# 恢复之前的会话
go run ./cmd/agent --resume <session-id> "基于刚才的结果继续"

# 恢复当前工作区最近更新的会话并进入 TUI
go run ./cmd/agent --resume

# 无任务恢复指定会话并进入 TUI
go run ./cmd/agent --resume <session-id>
```

如果不传任何参数，bqagent 在 stdin、stdout 均为 TTY 且 `TERM` 不是 `dumb` 时进入交互式 TUI；否则报错退出。带任务的启动和带任务的 `--resume` 都是一次执行后退出，不会进入交互会话。

## 工作区布局

bqagent 会从当前目录向上查找，直到命中以下任一工作区标记为止（用户主目录中的全局 `~/.agent` 不作为工作区标记）：

- `.agent`
- `.git`
- `go.mod`

找到后就把它当作 workspace root。相对路径工具和 shell 命令都会以这个目录为基准执行。

主配置固定使用 `~/.agent/`，启动时会在这里补齐默认文件。工作区中的 `.agent/` 是可选的次级配置层，不会在切换工作区时自动创建；存在时，其 `AGENT.md`、`SOUL.md`、`USER.md`、memory 内容、skills 和 `mcp.json` 会在全局配置之后合并加载，同名工作区 Skill 和 MCP server 覆盖全局定义。WebUI 侧栏中的创建按钮只会生成 `.agent/memory/`、`mcp.json`、`AGENT.md`、`SOUL.md` 和 `USER.md`。除此之外，工作区 `.agent/memory/` 只会在发现已有 Markdown memory 需要迁移或首次显式写入 memory 时按需创建；对空 memory 的只读查询不会创建目录。

会话按工作区分组保存：`<workspace-key>` 由规范化绝对工作区路径的可读编码和哈希组成，`<session-id>` 仍为时间戳加短 ID。旧的 `sessions/<session-id>/` 目录保持原位，恢复、列表、维护和删除操作继续兼容。移动或重命名工作区后需要单独迁移会话归属。

```text
~/.agent/
├─ sessions/
│  └─ <workspace-key>/
│     └─ <session-id>/
│        ├─ meta.json
│        ├─ messages.jsonl
│        ├─ working_messages.jsonl  # full 的工作快照，旧双文件会话优先保留
│        ├─ context_checkpoint.json
│        └─ output.log
└─ server/
   ├─ server.log
   ├─ weixin/
   │  ├─ token.json
   │  ├─ poller.json
   │  └─ chats/
   ├─ qq-bot/
   │  ├─ gateway.json
   │  └─ chats/
   └─ serverchan-bot/
      └─ chats/

project/
├─ .agent/
│  ├─ AGENT.md
│  ├─ SOUL.md
│  ├─ USER.md
│  ├─ memory/
│  │  ├─ MEMORY.md
│  │  └─ YYYY-MM-DD.md
│  ├─ rules/
│  │  └─ *.md
│  ├─ skills/
│  │  └─ <skill>/
│  │     └─ SKILL.md
│  └─ mcp.json
├─ workspace/  # 兼容旧布局
│  ├─ AGENT.md
│  ├─ SOUL.md
│  ├─ USER.md
│  └─ memory/
│     ├─ MEMORY.md
│     └─ YYYY-MM-DD.md
└─ agent_memory.md
```

### 这些文件分别做什么

工具使用约定统一放在 `AGENT.md`，工具参数以代码随请求发送的定义为准。旧版 `TOOLS.md` 不再生成或加载；已有自定义约定请合入同一目录的 `AGENT.md` 后再删除旧文件。初始化不会覆盖已自定义的 `AGENT.md`、`SOUL.md`；与旧版默认内容逐字节一致（从未修改过）的文件会自动升级为新默认内容。

system prompt 按以下顺序装配，前面的部分不随会话变化，可被模型提供方缓存：

1. 内置核心指令：优先级（用户请求 > 仓库规则 > 全局默认）、按需投入、改动范围与 git 安全、校验与最终回复规范、提示注入防护；以及内置 Memory 策略
2. 全局 `~/.agent/` 的 `AGENT.md`、`SOUL.md`、`USER.md`（HTML 注释会被去除，只剩标题的模板文件不加载）和全局 Rules
3. 工作区根目录的 `AGENTS.md`（不存在时读取 `CLAUDE.md`），超过 32 KiB 截断；其中的项目规则优先于全局默认
4. 运行环境：操作系统/架构、`bash` 使用的 shell、是否为 git 仓库
5. 工作区路径索引（旧版 `workspace/`、`agent_memory.md` 仅在存在时列出）、工作区 `.agent/` 上下文和 Skills 索引

各部分按共享范围从大到小排列（内置 → 用户级 → 工作区级），同一用户在不同工作区之间可复用前两部分的前缀缓存。

会话开始日期和 memory 快照放在会话级上下文中，不影响上述可缓存前缀。启用结构化 memory 时，模型只看到 `memory` 工具，旧的 `mem_save` 不再出现在工具定义中，但仍可调用以兼容旧会话。

- `.agent/AGENT.md`、`SOUL.md`、`USER.md`
  - OpenClaw 风格的上下文文件
  - 当前会默认加载进 system prompt
  - 若 `.agent/` 与 `workspace/` 同时存在，优先使用 `.agent/`
- `.agent/memory/MEMORY.md`
  - 长期记忆文件
  - 启动时会加载进 prompt
- `.agent/memory/YYYY-MM-DD.md`
  - 日记型记忆文件
  - 启动时会自动加载今天和昨天的文件
  - 新的任务结果会优先追加到今天的 `.agent/memory/YYYY-MM-DD.md`
- `workspace/AGENT.md`、`workspace/memory/*`
  - 旧布局兼容路径
  - 仅当对应的 `.agent/` 文件不存在时才会读取
- `agent_memory.md`
  - 兼容旧布局的轻量记忆文件
  - 当 `workspace/memory/MEMORY.md` 不存在时仍会读取；若两者都存在，会一并注入 prompt
- `.agent/rules/*.md`
  - 规则全文注入 prompt
- `.agent/skills/*/SKILL.md`
  - 全局 `~/.agent/skills` 与工作区 `.agent/skills` 会合并；目录名称相同时工作区版本完整覆盖全局版本
  - system prompt 只索引规范名称、frontmatter `description` 和工作区相对路径
  - 当 Skill 与任务相关时，模型通过 `read_file` 按需读取完整 `SKILL.md`
  - 显式 `/skill <名称或别名> [参数]` 及消息开头的 Skill ID/alias 都进入同一个主会话循环
- `~/.agent/sessions/<workspace-key>/<session-id>/messages.jsonl`
  - compact 在执行中追加消息，结算时原子替换为预算内的工作上下文。full 保留追加式审计历史。
- `~/.agent/sessions/<workspace-key>/<session-id>/working_messages.jsonl`
  - full 单独保存工作上下文。已明确标为 compact 的旧快照在持锁恢复成功后才清理。
- `~/.agent/sessions/<workspace-key>/<session-id>/context_checkpoint.json`
  - 保存“摘要 + 最近 tail”的紧凑 checkpoint，用于恢复时重建工作上下文
- `~/.agent/sessions/<workspace-key>/<session-id>/output.log`
  - 人类可读的执行日志
- `.agent/mcp.json`
  - MCP 服务器配置（`mcpServers` 映射）。这里配置的 **Streamable HTTP** 服务器会在启动时并行连接，
    通过 `tools/list` 发现其工具，并以 `mcp__<server>__<tool>` 的形式暴露给大模型。header 环境变量展开
    统一说明在[环境变量配置](#环境变量配置)章节。
  - 默认文件不配置远程 server。Server URL 必须是字面量 `http` 或 `https` URL；只有 header 值可以使用
    allowlist 中的环境变量占位符。
  - TUI 和 WebUI 服务先完成本地初始化，后台发现 MCP 工具；TUI 状态栏显示连接中、已连接和失败数量，WebUI 系统诊断可查看各服务状态。每个服务发现完成后立即发布工具，新轮次使用最新快照，已开始的轮次保持原有工具集合。普通问答无需等待 MCP。
  - 后台发现保留整体 15 秒超时，多个服务并行使用这段预算；退出界面或关闭服务时取消未完成连接。单次命令仍在执行任务前等待发现，但服务间也并行连接。没有跨进程工具缓存。
  - 发现过程是 best-effort：标记 `"disabled": true`、文件缺失、服务器不可达或配置非法都会被跳过（仅记录一条
    警告），不会导致启动失败。当前仅支持 Streamable HTTP 传输。

## 内建工具

默认内建工具：

- `bash`
- `read_file`
- `write_file`

当前行为说明：

- 未知工具会作为 `Error: Unknown tool '...'` 返回给模型
- 非法 JSON 参数、读写失败等通常作为 `tool` 错误消息返回模型，允许修正。重复无效参数、无进展调用或连续失败可能触发循环保护、阶段总结或预算停止。
- 会话记录写入失败会终止本轮。收到取消后，尚未执行的调用按原顺序补齐取消结果，已开始的调用会收到取消信号。已完成的文件修改不会自动回滚。
- 只有整批均可并行读取时才使用最多 8 个工作协程，按调用顺序回传结果。Bash 根据命令分类。写操作、任务更新、记忆工具、MCP 和未知扩展默认串行。
- 内置 Agent 对“当前目录”“当前模型”“当前时间”等可识别的独立问题直接返回运行时信息，无需调用模型或工具。当前目录指工具使用的工作区根目录，时间采用运行进程所在时区。
- 对“读取 go.mod”这类明确的单文件请求，内置 Agent 在首次调用模型前先执行 `read_file`。仅当路径不存在且 `glob` 可用时才自动按文件名搜索。权限拒绝和越界访问不会触发自动搜索。
- 相对路径的 `read_file` / `write_file` 会按 workspace root 解析
- `bash` 也会在 workspace root 下运行
- `--server` 和交互 TUI 现在共用同一套内置本地工具，包括 shell、文件、网页搜索和 memory 工具

### MCP 客户端示例

将以下示例保存到 `.agent/mcp.json`，替换服务地址，在启动进程中设置 `DOCS_API_KEY` 和 `MCP_ALLOWED_ENV=DOCS_API_KEY`。仅支持 Streamable HTTP，只有请求头的值可展开白名单中的变量。URL 不展开变量。

```json
{
  "mcpServers": {
    "docs": {
      "type": "streamable-http",
      "url": "https://example.org/mcp",
      "headers": {"Authorization": "Bearer $DOCS_API_KEY"}
    }
  }
}
```

### 工作区 Skill

Workspace Skill 使用渐进式披露。推荐在 Skill 顶部声明元数据：

```yaml
---
description: 汇总仓库改动并生成简洁的发布说明。
aliases:
  - release-notes
---
```

发现阶段的 system prompt 不包含 Skill 正文或 alias。模型会先对索引中的 `.agent/skills/<name>/SKILL.md` 路径调用 `read_file`；读取时工作区 Skill 优先、全局 Skill 兜底，再在当前主会话中遵循完整指令。`/skill <名称或别名> [参数]` 只是显式选择 Skill 的快捷入口，不会创建独立 Skill Runner。`install_skill` 默认安装到全局目录，传入 `target=workspace` 可安装到当前工作区。

## 一轮请求如何执行

[项目架构图](./bqAgent_项目架构总览.html)展示了单次 CLI、后台任务、TUI、WebUI、HTTP、ACP 和消息渠道共用的调用链。各入口保留自己的流式展示、超时、阶段预算和投递策略。评测也通过同一个服务提交请求，并单独注入评测工具和模型。

### 核心架构

```mermaid
flowchart TD
    Entry["CLI · TUI · WebUI · HTTP · ACP · Channels"] --> Service["ConversationService"]
    Service --> Executor["TurnExecutor"]
    Executor --> Session["SessionManager"]
    Session --> Route{"回合路由"}
    Route -->|内置| Runner["AgentRunner"]
    Runner --> Loop["AgentLoop"]
    Route -->|外部| Broker["ExternalAgentBroker"]
    Route -->|群聊| Group["群聊分派"]
    Group -->|成员应答| Broker
    Group -->|需要协调| Runner
    Route -->|命令| Cmd["控制与快捷命令"]
    Loop --> Final["TurnFinalizer"]
    Broker --> Final
    Cmd --> Final
    Final --> Result["Session · Trace · Events"]
    classDef primary fill:#e3f2ff,stroke:#4282bb,color:#123757
    classDef terminal fill:#e5f6ee,stroke:#41906c,color:#163e2d
    class Runner,Loop primary
    class Final terminal
```

| 阶段 | 主要代码 | 关键行为 |
| --- | --- | --- |
| 执行前 | [ConversationService](../internal/server/conversation_service.go) · [SessionManager](../internal/server/session_manager.go) | 固定本轮模型配置，注册可取消的请求，等待进程内队列并取得跨进程写锁。根据锁内重读的会话恢复模型、模式、提示词和历史，Ask 同时过滤工具定义和执行函数。 |
| 执行中 | [TurnExecutor](../internal/server/turn_executor.go) · [AgentLoop](../internal/agent/loop.go) · [ExternalAgentBroker](../internal/extagent/broker_turn.go) | 按命令、内置模型、外部 Agent 或群聊分派。内置循环由 ContextManager 计算请求预算，Provider 统一模型调用并按用途计量，ToolExecutor 按原顺序回填工具结果。DeliveryReview 校验交付，必要时在预算内继续执行。 |
| 执行后 | [TurnFinalizer](../internal/server/turn_finalizer.go) · [会话写入](../internal/runtime/session_commit.go) | 复用内置循环管理的工作上下文，对快捷回复和外部历史单独限制长度。保存回合状态，结束已启用的 Trace，再发布内置最终答复事件，最后释放写锁。 |

图中展示常规回合。`/stop` 由服务在队列外处理。[群聊](../internal/server/turn_group.go)可由指定成员直接回答，也可由内置 Agent 协调。只有内置路径通过 [AgentRunner](../internal/runtime/agent_runner.go) 进入主循环。外部单聊和群聊成员直答跳过内置循环及其交付复核。

`completed` 表示本轮结束，跨回合任务的进度由 `task_update` 独立记录。外部 Agent 保留自己的活动时间线，群聊成员直答保留成员消息，渠道重发复用已保存的回复。启用 Trace 后，`/ask`、`/run`、`/model`、`/fast` 和 `/feedback` 各自记录执行结果，同时保留上一条可评价的运行 ID。

### 内置 Agent 主循环

```mermaid
flowchart TD
    Turn["RunTurn"] --> Guard{"取消或预算耗尽？"}
    Guard -->|是| Stop["中断或结束本轮"]
    Guard -->|否| Input["合并指令与后台结果"]
    Input --> First{"首轮命中快捷路径？"}
    First -->|运行时查询| Direct["直接读取运行时信息"]
    First -->|已知单个路径| Read["read_file"]
    Read -->|文件不存在且有 glob| Search["glob"]
    Read -->|其他结果| Context["ContextManager"]
    Search --> Context
    First -->|否| Context
    Context --> Model["Provider · 主模型"]
    Model --> Response{"模型响应"}
    Response -->|工具调用| Tools["ToolExecutor"]
    Tools --> Guard
    Response -->|工具参数截断| Retry["追加恢复提示"]
    Retry --> Guard
    Direct --> Decide["DeliveryReview"]
    Response -->|无工具调用| Decide
    Decide -->|继续或修正| Guard
    Decide -->|可交付| Done["返回 TurnFinalizer"]
    classDef primary fill:#e3f2ff,stroke:#4282bb,color:#123757
    classDef terminal fill:#e5f6ee,stroke:#41906c,color:#163e2d
    class Context,Model,Tools primary
    class Direct,Done terminal
```

- **[首轮分流](../internal/agent/direct_query.go)** 匹配“当前目录”等独立问题时直接生成候选答案，不请求主模型。明确要求读取单个已知文件且工具可用时，先执行 `read_file`。只有文件不存在且 `glob` 可用时才自动搜索同名文件。读取和搜索结果都在本次迭代交给主模型。
- **[ToolExecutor](../internal/agent/tool_executor.go)** 可并行执行独立只读调用，按请求顺序写回结果。变更操作串行执行。循环保护可提示模型收敛或提前结束。工具参数截断最多恢复 3 次，空答复最多恢复 2 次。
- **[DeliveryReview](../internal/agent/delivery_decision.go)** 在主循环内判断是否继续。后台任务未结束、输出未完成或收到追加指令时，在预算内继续处理。交付前若还有可接收的后续输入，候选答复会转为中间消息。详见[任务与交付复核](#任务与交付复核)。

## 会话与后台模式

无任务启动（含无任务 `--resume`）在 stdin/stdout 均为 TTY 且 `TERM` 不是 `dumb` 时进入始终流式的内联 TUI：已完成消息进入原生 scrollback，底部保留输入框、候选面板、排队区和状态栏，不切换备用屏幕。超过 5 次的工具调用会合并为可点击的详情组，仅在该工具组可交互时临时开启鼠标追踪。不满足终端条件时不再回退逐行模式。对话会自动持久化到全局 `~/.agent/sessions/`；恢复会校验工作区边界并按 200 KiB 显示预算回放最近用户/助手文本。快捷键、命令面板、粘贴 Chip、队列、历史文件和 `NO_COLOR` 说明见[内联 TUI 指南](./TUI.md)。

长对话现在会在每次请求模型前做上下文管理：

- 已完成的历史 tool call 脚手架不会继续带入请求 payload
- 旧对话会按目标输入预算裁剪
- 可选地把更早的普通对话压缩成一条 synthetic summary message
- 持久化受预算约束的 working snapshot，确保会话可以恢复

`--background` 会启动一个”最小后台会话”：通过同一二进制拉起子进程，并把输出写入：

- `~/.agent/sessions/<workspace-key>/<session-id>/meta.json`
- `~/.agent/sessions/<workspace-key>/<session-id>/messages.jsonl`
- `~/.agent/sessions/<workspace-key>/<session-id>/context_checkpoint.json`（当已生成摘要 checkpoint 时）
- `~/.agent/sessions/<workspace-key>/<session-id>/output.log`

命令会立即返回 session ID、session 目录和日志路径。

`--resume <session-id> "..."` 会恢复已有会话、刷新当前 system prompt、在兼容时复用 `context_checkpoint.json`，再追加新的 follow-up 任务并继续执行。

`--server` 会启动一个常驻 HTTP 服务，默认监听 `127.0.0.1:8080`，提供：

- `GET /`（内嵌网页对话界面）
- `GET /healthz`
- `GET /api/v1/status`（内置 LLM 的有效 API 类型和模型）
- `POST /api/v1/chat`
- `POST /api/v1/webui/chat`
- `GET /api/v1/webui/workspace`（分页列出工作区目录）
- `GET /api/v1/webui/workspace/preview`（只读预览工作区文件）
- `GET /api/v1/webui/workspaces`、`GET /api/v1/webui/workspaces/directories`、`POST /api/v1/webui/workspaces/open`（选择服务端本地工作区）
- `POST /api/v1/chat/stop`
- `POST /api/v1/serverchan/chat`
- `POST /api/v1/serverchan/bot/webhook`

其中 `/api/v1/chat` 用于基于 `session_id` 的接口对话。
WebUI 的聊天、文件树、预览、状态、停止和 Trace 请求会携带 `workspace_id`；省略该字段时保持兼容并使用启动工作区。

`GET /api/v1/status` 返回内置 LLM 的有效运行时身份，例如 `{"status":"ok","llm":{"api_type":"openai","model":"gpt-4o-mini"}}`。该接口不会暴露 API Key 或供应商端点 URL；WebUI 会在 bqagent 标题下展示这项信息。

`GET /` 提供一个自包含的单页网页对话界面。页面以原生 TypeScript + Vite 开发，生产构建生成哈希化 JS/CSS；入口、资源和 favicon 全部通过 `go:embed` 打入同一个二进制，运行时没有 Node.js、CDN 或磁盘静态文件依赖。浏览器打开 `http://127.0.0.1:8080` 即可直接对话。界面支持明暗主题，并会安全渲染 Markdown 标题、列表、任务列表、表格、引用、链接、图片与带复制按钮的代码块，适合直接阅读 README 等 `.md` 内容。回复通过 `POST /api/v1/webui/chat` 以 Server-Sent Events 逐字流式返回；发送后按钮会切换为停止按钮，通过与渠道无关的 `POST /api/v1/chat/stop` 接口按 `turn_id` 取消当前模型请求和工具执行。取消注册表位于共享对话服务中，其他通道后续接入时无需依赖 WebUI。`event: progress` 会持续报告迭代轮次和工具活动。WebUI 默认不设置固定阶段轮数、阶段时间或整轮超时，会在同一次请求中持续执行到最终回复。流式模型 HTTP 请求不使用 `http.Client` 总时限，但从请求发出起受 `LLM_STREAM_IDLE_TIMEOUT` watchdog 约束；响应头、SSE 数据和 heartbeat 都会续期。浏览器断连只结束当前 SSE 订阅，服务端任务可能继续运行。重连时先查 `GET /api/v1/webui/turns?turn_id=<id>`，非默认工作区同时传 `workspace_id`，避免重复提交。显式停止、已启用的阶段时限或服务关闭可以中断执行。每轮事件先缓存在内存中，超过 512 KiB 时转存到临时文件。回合完成后默认可回放 10 分钟，进程退出后无法回放。非默认工作区每 5 分钟检查一次，空闲 30 分钟且无请求、回合、队列和回放占用时才回收。非流式模型请求仍保留默认两分钟客户端超时。重复工具调用和连续失败仍受循环保护，整体循环仍受 `AGENT_MAX_ITERATIONS`（默认 1000）的失控安全阀约束。需要人工分阶段时，可显式配置正值的 `WEBUI_STAGE_MAX_ITERATIONS` 或 `WEBUI_STAGE_TIMEOUT`，恢复持久化阶段总结和“继续”机制。该网页渠道默认开启，可在[环境变量配置](#环境变量配置)中关闭。

“新会话”菜单支持普通会话和群聊。外部 Agent 在服务启动后异步检测，Broker 立即可用；外部路由、子 Agent 和群聊成员查询会在需要时等待探测结果。群聊使用独立的 `conversation_type=group` session，初始成员名单为 bqagent 加当前检测可用的外部 Agent；`POST /api/v1/webui/group/participants` 和成员栏的“添加成员”按钮可以追加成员，`DELETE` 同一路径或成员标签悬停显示的删除按钮可以移除外部成员。成员变更持久化，但移除不会清除历史发言或外部 session；调度员 bqagent 不可移除。无 `@` 或只 `@bqagent` 时，调度员可以按需通过 `consult_group_agent` 邀请群内外部成员，每次调用由一位成员独立回复。显式 `@成员` 按出现顺序执行，只有同时 `@bqagent` 时调度员才会跟进这些指定成员并汇总。所有成员使用同一 workspace，前序成员结论会加入后续成员的受预算约束共享上下文，并通过 `participant_start`、`participant_message`、`participant_error` SSE 事件单独展示。每个外部成员在同一群聊下保留独立外部 session。群聊仅允许 Run，TUI 暂不提供群聊入口。

输入区还提供“推理强度”选择器，包含**自动、低、中、高、最高（max）**五档。默认“自动”不会向上游发送 effort 参数，因此保持模型或供应商的默认行为；选择会保存在浏览器 `localStorage` 中，并随每次 WebUI 请求显式发送，但不会写入 session 元数据。非自动档位在 OpenAI Chat Completions 中映射为 `reasoning_effort`，在 OpenAI Responses 中映射为 `reasoning.effort`，在 Anthropic Messages 中映射为 adaptive `thinking` 与 `output_config.effort`。

三种内置协议会对 429、5xx、可能恢复的网络故障、结构化流内限流/过载错误和无有效进展超时共享最多 4 次自动重试额度（首次请求之外最多再试 4 次）。默认按 1、2、4、8 秒指数退避，每次附加 0–250 毫秒随机抖动。无进展超时只取消当前请求尝试；重试重新计时并保留已完成的工具结果，不重新执行此前工具。流式请求在已收到文本、推理或工具调用增量后，遇到上述瞬时错误仍可使用剩余重试额度；重试会丢弃上一次尝试的草稿、未完成的工具调用及其实时 token/速度统计，从头生成新回复，协议错误、非瞬时错误和取消不会触发重试。429 与 503 会采用最长 10 秒的 `Retry-After`。如果上游以 400/422 明确拒绝 reasoning 参数，客户端会省略该参数重试；降级成功后会在当前进程中按协议、端点和模型记住该能力限制。重试和降级写入模型日志与 Run Trace。保存的回复正文只包含最终一次尝试的内容；仅输出 token 流（没有消息快照）的界面无法撤回已显示的旧草稿，会在旧草稿后显示一行“上游请求中断，正在重试；以下为重新生成的回复”，再显示新回复。

WebUI 的工作区按钮会打开桌面侧栏或移动端抽屉。侧栏标题中的目录选择按钮可以在运行 bqagent 的机器上浏览用户主目录、启动工作区以及 `WEBUI_WORKSPACE_ROOTS` 追加的允许根目录；确认后的目录会被直接作为工作区根，切换本身不会创建 `.agent`。需要工作区次级配置时，使用侧栏标题中的 `.agent` 创建按钮。每个浏览器分别保存当前工作区，每个工作区分别保存 `session_id`，QQ、微信等其他通道仍固定使用启动工作区。切换期间不会重新加载新目录的 `.env`，模型和进程环境继续使用服务启动时的配置。目录按需分页加载；点击普通文件后，侧栏原位切换到只读预览，再通过返回按钮恢复原文件树位置。UTF-8 文本最多预览前 512 KiB，PNG、JPEG、GIF 和 WebP 图片最多预览 3 MiB，其他二进制文件只显示元信息。文件树在每轮对话结束后自动刷新，也可手动刷新；外部程序在空闲期间产生的改动需要手动刷新才能显示。除任意层级的 `.git` 外，包括 `.env`、`.agent` 和被 `.gitignore` 忽略的内容都会显示，因此不要把 WebUI 暴露给不受信任的访问者。符号链接会显示，但不能展开、预览、选择为工作区或从文件树加入附件。允许选择用户主目录意味着 WebUI 能把其中任意普通目录作为 Agent 工具边界，切勿将未认证的 WebUI 暴露给不受信任的访问者。

WebUI 输入区的 “+” 按钮支持上传浏览器本地文件，或引用运行 bqagent 的服务端 workspace 内路径。每轮最多 5 个文件，单文件最多 2 MiB、合计最多 6 MiB；上传文件保存在 `.agent/uploads/<session-id>/`，同名文件不会覆盖。UTF-8 文本会内联到当轮上下文（每个文件最多 64 KiB，超出时截断并保留可供 `read_file` 使用的完整路径）；二进制文件只注入路径说明。服务端路径必须位于 workspace 内，并通过根目录约束读取，不能借助 `..` 或符号链接逃逸。

`/api/v1/serverchan/chat` 保留为现有的 sendkey 推送型接口：它会生成回复，然后按 demo 中的 `text` / `desp` / `sendkey` 语义把结果推送出去。

`/api/v1/serverchan/bot/webhook` 则用于 ServerChan Bot / 微信回复回流：它接收 Bot webhook 的 JSON update，用入站 `chat_id` 绑定到持久化的 bqagent session，并通过已配置的 Bot 凭据发送回复。可选的 webhook 鉴权配置集中在[环境变量配置](#环境变量配置)章节。

`-d` 是 `--server --background` 的快捷方式。两种写法都会把该服务放到后台运行，并把服务日志写入 `~/.agent/server/server.log`。微信 iLink、QQ Bot 和 ServerChan Bot 的持久状态也统一保存在全局 `~/.agent/server/`，不再写入工作区 `.agent`。如果要真正接 webhook，需要把 `/api/v1/serverchan/bot/webhook` 通过公网 HTTPS 地址或反向代理暴露出去。

默认情况下循环表现为"自动压缩续跑"：当对话接近输入 token 预算时，会把更早的对话摘要（压缩）后**继续**在压缩上下文上推进，而不是在固定轮数处停下。因此轮数上限只是失控保险（默认很高，为 `1000`）。所有上下文预算和摘要模型覆盖均集中在[环境变量配置](#环境变量配置)章节。

命令行默认将会话保存在 `~/.agent/sessions/<workspace-key>/<session-id>/`。`meta.json` 记录 `storage_version` 和 `transcript_mode`。修改环境变量不会转换已登记的会话。无模式标记的旧会话有独立快照时按 full 保护，只有单文件时采用配置默认值。启动服务不会扫描改写历史。

- **审计与工作上下文**。full 在 `messages.jsonl` 追加原始记录，将模型下一次使用的工作上下文单独保存在 `working_messages.jsonl`。compact 只使用前一个文件，执行中追加，结算时用有界上下文原子替换。需要完整审计时应在新建会话前选 full。
- **恢复与历史展示**。恢复时优先使用最新可用的工作快照或追加记录。已标记 compact 的旧双文件会话在写锁内按需迁移，较新的主记录损坏时停止迁移，保留文件供检查。阶段 checkpoint 只有在提示词、来源记录版本等校验通过时才参与恢复。客户端历史由消息投影生成，隐藏审计草稿。带字节预算的历史读取会复用分段索引，无法安全截取时回退到完整投影。
- **并发与取消**。服务内同会话写请求可排队并响应停止。CLI、ACP 和服务写入前先取得上下文共享锁，再取得会话独占写锁并重读状态。其他实例占用时会返回忙碌，等待中的请求取消后不会再执行命令。

在对应工作区、会话空闲时，可单独运行 `bqagent --compact-session <id>`。操作要求当前上下文有非空且不早于原始记录的 full 快照。两个 JSONL 文件先按内容摘要备份到当前上下文的 `full-backup/`，校验后发布 `manifest.json`，再用快照替换主记录。备份含完整对话，需保护访问权限并预留磁盘空间。转换前建议另存整个会话目录。

`bqagent --restore-full-session <id>` 会核对会话、上下文及 SHA-256 摘要，可恢复转换中断时的文件。恢复只接受备份前或转换后的内容，检测到后续改写即拒绝覆盖。转换和恢复都保留备份，无法补回原先已被 compact 丢弃的历史。

微信 iLink 只发送最终回复，避免中间进度提前消耗 `context_token`。

流式回复遇到取消、超时或上游失败时，已收到的正文会带“未完成的回复”标记保存到会话，resume 后可用于接续；本轮仍保留中断或失败状态，未完成的工具调用不会作为已执行操作保存。这不覆盖进程被强制杀死或断电的情况。

这里仍然刻意保持简单：

- 最小后台任务模式本身仍然不是 daemon
- 不做队列服务
- MCP 仅做客户端、且只支持 Streamable HTTP 传输（不支持 stdio/SSE，也不做 MCP server 端）
- 不做向量记忆

## 任务与交付复核

启用 `ENABLE_TASK_TOOL=true` 后，内置 Run 模式和单次 CLI 可用 `task_update` 保存目标、验收项、剩余工作和验证证据。恢复时会话注入当前任务快照。`task_scope` 可将独立问题限定在本轮，保留原任务。Ask 使用只读工具，不续做编程任务。进度记录与本轮结果分开保存，记录失败本身不会将任务判为受阻。`blocked` 和 `awaiting_input` 表示实际阻碍或待用户输入，错误、中断和预算限制优先。详见 [TUI](TUI.md)。

```mermaid
flowchart TD
    Draft["候选答案"] --> Files{"交付文件检查"}
    Files -->|文件缺失或无效| Repair["反馈给主循环"]
    Files -->|超过格式检查上限| Warn["保留答案并提示未核验"]
    Files -->|通过或无需检查| Enabled{"已启用模型复核？"}
    Enabled -->|默认关闭| Ready["交付前检查队列"]
    Enabled -->|开启| Policy{"需要模型复核？"}
    Policy -->|否| Ready
    Policy -->|是| Review["筛选证据并复核"]
    Review -->|通过| Ready
    Review -->|不可用| Warn
    Warn --> Ready
    Review -->|未通过| Repair
    Repair -->|仍有预算| Next["下一次迭代"]
    Repair -->|达到上限| Limit["budget_limited"]
    classDef primary fill:#e3f2ff,stroke:#4282bb,color:#123757
    classDef terminal fill:#e5f6ee,stroke:#41906c,color:#163e2d
    class Enabled,Policy,Review primary
    class Ready terminal
```

运行时在发布前检查明确要求的交付文件，这项检查独立于模型复核。Ask 不要求生成文件。文件检查覆盖常规非空文件，并对 JSON、XML、MusicXML、CSV 做格式检查。格式检查上限为 32 MiB，超限或复核不可用时会提示未完成核验。相同文件错误且内容无变化、连续复核失败各有重试上限，默认 3 次，耗尽时返回 `budget_limited`。被否决的候选不会成为历史答案，full 可在 `bqagent_candidate` 审计记录中保留草稿。内部复核意见仅用于本轮修正，不写入会话或 Trace。

内置 Agent 默认关闭模型复核，不额外收集复核证据。启动前设置 `ENABLE_DELIVERY_REVIEW=true` 后，Agent 才会按需调用复核模型。主任务和修正轮沿用原推理档位。

- 普通问答和单文件读取通常直接结束。单纯要求创建一个指定路径的文件时，文件检查通过且磁盘内容与本轮 `write_file` 成功写入的内容一致，才跳过语义复核。有内容约束、后续修正或多个输出时仍复核。
- 仅由任务进度记录产生的验收项可由本地验证处理。只读解释或直接读取需无变更。简单代码任务需已完成、至多两项验收条件、仅一次成功的文件修改，并有真实且仍有效的测试、构建或静态检查记录。
- 明确要求复核、逐项验收、多项要求，以及本轮 `edit_file` 修改多个不同文件，通常使用 `low`。识别到明确的深入复核或生产部署等高影响操作时使用 `medium`。这些规则依赖请求措辞和工具记录。
- 同一目标下，若被退回的草稿、要求和选中的证据完全相同，复用上次的缺项反馈，仍计入重试上限。输入变化后重新判断。

复核保留用户请求、后续修正、任务目标、验收项和候选答案。运行时按交付路径、验证命令和文本相关性筛选工具证据，最多提交 24 KiB，并受剩余上下文预算限制。长输出只提交原文片段。每个通过项的 `evidence` 可以包含多条引用，每条都必须在所声明来源的单条记录中连续匹配，解释放在 `basis`。旧版单字符串引用仍然有效。

## RunTrace、评估与反馈

RunTrace 默认关闭，可在[环境变量配置](#环境变量配置)中开启。开启后，每次任务会在 `.agent/runs/<run-id>/` 保存结构化追踪，包括模型和上下文版本、token、工具摘要、耗时、错误分类、artifact 和 verifier。关闭时，响应不返回 `run_id`，运行追踪与反馈接口不可用。

`usage` 汇总主请求、复核、上下文摘要和阶段总结的模型用量。`usage_by_purpose` 用 `main`、`review`、`summary`、`checkpoint` 分列调用次数、token、重试、耗时和估算次数。UI 生成速度仅反映对外答复，估算值不等同于供应商账单。CLI 和服务将同一回合结果写入会话及 Trace。为兼容脚本，CLI 在没有运行错误时仍可退出 0，自动化验收应另查回合结果或会话状态。

评估报告的 `source` 标注证据来源，`evidence.turns` 保留各轮模型用量，包括恢复场景的准备回合。当前 28 项中，12 项 `text_fixture` 只校验预置文本，16 项 `offline_agent` 使用脚本模型驱动本地 Agent。结构化校验要求真实工具事件、工作文件、Git 差异、恢复状态、记忆、技能或渠道记录，缺少证据即失败。恢复场景会预置缩短的上下文或阶段 checkpoint，再重新打开会话。HTTP 使用进程内处理器，QQ 和微信使用本地投递与状态存储。文件差异场景需本机 Git。`live` 使用同一套校验接口并调用配置的模型，可能产生费用。参数错误和未知工具场景在首轮注入故障，后续由模型恢复。实时评估按顺序检查指定的工具调用，允许额外的检查步骤。离线回放要求调用序列完全一致。

```bash
go run ./cmd/eval --suite smoke --mode replay
go run ./cmd/eval --suite all --mode replay
go run ./cmd/eval --suite all --mode live --repeats 3

/feedback up 很有帮助
/feedback <run-id> down 没有修改目标文件
```

## 子 Agent

`/agent` 在独立 Git worktree 中异步运行 Claude、Codex、Cursor、OpenCode 或 Pi。结果和 `diff.patch` 位于 `.agent/subagents/<id>/`，应用需显式执行 `/agent apply <id>`。

```text
/agent spawn codex -- 修复指定测试并说明原因
/agent list --status running
/agent wait <id> --timeout 30s
/agent result <id>
/agent interrupt <id>
/agent resume <id> -- 继续并补充测试
/agent apply <id>
/agent cleanup <id>
```

主工作区默认需干净。`--include-dirty` 会先复制已有改动及允许的未跟踪文件，再记录初始树 `base_tree`。临时索引只计算子任务新增的差异，含二进制改动及允许的新文件。复制时会跳过工作区运行目录及明确的敏感文件。子任务新增 `.env` 等受限文件时，补丁生成会报错并保留工作树。`token_budget.go` 等普通源码可正常交付。应用前仍需人工检查敏感信息。

`execution_succeeded` 表示执行已成功。`patch_status` 可为 `ready`、`empty`、`failed` 或 `applied`，`changed_files` 列出变更。无文件变化的分析任务可成功。补丁生成失败会保留结果和 worktree，使用不带追加指令的 `/agent resume <id>` 可只重试交付。应用前校验补丁摘要和目标基线。清理会拒绝未能生成补丁、补丁损坏或存在未交付改动的工作树。

## 结构化 Memory

Memory 的事实源为 `.agent/memory/entries.jsonl`，支持 revision、来源 run、置信度、supersedes、敏感确认和中文 n-gram 检索。旧的 `MEMORY.md` 与最近两天 daily memory 会幂等迁移并保留原文件。

检索复用内存中的最新版本和倒排索引，访问时间单独合并写入 `usage.json`，每条记录每小时至多持久化一次。检索不增加内容版本。待确认的替代提案保留旧记录的有效性，确认时在同一写锁内校验目标版本并原子发布变更。若目标已更新，需重新核对并提出替代。

```text
/memory list
/memory search Go 项目约定
/memory confirm <mem-id>
/memory compact
```

召回只用 `memory` 的 `search` / `list`；写入可用 `memory` 的 `add` / `replace`，或兼容的 `mem_save`。

## 示例

```bash
# 让智能体检查仓库
go run ./cmd/agent "当前仓库里有哪些文件？"

# 交互式 TUI
go run ./cmd/agent

# 使用 workspace 规则和技能
go run ./cmd/agent "遵循当前 workspace 规则并总结可用技能"

# 后台运行
go run ./cmd/agent --background "扫描代码库并总结关键文件"
```

---

## 许可证

MIT
