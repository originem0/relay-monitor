# Relay Monitor

OpenAI 兼容中转站监控面板 + 智能路由代理。单二进制部署，浏览器 Dashboard，自动巡检 + 手动检测，能力回归，一个代理 Key 统一对外。

本文介绍当前版本的部署、配置和操作。[系统重设计](docs/system-redesign.md)、[设计补全](docs/design-supplement.md)和[基线工程审查](docs/code-review-cc25b08.md)记录了设计演进。

## 功能

- **Dashboard 总览** — 站点卡片网格，健康分/余额/正确率/延迟一目了然，支持搜索过滤（站点名称或 URL）。置顶站点始终排在未置顶站点之前，包括已禁用的置顶站
- **模型视图** — 跨站点聚合，提供统计概览、模型搜索和组合筛选，可展开查看各站明细。移动端分行展示，一键复制配置（Claude Code / Codex CLI / OpenCode）
- **能力回归** — 按需运行十道固定题，记录有效题数、模型自述和实际回答，便于跨轮比较。路由只使用有观测的样本。
- **智能路由代理** — 统一 `/v1` 端点，多维评分 + 实时反馈 + 自动 failover + 重试超时递减
- **能力探测** — 按真实流量验证流、工具及组合能力，Claude Code 标记要求对应的 Messages 探测记录
- **余额监控** — 为提供面板令牌的站点尝试刷新余额，显示最近一次成功结果和查询状态
- **SSE 实时推送** — 巡检和指纹检测进度实时展示，30s 心跳保活穿透 nginx/CDN 空闲断连，断线自动重连
- **站点管理** — Web 上管理站点，详情页右上角可置顶或取消置顶；展开编辑即可查看已保存的凭据、选择客户端协议和设置出站方式
- **安全防护** — CSRF Origin/Referer 校验、XSS 转义、Provider 名称和 URL 格式验证

## 快速开始

```bash
# 编译
go build -o relay-monitor .

# 准备配置
install -m 600 config.toml.example config.toml       # 应用配置（proxy key 留空则启动时自动生成）
install -m 600 providers.json.example providers.json # 编辑填入你的中转站信息

# 启动 Dashboard（此配置示例监听 8090）
./relay-monitor
# 打开 http://127.0.0.1:8090
```

> config.toml 与 providers.json 都含凭据，已被 .gitignore 忽略，不要提交到公开仓库。

这项目是 **原生单二进制**，默认就该直接跑，不需要 Docker。除非你的运维体系已经强绑定容器，不然为了它再包一层 Docker 只是多一层缓存、镜像和排障噪音。

## 部署

### Linux 服务器

```bash
# 编译
go build -o relay-monitor .

# 配置监听地址（仅本地，配合 nginx 反代）
# config.toml
listen = "127.0.0.1:8090"
external_url = "https://your-domain.com"    # 面板显示的外网地址

# nginx 的管理路径配置 Basic Auth，/v1/ 保留代理 Bearer 鉴权
```

默认管理入口仅接受回环连接及本机 Host。通过本机反代访问时将 `external_url` 设为浏览器实际访问的地址，并在反代上为页面和 `/api/v1/` 配置管理员认证。应用的 `admin_password` 可以在 `config.toml` 顶层设置，用户名为 `admin`，远程连接应使用 TLS。nginx 和应用分别执行 Basic Auth 时，可在管理 location 的私有 include 中设置后端 Authorization，推理 location 直接转发调用方的 Bearer。配置文件和生成的密钥文件应仅服务账户可读写。

systemd 示例可保存为 `/etc/systemd/system/relay-monitor.service`。将账户和路径替换为实际安装位置。

```ini
[Unit]
Description=Relay Monitor
After=network-online.target

[Service]
User=relay-monitor
WorkingDirectory=/opt/relay-monitor
ExecStart=/opt/relay-monitor/relay-monitor
UMask=0077
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

安装 unit 后运行 `systemctl daemon-reload` 和 `systemctl enable --now relay-monitor`。

如果你不需要 systemd，直接在宿主机启动也完全可行：

```bash
./relay-monitor
```

示例配置将数据存到 `./data/relay-monitor.db`。省略 `data_dir` 时数据库位于当前目录，名为 `relay-monitor.db`，配置从当前工作目录的 `config.toml` 和 `providers.json` 读取。你用什么目录启动，就在那个目录维护状态。

## 智能路由代理

在 `config.toml` 中启用代理，即可将所有中转站聚合为一个统一入口：

```toml
[proxy]
enabled = true
api_key = "sk-relay-your-key"    # 留空则每次启动用 crypto/rand 随机生成（本次值保存在 data_dir/proxy-api.key，重启轮换）
request_timeout = "30s"
stream_first_byte_timeout = "30s"
stream_idle_timeout = "60s"
max_retries = 2
retry_uncertain = false              # 默认不重放可能已被上游执行的请求
max_concurrent_requests = 16
max_requests_per_minute = 120
max_request_body_bytes = 8388608      # 全局硬上限，默认 8 MiB
max_responses_body_bytes = 2097152    # /v1/responses 更严格，默认 2 MiB
```

启动后，下游应用只需对接一个端点：

```bash
# 查看可用模型
curl http://127.0.0.1:8090/v1/models -H "Authorization: Bearer sk-relay-your-key"

# Chat Completions（自动路由到最佳站点）
curl http://127.0.0.1:8090/v1/chat/completions \
  -H "Authorization: Bearer sk-relay-your-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-5.2","messages":[{"role":"user","content":"hi"}]}'

# Responses API（同样支持，自动路由）
curl http://127.0.0.1:8090/v1/responses \
  -H "Authorization: Bearer sk-relay-your-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-5.4","input":"hi"}'
```

Responses 后台响应会固定归属到创建它的站点。代理支持按响应 ID 查询、读取 input items 和删除。上游执行状态不明的请求默认不会自动换站重放，以避免重复计费。`retry_uncertain = true` 会恢复这类重试，并接受重复执行风险。代理入口还受全局并发和每分钟请求数限制。

### 配置 Codex CLI

在 `~/.codex/config.toml` 中：

```toml
model = "gpt-5.4"
model_provider = "relay"

[model_providers.relay]
name = "Relay Monitor"
base_url = "https://your-domain.com/v1"
wire_api = "responses"
experimental_bearer_token = "sk-relay-your-key"
```

### 配置 Claude Code

Claude Code 使用 Anthropic API 格式，不能直接对接 OpenAI 兼容 proxy。需要通过协议转换工具（如 [claude-adapter](https://github.com/shantoislamdev/claude-adapter)）桥接，或者直连支持 Anthropic 格式的中转站：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://relay-that-supports-anthropic-format.com",
    "ANTHROPIC_AUTH_TOKEN": "your-key"
  }
}
```

模型页的「配置」会在站点使用 Anthropic Messages、基础检测通过且近 48 小时内确认支持工具调用和流式传输时提供 Claude Code 直连配置。生成的客户端配置使用占位密钥，请按目标端点填入代理 Key 或站点 API Key。

### 路由评分

每个 (站点, 模型) 的路由分数由三部分组成：

| 信号 | 权重 | 来源 | 更新时机 |
|------|------|------|----------|
| 延迟 | 45% | 巡检测得的响应时间 | 每次巡检 |
| 健康分 | 45% | 站点正确率 | 每次巡检 |
| 合成能力样本 | 10% | 最近 48 小时内有效的可选样本 | 指纹检测后 |

合成样本只会轻微调整优先级，不能证明模型身份或真伪。缺少有效样本时按 45% 延迟和 45% 健康分计算，未通过单次算术样本的可用模型仍保留为低优先级备用。计算后乘以站点的 **Priority 倍数**（默认 1.0）和站点状态系数。选路先按请求兼容级别排序，从最佳级别分数最高的最多三个候选中按权重选首站。增大 Priority 会提高竞争权重。

在此基础上叠加两层实时修正：

- **错误率惩罚**（每次请求实时计算）：10 分钟滑动窗口，分数 × (1 - 错误率)。最少 5 个请求后才生效
- **Circuit Breaker**（每次请求实时检查）会降低 Suspect 和 HalfOpen 的分数，通常跳过 Open 候选。HalfOpen 每次只放行一个恢复探测。

### Failover

请求在写出响应前遇到可重试错误时会尝试下一个候选，默认最多换站两次。默认普通请求超时和流式首字节超时依次为 30、15、7.5 秒，重试下限为 5 秒。

| 上游返回 | 行为 | 触发 Breaker |
|----------|------|-------------|
| 5xx / 429 | 尝试下一站 | 计入失败窗口 |
| 404 | 尝试下一站 | 计入失败窗口 |
| 401 / 403 | 尝试下一站 | 计入失败窗口。具体原因查看上游响应 |
| 413 | 立即换站 | 否（请求体过大，换站可能命中更大上下文的站点） |
| 其他 4xx | 不换站，透传给客户端 | 否 |

### 错误率统计

错误率按 **(站点、模型、端点)** 独立统计。窗口由最近十个分钟桶组成，读取时排除过期样本。

上游服务、协议和连接错误计入质量惩罚。下游取消、输入错误及请求超出某站预算不会拖低其他请求形状的健康度。所有候选均限流或均拒绝请求大小时分别保留 429 或 413。

**Failover 中的独立计算**：每次 failover 重试都是独立的一次记录。例如请求 `gpt-5.4`，proxy 先试站点 A 返回 503，再试站点 B 返回 200——站点 A 记 1 次请求 + 1 次错误，站点 B 记 1 次请求 + 0 次错误。用户侧这次请求是成功的，但站点 A 的错误率会上升。

**对路由的影响**：错误率参与路由评分，`score × (1 - 错误率)`。需要累计至少 5 次请求后才生效，避免小样本噪声（第一个请求失败不会直接变成 100% 错误率惩罚）。

**Proxy 页面显示**：页面上的错误率 = 该站点在所有模型上的总错误数 ÷ 总请求数。

### Circuit Breaker

针对每个站点、模型和端点独立维护状态：

```
Healthy → (2次失败) → Suspect → (3次失败) → Open → (60s冷却) → HalfOpen
                                                                    |
                                                         成功 → Healthy
                                                         失败 → Open
```

失败计数窗口为 5 分钟。半开探测成功后恢复 Healthy，失败时重新冷却。符合条件的候选全部熔断时，服务可在冷却期间额外放行一次恢复探测。

### API 格式兼容

代理分别处理 Chat Completions 和 Responses，按端点、流式、工具需求、联合能力样本、运行时错误率与熔断状态选站。Responses 的可选工具和强制工具使用各自的联合能力记录。Anthropic Messages 兼容结果可用于生成站点直连配置。

### Responses 与流式转发

- 代理在协议终态检查输出和所需工具。传输提前 EOF 时将已写响应记作 partial，已取消的客户端停止换站。
- `previous_response_id` 绑定产生它的站点与配置版本。映射保存 30 天，`store=false` 的新结果跳过保存。未知引用返回 409，原站暂时不可用返回 503。升级前且没有归属记录的会话可重传对话历史。
- 托管工具在执行结果不明时停止跨站重放。代理向上游传递调用方提供的 `Idempotency-Key`。普通无状态推理在响应丢失后重试仍可能在多个供应商产生费用。
- 全局请求体默认 8 MiB，Responses 默认 2 MiB，非流式上游正文最多缓冲 32 MiB。

### 巡检与手动刷新

调度默认每 8 小时触发。距上次定时全量达到 24 小时会执行全量，期间执行快速巡检。重启会根据上次完成或部分完成的定时任务结束时间恢复调度，快照为空也不额外补跑。首轮安装立即检测。

快速巡检优先检查过去七天经代理请求过的模型和顶层 `watch_models` 名单。全局已有需求时，本站没有匹配模型就只读取目录，首页标为「仅查目录」。尚无需求记录及关注项时，以各厂商旗舰作为初始样本。全量每站最多检查 40 个模型，先分配关注与活跃模型，再按厂商分配剩余名额。设 `max_models_per_provider = 0` 可取消上限。近期高频请求的 Responses 形状在候选站共享探测优先级，以覆盖备用站。

首页和站点详情显示每站最近一次记录的巡检，包括快检和只有目录结果的巡检。详情页模型表逐行显示最新实测时间，并标出快检测过的模型。表头保留上次全量的时间。打开「最近检测」可以查看整轮任务的状态、逐模型结果和历史，也可以取消运行中的任务。站点详情的「单站快检」沿用快速巡检的抽样规则。「测试当前站点模型」会启动一次单站全量巡检。运行记录页可切换最近 30 个任务，查看每轮的站点结果和模型实测。升级前已被覆盖的站点记录会标为缺失。

新增站点时由首次巡检统一读取目录。编辑页默认勾选延后检测，保存连接变更时会清除旧配置对应的快照，等下次全量巡检再建立路由证据。直接提交编辑接口时可传入 `defer_check=1` 延后检测。

同一站点的目录查询、协议回退、复核、工具和能力探测共享请求间隔。单个模型遇到 401、402、403 或 429 会保留为该模型的检测结果，继续检查本站后续模型。首个符合条件的 429 会按 `Retry-After` 等待并重试一次，等待时间最多 30 秒。目录阶段若无法读取模型目录，则无法开始该站的模型检测。数值题缺少数字或包含链接时标为无有效数值，跳过复核。

首页排序先比较置顶状态，所以所有置顶站点都排在未置顶站点前面，禁用状态不影响置顶优先级。置顶组和未置顶组内部再按启用状态、模型可用性、健康分、可用模型数量、巡检时间和站点名称排序。详情页右上角提供置顶和取消置顶操作。

站点详情的「巡检诊断」会显示目录请求地址、当前出站方式以及已保存的目录失败记录。「官方客户端对照」用于手工记录上游支持的本地 CLI 实测结果。记录随本站连接配置保存，供人工对照。

对话巡检和能力回归会跳过目录 `kind` 明确标为向量、重排或决策的模型，并沿用模型名过滤规则。全量巡检成功读取目录但没有可测的对话模型时，站点显示「无可巡检的对话模型」。展开站点详情的「显示非对话模型」可以按需查看上游目录中的模型 ID 和类型。

在「模型」展开目标模型，点击「检查流式兼容」会向当前基础检测通过且开启路由的候选发一次单轮 Responses 流式探测，允许模型自行选择工具。「高级检查」提供强制调用和工具结果往返。自动选择允许完整文本响应，强制调用验证工具名、调用 ID、参数与协议终态。单轮得出明确结论后会更新相应的选路证据。检查依据上游计费规则产生用量。

模型页的「工具结果往返」可手动模拟无状态 Responses 客户端。第一轮用虚构订单检查函数选择和参数。收到一次正确的取件码查询后，本地生成取件码，第二轮向同一站点发送合成对话、上游返回的输出项和对应 `call_id` 的 `function_call_output`。流正常结束且最终答复准确返回取件码，整次检查才通过。自动模式下模型直接回复文字时，任务记录“未观察到工具往返”。结果页展示失败阶段、每轮首个文本或工具数据的等待时间、非空增量事件数和总耗时。每站最多两次请求，每次输出上限 200 token，使用 `store=false` 和 `reasoning.encrypted_content`。这些结果写入任务历史，单轮能力证据继续用于选路。

新代理轨迹为适用的无状态流式函数请求保存两项计数，用户消息最多计 3 条，函数最多计 4 个。合成场景采用近七天同模型、同工具选择模式下最常见的计数组合。没有可用的结构记录时使用 2 条用户消息和 2 个函数的默认样例。模拟用的消息、函数和工具结果在本地构造。

```text
POST   /api/v1/check/trigger                  全量巡检，?mode=quick 运行快速巡检
POST   /api/v1/check/trigger/{name}           指定站点，默认全量，?mode=quick 快检
POST   /api/v1/check/stream-tools            表单字段 model、tool_choice（auto 或 required）、scenario（single 或 roundtrip）
GET    /checks/{run_id}                       本轮状态与逐站结果
GET    /checks/latest                         最近一次任务
DELETE /api/v1/check/runs/{id}               取消任务
```

### 当前快照与检测历史

- `check_results` 保存历次巡检和手动检查的逐模型结果。
- `provider_check_history` 保存每轮的站点结果，包括目录失败和未抽到模型的站点，随任务记录过期。
- `current_results` 保存最近一次由系统采纳的全量结果，供站点详情、模型页和代理候选使用。快速巡检只写历史和最近巡检记录。完整全量巡检有答对模型时才追加能力探测。

几条保证快照“同步”的规则：

- **严格反映本轮**：全量巡检结果原样写入，不跨轮保留。某模型这轮临时失败（503/超时）就如实记为失败，不会用上一轮的旧结论冒充——也就不会出现“同一站点各模型检测时间相差好几天”的现象。
- **统一检测时间**：一个站本轮所有模型共享同一个 `checked_at`（该站检测完成的时刻），而不是逐模型各记各的。
- **死站按错误类型处理**：全量巡检时若目录明确为空、全站鉴权失败或端点明确不存在（持久性错误），该站快照会被**清空**——立即从模型页首选和代理路由消失，不再拿旧模型冒充可用；连接超时这类**临时**网络错误则保留旧快照（大概率只是一次抖动）。
- **自动过期**：检测时间超过 48 小时的快照行会在启动时和每日清理时清除。选路也会在读到过期记录时跳过对应候选。
- **替换条件**：完整覆盖本站本轮计划的全量巡检才替换快照。中断的巡检和快速巡检的逐模型结果保存到历史。

有逐模型结果时，健康分按本轮答对的比例计算。即使站点显示 `down`，符合路由条件的单个模型仍可承接请求。运行时的熔断计数与错误率会随实际请求更新。

### `/models` 和 `/proxy` 的区别

这两个页面故意不是一个语义：

- `/proxy` 只看 **当前可路由子集**。这里出现的 provider / model，代表 proxy 此刻真的可能选它
- `/models` 看的是 **当前 provider 快照**，包括失败项、未抽到指纹的项、不可路由但仍在当前快照里的项

所以“模型页能看到某个 provider”不等于“proxy 还会选它”。要看真实选路，先看 `/proxy`，再看 `/api/v1/proxy/stats?debug=...`

### 指纹抽样策略

网页和命令行共用一份抽样计划。每站只查看最近一次全量或快速巡检，跳过已禁用、连接配置变更、记录超过 48 小时、巡检异常、任务取消、本站未测模型或没有答对模型的站点。即使更早的全量快照仍有可用模型，也不回退使用。打开能力回归页即可查看名单、跳过原因和请求上限，不会访问上游。

每站从通过的模型中跨厂商合计选取最多 3 个，复用实测协议。旧记录没有协议字段时按原配置尝试一次。回归时不再请求模型目录。每模型最多 10 道题和 1 次厂商自述，门槛题答错即结束该模型，遇到请求失败则结束本站本轮回归。每站请求间隔至少 2 秒。

网页运行后保存样本，命令行只输出结果。得分只反映有效题的表现，无法证明模型身份或版本。

### 路由调试

查看某个模型的静态候选分数。若应用配置了 `admin_password`，在本地调试命令中增加 `-u admin`，由 curl 提示输入管理员密码。

```bash
curl http://127.0.0.1:8090/api/v1/proxy/stats?debug=gpt-5.4
```

这只返回 `static_scores`，不包含请求形状约束，不能直接等同于真实 `/chat/completions` 或 `/responses` 的最终选路。

查看某类请求的真实候选顺序：

```bash
curl "http://127.0.0.1:8090/api/v1/proxy/stats?debug=gpt-5.4&format=responses&stream=true&tools=true&tool_call=true"
```

返回 `request_candidates` 和 `static_scores` 两部分。`request_candidates` 使用和真实 proxy 一致的能力过滤、breaker、错误率惩罚和 match rank；`static_scores` 只是底表快照。编辑站点 Priority 后立即生效，无需等待巡检。

`POST /api/v1/routing/explain` 支持 JSON 字段 `model`、`endpoint`（`chat` 或 `responses`）、`stream`、`tools`、`tool_required`，用于查看指定请求形状的候选和过滤原因。`/proxy` 页面与 `/api/v1/proxy/traces` 提供真实请求和换站记录。

## 配置

### 在页面中编辑站点

展开站点详情页的「编辑站点信息」，API Key 和面板令牌会加载到各自的输入框，可以选中复制或改写。页面按需通过管理员认证读取单项凭据，响应禁止缓存。保存时仅提交改过的凭据。更换上游源地址需输入目标站的 API Key。

面板令牌用于查询兼容 new-api/one-api 的 `/api/user/self`，可留空。详情页显示未配置、待查询、上次余额或余额暂不可查。站点的推理请求使用 API Key。若上游返回 403，按原始报错核对账户的模型权限、订阅额度及其支持的客户端。

### 出站代理

部署侧在 `config.toml` 顶层填写可访问的 `outbound_proxy_url`（HTTP 或 HTTPS），例如本机已有 HTTP 代理时的 `http://127.0.0.1:10809`。应用重启后，可在各站「编辑站点信息 → 出站方式」选择「使用代理访问」。默认出站方式为直连，终端的 `HTTP_PROXY`、`HTTPS_PROXY` 环境变量不参与本站选择。

开启出站代理的站点，其目录、巡检、能力、余额及 `/v1` 转发均经指定代理。切换出站方式会使旧配置的路由证据失效，并触发已启用站点的单站全量巡检。出站代理连接失败时，本站尝试会报告连接失败。`[proxy]` 配置的是对下游提供的统一 `/v1` 入口。

### providers.json

```json
[
  {
    "name": "站点名称",
    "base_url": "https://example.com/v1",
    "api_key": "sk-xxx",
    "access_token": "面板令牌（可选，用于余额查询）",
    "api_format": "chat",
    "client_mode": "generic",
    "use_outbound_proxy": false,
    "disabled": false,
    "route_paused": false,
    "priority": 1.5,
    "pinned": true,
    "note": "备注信息"
  }
]
```

- `api_format` 可选 `chat`（默认）或 `responses`。普通模式按配置和模型选择探测格式。
- `client_mode` 可在「高级选项」选择。`generic` 使用 OpenAI 兼容协议，`codex` 使用 Responses，`claude_code` 使用 Anthropic Messages。`auto` 按模型族选择后两种模式。使用 Anthropic Messages 的站点可用于检测和客户端直连。
- `codex_user_agent`、`codex_originator`、`claude_code_user_agent`、`anthropic_version`、`anthropic_beta` 可按站点覆盖请求头。未配置 CLI User-Agent 时，服务会从 OpenAI Codex CLI 和 Anthropic Claude Code 的官方 npm 包每六小时读取一次最新稳定版。`anthropic_beta` 设为 `none` 可关闭该头。
- `access_token` 可选，`quota_per_usd` 用于将面板 quota 换算为美元，默认 `500000`。
- `use_outbound_proxy` 默认为 `false`，开启后使用顶层 `outbound_proxy_url`。
- `disabled` 同时停用巡检和路由，`route_paused` 仅停用路由。两项默认为 `false`。
- `priority` 路由倍数，默认 1.0，大于 1 则优先路由
- `name` 不能包含 `< > " ' \ `` 等特殊字符
- 同域重复条目的账号或身份配置有冲突时加载报错。兼容的重复项可以补全缺失的面板令牌或初始余额。CLI 在服务运行时通过本机管理接口提交修改。

### config.toml

```toml
listen = "127.0.0.1:8090"               # 监听地址
check_interval = "8h"          # 自动巡检间隔
watch_models = []               # 人工优先跟踪的模型 ID
retention_days = 7             # 检测历史保留天数（<1 时回退默认值 7；每 24h 定时清理一次）
max_concurrency = 16           # 并发检测站点数（<1 时回退默认值 16）
request_interval = "2s"        # 站内模型间隔
max_models_per_provider = 40   # 单站单轮最多检测的模型数（0 = 不限制）
ssl_verify = true              # 保持证书与主机名校验。私有 CA 用 tls_ca_files 按主机配置
external_url = ""              # 外网访问地址（Proxy 页面显示用）
# admin_password = ""          # 管理面 Basic Auth，远程浏览通过 HTTPS 反向代理
# outbound_proxy_url = "http://127.0.0.1:10809" # 为明确启用的站点配置出站代理
data_dir = "./data"            # SQLite 和自动生成的代理 Key 存放目录
providers_file = "providers.json"
balance_threshold = 5.0        # 站点余额标色阈值（美元，设为 0 关闭）

[proxy]
enabled = false                # 启用智能路由代理
api_key = ""                   # 代理 API Key（留空自动生成；勿提交真实 key 到公开仓库）
request_timeout = "30s"        # 非流式请求超时
stream_first_byte_timeout = "30s"  # 流式首字节超时（仅约束首字节，不限制整条流时长）
stream_idle_timeout = "60s"    # 流式空闲超时（流中途静默超过此值判定断流）
max_retries = 2                # 最大重试次数
retry_uncertain = false        # 是否在执行状态不明时换站重试
max_concurrent_requests = 16   # 代理入口最大并发请求
max_requests_per_minute = 120  # 代理入口全局速率限制
max_request_body_bytes = 8388608    # 任意代理请求的硬上限（默认 8 MiB）
max_responses_body_bytes = 2097152  # /v1/responses 更严格的上限（默认 2 MiB）
```

## CLI 模式

```bash
relay-monitor                    # 启动 Dashboard（默认）
relay-monitor --all              # CLI 全量测试
relay-monitor --list             # 列出已启用站点的模型
relay-monitor --fingerprint <站名> # 运行可选能力回归并输出结果
relay-monitor --add              # 交互式添加站点
relay-monitor --remove           # 交互式删除站点
relay-monitor "站点名"            # 测试指定站点
```

## 技术栈

- `go.mod` 要求 Go 1.26.11 或更新版本，推荐工具链为 Go 1.27.4。构建输出为单个二进制。
- SQLite（modernc.org/sqlite，纯 Go，无 CGO，FK 约束启用）
- HTMX + Go templates（无 Node.js 构建）
- SSE（Server-Sent Events，实时推送，自动重连）

## 项目结构

```
main.go                              # 入口
config.toml                          # 应用配置
providers.json                       # 站点配置

internal/
  config/config.go                   # 配置加载
  clientprofile/                     # 上游客户端模式与协议标头
  provider/                          # 厂商识别、旗舰选择、跳过规则
  checker/                           # HTTP 客户端、Chat、指纹、能力探测、余额
  store/                             # SQLite 存储（含事务性级联删除）
  scheduler/                         # 定时巡检调度
  server/                            # HTTP 路由、SSE、页面渲染、CSRF 防护
  proxy/                             # 智能路由、Circuit Breaker、Stats、Failover

web/
  static/{htmx.min.js, style.css}    # 前端资源
  templates/                         # Go HTML 模板
```
