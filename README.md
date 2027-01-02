# VERA-Client

**VERA 的本地客户端：SQLite 存储、草稿与发送顺序、turn/run 读取、M3 人审页面。**

自带一个 loopback 开发 Web 宿主，用来在本机驱动一次完整的「交流 → 工具 → 修改 → 人审」流程。不是生产客户端。

## Why this exists

用户输入不能在网络抖动时丢失，也不能在服务端说「没收到」时重复。本仓把「先落盘、再发送」做成客户端职责：草稿和输入先写本地 SQLite 并耐久保存，发送失败或结果不明时零重发、丢回执先核实；M1 的 SSE 续读与 Stop、M3 的人审证据展示都由真实的客户端状态支撑。

## Quickstart

要求：Go 1.27.4、Node.js 24.19.0（render smoke 用，版本 pin 在 `.node-version`）、Git（Bash 环境）。

```bash
bash scripts/check.sh   # gofmt / vet / test / build + 可执行 render smoke（node 缺失/版本不符 exit 2）

# 1. 先启动 Agent 开发宿主（见 VERA-Agent），拿到 http://127.0.0.1:<agent-port>
# 2. 启动本地 Client 宿主（--dir 默认 %LOCALAPPDATA%\VERA\client）
go run ./cmd/vera-client-host --agent http://127.0.0.1:<agent-port> --listen 127.0.0.1:8787
```

启动后打开打印出的 `http://127.0.0.1:<port>`：新建会话 → 输入 → 看流式/工具状态 → Stop → 看 diff/验证/人审 → 接受或拒绝。

## What it does

| 能力 | 说明 |
|---|---|
| 本地存储 | SQLite（宿主独占锁、版本/格式校验、事务写）；新会话先是本地草稿 |
| 草稿与发送 | 建会话产生本地草稿，首条输入时 Agent 侧会话才形成；输入先耐久保存再发送 |
| M1 turn/run | 显式 turn、SSE 事件按 seq 去重/续读（Last-Event-ID）、Stop、历史读取 |
| M3 人审 | 候选 manifest + 五类证据引用/有界 content、accept/reject、按候选或任务读回决定 |
| 会话标题 | Agent 权威的可变标题；列表/当前标题旁内联改名，乐观更新、失败回滚、版本冲突提示刷新 |
| 页面 | 单页 Web + 同源 JSON API；loopback Host、同源 Origin、启动时固定 Agent instance id |

## Reasoning boundary (static)

客户端公开面不提供 reasoning 字段或事件：`contracts.EventTypes()` 的闭集 13 个事件名不含 reasoning/thinking；`TurnInfo`、`TurnMessage`、`TurnRecord`、`RunReadResult` 等公共载荷/历史/结果类型不声明 reasoning/thinking 字段或 JSON tag；普通历史读回与拒绝/不确定响应中注入的未知 `reasoning_content`/`reasoning`/`thinking` 字段被忽略。`thinking_boundary_test.go` 同时静态扫描 Go 生产源码与 `web/` 下生产文本资源（排除测试、测试夹具和文档），断言扫描文件非空且命中为 0（当前 31 个文件）。

这只是客户端静态边界证据：不改变 wire、不删除字段、不新增公共 reasoning 表面；`RunEvent.Payload` 仍按共享契约作为不透明 JSON 透传。真实 disabled/全链路扫描属于主仓验收证据，不在本仓静态测试范围内。

## Run against the Agent

```bash
# Terminal 1（Agent 开发宿主，SQLite bootstrap）
VERA_AGENT_SQLITE_PATH="$PWD/agent.db" \
  go run ./cmd/vera-agent-dev --dev-unauthenticated --addr 127.0.0.1:0 \
  --agent-instance dev-1 --access-file "$PWD/access.json"

# Terminal 2（Client 宿主）
go run ./cmd/vera-client-host --agent http://127.0.0.1:<agent-port> --listen 127.0.0.1:8787
```

宿主启动时 `GET /health` Agent 以固定 instance id；Agent 不可达不阻塞启动，但相关操作会失败并如实返回。

## Limits and non-goals

- **Development-only, loopback-only**：无认证、无授权生命周期、无隔离、无 TLS、无多用户；不得暴露到非本机。页面上的 `local-development` 标签不是安全控制。
- 不做生产服务、真实模型直连、云端同步或跨机工作区。
- 只负责客户端；Agent/Router 的行为与合同以各自仓为准。

## Layout

```text
cmd/vera-client-host/   # 开发 Web 宿主
internal/hostapi/       # 页面/API handler、会话转发、本地状态合并
internal/store/         # SQLite store、存储位置校验、宿主锁与 driver 适配
web/                    # 单页（HTML/CSS/浏览器 JS）
web/test/               # 可执行渲染 smoke
store_facade.go / draft*.go  # 根包存储 facade 与草稿/发送顺序
runwire.go / runstream.go  # M1 turn/run HTTP seam 与 SSE 读取
reviewwire.go           # M3 人审决定 HTTP seam
scripts/check.sh        # 门禁（含 node render smoke）
```

## Documentation

- [AGENTS.md](AGENTS.md)：实现边界、门禁与依赖纪律
- [docs/wp-c00-sqlite-driver-evaluation.md](docs/wp-c00-sqlite-driver-evaluation.md)：SQLite 驱动选择与许可/成本

## License

Code: Apache-2.0（见 [LICENSE](LICENSE)）。
