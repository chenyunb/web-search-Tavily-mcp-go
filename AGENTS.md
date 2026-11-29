# Tavily MCP Go 版交接

## 代码范围

`main.go` 合并了原版 `src/index.ts`、`src/format-results.ts` 和 `src/safe-error.ts` 的职责，`go.mod` 声明独立模块。延续单文件、仅用 Go 标准库的设计，使用简体中文注释说明关键取舍。原版 `src/` 和 `build/` 仅用于比对行为，Go 版的改动落在本目录。

## 请求链路

- `main` 逐行读取 stdio JSON-RPC 消息，由 `handle` 路由 `initialize`、`tools/list` 和 `tools/call`。标准输出承载协议消息，诊断写入标准错误。`--list-tools` 是独立的命令行入口。
- `toolDefinitions` 声明工具。`callTool` 将六个工具映射到 Tavily 的搜索、抽取、爬取、站点地图、研究和反馈接口，并通过 `post`、`request` 发出请求。搜索的默认参数会覆盖同名调用参数。`stripEmptyValues` 清理搜索和反馈的空字段，同时保留 `false` 和 `0`。
- 搜索与抽取共享 `formatResults`，搜索输出保留请求 ID 和逐条结果 ID，供反馈工具引用。爬取预览和站点地图分别由 `formatCrawl`、`formatMap` 处理。`keylessEnvelope` 识别可恢复错误，`describeError` 和 `maskKeys` 负责诊断脱敏。修改错误路径时，检查上游错误正文是否绕过了脱敏。

## 多密钥与提示词

- `loadAPIKeys` 以逗号、分号或空白分隔密钥，按首次出现的顺序去重。`nextKey` 使用原子计数取模，每次有效工具调用只取一次。六个工具共享计数，POST 的请求头和请求体使用同一密钥。空池走无密钥模式。
- `researchResult` 沿用创建任务的密钥轮询，避免后续查询切到无权访问该任务的凭据。轮询从 2 秒开始，按 1.5 倍递增，间隔上限为 10 秒。`mini` 使用 5 分钟窗口，其余使用 15 分钟窗口。均摊以进程内的工具调用次数为单位。研究轮询次数和各接口的实际计费额度会有差异。
- `instructions` 通过 `initialize` 返回给 MCP 客户端。保持提示简短，保留必搜和免搜条件、自然语言查询、400 字符上限、指代消解、时间锚点、多维查询拆分、原文核实与来源引用。查询长度及拆分属于模型提示，服务端未强制执行。

## 已知兼容差异

- `toolDefinitions` 当前仅提供简化描述和 `type: object`，与原版完整参数 schema 有差异。`callTool` 的参数整形和 `--list-tools` 输出也有简化。补齐兼容性时逐项对照原版工具声明、出站请求和格式化文本。
- 研究接口目前只走 POST 后轮询。原版遇到 `research_stream_required` 时切换 SSE 的逻辑尚未移植。
- stdio 按顺序处理请求，研究轮询会阻塞后续消息。当前 `notifications/initialized` 会输出 `{}`，`handle` 也尚未传递 `callTool` 返回的错误标记。修改 MCP 层时，检查通知静默和 `result.isError` 语义。

## 回归验证思路

用自定义 `http.RoundTripper` 捕获虚拟请求，核对密钥分隔和去重、轮换顺序、请求头与请求体一致性，以及研究 POST 和后续 GET 的密钥绑定。用多次并发调用 `nextKey` 检查分布，再从 stdio 发送 `initialize` 核对提示词。格式化改动可使用固定 JSON 响应比较输出，重点检查请求 ID、结果 ID 和空行。
