<div align="center">

<img src="./docs/logo.svg" alt="trae2api logo" width="110" height="110" />


# trae2api

**TRAE SOLO 逆向工程服务 · OpenAI 兼容 API · 可视化账号管理面板**

[![Go Version](https://img.shields.io/badge/Go-1.22+-00ADD8?style=flat-square&logo=go&logoColor=white)](https://golang.org/)
[![Docker Ready](https://img.shields.io/badge/Docker-Ready-2496ED?style=flat-square&logo=docker&logoColor=white)](https://www.docker.com/)
[![OpenAI Compatible](https://img.shields.io/badge/API-OpenAI%20Compatible-412991?style=flat-square&logo=openai&logoColor=white)](https://platform.openai.com/)
[![Web Admin](https://img.shields.io/badge/Web%20Admin-Built--in-10b981?style=flat-square)](http://localhost:7864/admin)
[![License](https://img.shields.io/badge/License-MIT-blue?style=flat-square)](LICENSE)

</div>

---

> **借鉴说明**：本项目基于上游 [`Sliverkiss/traework2api`](https://github.com/Sliverkiss/traework2api) 改进，新增 Work 通道、`work_client.go` 私有协议、Web 管理控制台、严格规则序调度（临期权益优先）与防惊群窗口等能力。

## 概述

`trae2api` 是一个将 TRAE SOLO 对话通道包装为标准 OpenAI 协议（`/v1/chat/completions` 与 `/v1/models`）的高性能反向代理服务。基于纯 Go 标准库构建，具备极低资源消耗与高并发处理能力。

本项目内置了轻量级 Web 控制台，支持多账号凭证管理、额度监控、自动化轮换保活以及开箱即用的一键网页登录闭环。

## 核心特性

- **OpenAI 协议兼容**：提供标准 `/v1/chat/completions`（支持流式 Streaming 与非流式）与 `/v1/models` 端点，无缝接入 NextChat、Chatbox、Claude Code、Cline 等客户端。
- **可视化 Web 管理控制台**：内置轻量 Web 界面（`GET /admin`），实时展示账号配额（剩余/已用/总量）、签到状态与健康度，支持多账号并发查询与自动刷新。
- **凭证全生命周期管理**：提供 Web 凭证导入、软启停开关、昵称修改、删除及一键 Web 登录闭环（无需手动抓包或提取 Token）。
- **多账号智能调度池**：按「最早到期权益包优先 → 剩余积分最少 → UID 升序」的规则序挑选，自动处理 1005、429、401、5xx 等异常状态，支持动态冷却与故障自动轮转。
- **自动化运维与保活**：每日定时自动签到，并在 Token 过期前 72 小时自动预刷新与原子落盘（窗口可配 schedule.refresh_skew），保障长周期稳定可用。
- **新模型支持**：同步支持 glm-5.3、glm-5.2 等新版模型调度，适配最新协议版本。
- **纯净轻量**：纯 Go 标准库开发，零第三方运行时依赖，静态编译产物小巧，内存占用极低。

## 快速开始

### Docker Compose 部署（推荐）

1. **准备目录与配置文件**

```bash
mkdir -p auths data
cp .env.example .env
```

编辑 `.env` 文件，配置自定义的管理鉴权密钥：

```env
TW2A_API_KEY=your_secure_api_key
```

2. **构建并启动服务**

```bash
docker compose up -d --build
```

3. **接口健康检查与模型验证**

```bash
# 健康检查
curl http://127.0.0.1:7864/healthz

# 查看可用模型列表
curl http://127.0.0.1:7864/v1/models

# 查看账号池状态
curl http://127.0.0.1:7864/status
```

### 本地直接运行

环境要求：Go 1.22+

```bash
# 设置访问密钥
export TW2A_API_KEY="your_secure_api_key"

# 编译并启动服务
go build -o trae2api ./cmd/server
./trae2api
```

## Web 管理面板

服务启动后，访问 `http://127.0.0.1:7864/admin` 即可进入可视化管理后台：

- **账号总览**：实时查看各账号的剩余积分、配额总量、已用积分、权益包数及签到状态。
- **Web 登录闭环**：在面板点击发起登录，浏览器完成验证后回调自动回传至服务并完成 Token 换取与热加载，无需手动复制凭证。
- **凭证管理**：支持粘贴 JSON 凭证或回调链接直接导入账号，支持随时启停软开关、修改备注昵称或删除失效账号。
- **安全脱敏**：前端展示严格脱敏（仅显示前缀与长度）；配置 `TW2A_API_KEY` 后，管理面板的读写接口（额度、流水、账号、登录状态等）均要求 Bearer 鉴权。

## API 调用示例

### 对话补全 (Chat Completions)

```bash
curl -X POST http://127.0.0.1:7864/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer ${TW2A_API_KEY}" \
  -d '{
    "model": "glm-5.2",
    "messages": [
      {
        "role": "user",
        "content": "请用简短的一句话介绍你自己。"
      }
    ],
    "stream": false
  }'
```

## 运维脚本

项目根目录下提供了便捷的 CLI 运维工具：

```bash
# 全账号批量签到与 Token 保活（等价于 go run ./cmd/checkin）
./signin.sh
./signin.sh /path/to/auths      # 指定 auths 目录，自动同探 data/state.json

# 账号积分与使用情况报表
./credit.sh

# 输出 JSON 格式报表
./credit.sh -json

# 查看指定 UID 账号
./credit.sh <UID>
```

> ⚠️ 早期 `signin.sh` 引用了仓库里并不存在的 `cmd/signin`，必然失败；
> 真正的签到器是 **`cmd/checkin`**（错峰排程 + 9074 自愈换代），脚本已于 2026-09-29 修正。

### 签到与 9074（重要）

签到失败若返回 **9074「当前参与用户太多」，这不是高峰拥堵，重试无效**。
详见 [`docs/RESEARCH.md`](docs/RESEARCH.md) 的「§9074 真因与对策」章节：被风控的是
请求里的 `X-Device-Id`；签到路径使用 UID 派生设备号并在命中 9074 时换代轮换。
管理后台 `/admin`（`GET /admin/api/credits`）展示的签到状态与该路径同源。

## 配置项参考

配置项可通过环境变量或 `config.json` 调整（个别项仅支持其一，见表后注）：

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `TW2A_API_KEY` | (必填) | 服务鉴权密钥，用于 API 调用与控制台读写操作；为空时仅允许回环监听 |
| `TW2A_LISTEN` | `127.0.0.1:7864` | 主服务监听地址及端口（暴露到局域网时必须配置 API Key） |
| `TW2A_AUTH_DIR` | `./auths` | 账号凭证存储目录 |
| `TW2A_STATE_FILE` | `./data/state.json` | 账号池状态持久化文件 |
| `TW2A_DEFAULT_MODEL` | `glm-5.2` | 默认回退请求模型 |
| `TW2A_CALLBACK_PORT` | `18080` | 本地 OAuth 回调端口（设为 0 可关闭） |
| `TW2A_CALLBACK_LISTEN` | `127.0.0.1:18080` | 回调服务监听地址（容器内需显式设为 `0.0.0.0:18080`） |
| `TW2A_TIMEOUT_SECONDS` | `120` | 上游请求超时时长（秒） |
| `TW2A_FUNCTION` | `solo_agent` | 上游 function 通道；填 `solo_work_lite` 可回滚旧免费通道（无 max 档，上下文上限 200K） |
| `TW2A_MAX_TIER_MODE` | `auto` | 裸名请求档位策略：`auto` = 目录确认含 `__max` 档即升级（1M 窗口）；`dev` = 全保持 dev 档。显式 `<model>__max`/`__dev` 点名不受影响（config.json 键 `upstream.max_tier_mode`） |
| `TW2A_REFRESH_SKEW` | `72h` | token 预刷新窗口：到期前多久开始自动续期（config.json 键 `schedule.refresh_skew`） |
| `TW2A_ERR_THRESHOLD` | `3` | 触发冷却前的连续错误次数 |
| `TW2A_ERR_COOLDOWN` | `10m` | 错误冷却时长（duration 字符串，如 `10m` / `600s`） |
| `TW2A_ONLY_EXPIRING` | `false` | 只用临期积分：选号时仅考虑最近 `TW2A_EXPIRING_WINDOW` 内过期的账号（config.json 键 `credit.only_expiring`） |
| `TW2A_EXPIRING_WINDOW` | `168h` | 临期窗口，默认 7 天（config.json 键 `credit.expiring_window`） |
| `TW2A_DAILY_LIMIT` | `0` | 每日积分消耗上限，`0` = 不限；按东八区自然日、跨重启持久化（config.json 键 `credit.daily_limit`） |

> 注：临期判定以最早到期的未用完权益包为准；开启临期过滤后，未探测到权益包或包已过期的账号不会被选中。每日额度达到上限时所有请求返回 503，直到次日零点自动重置。

> 注：`upstream.keepalive_seconds`（流式首帧前的 SSE 心跳间隔，未设/0 = 默认 15s，负数 = 关闭）仅支持 `config.json` 配置，无对应环境变量。

### 上游 function 通道（`upstream.function`）

实测（2026-10-26）不同 function 返回的模型能力差别很大：

| function | 可见配置数 | `glm-5.3` 能力 | 说明 |
|---|---|---|---|
| `solo_agent`（默认） | 69（41 可见） | **1M / 936K 输入 / 64K 输出** | 带 `__dev`/`__max` 双档；2026-10-30 起请求默认改写 `<model>__max` + `extra_info.v2_max_mode_enabled`（10-26 实测 200 配方，见下） |
| `solo_work_lite` | 48 | 200K / 168K 输入 / 32K 输出 | 免费引流通道，无 max 档 |
| `chat_v3` | 59 | dev 档仅 116K | IDE 对话通道 |

`/v1/models` 只列 `is_invisible_to_user=false` 的面向用户配置；invisible 的内部配置
（`*_auto` / `*_subagent` / `title_generation` 等）仍可直接请求（实测部分可用），不参与展示。

### max 档请求改写（2026-10-30，10-31 增加权益预门控）

10-26 实测唯一拿到 200 的配方是**三件套**：`function=solo_agent` + `model=<model>__max`
+ `extra_info.v2_max_mode_enabled=true`（930K 输入 HEAD/TAIL 双针召回）；只加开关不改名
被 dev 档 4022 拒。因此网关默认（`max_tier_mode=auto`）在目录确认该模型含 `__max` 档时
自动注入上述改写；`dev` 策略或目录无档时保持裸名 dev 档。显式点名 `<model>__max` 但目录
无档 → 400（静默降级会把超 200K 请求烧成上游 4022）。

**权益预门控（2026-10-31，借鉴 autumnsentiment/Trae2api-cn + wangqi233/trae2api）**：
`__max` 档按账号权益下发（同类项目实证：无 entitlement 账号打 max 请求直接报 4001），
目录刷新会同时记录每号的 `__max` 档集合：

- **选号过滤**：max 请求只在权益号里选/绑定（`PickAffinityForTier`），无权益号提前出局；
- **池级门控**：全部已探测号都无 `__max` 档时裸名升级整体降回 dev（升级了也必然全号 4022）；
  任一号未探测则放行（过滤是优化不是闸门，与能力过滤同一纪律）；
- **按号注入**：档位改写不再提前打在 body 上，选号后逐号注入 —— 池内一 max 一 dev 时
  各发各的档，Work 回退直接透传未改写基底（原 `StripMaxTierMode` 剥离环节已随之删除）；
- **运行时拉黑**：max 请求吃 4001/4022 → 拉黑该号的 `__max` 档（TTL 1h 自愈，dev 档
  照常可用，不冷却不禁用），max 候选耗尽后同轮降回 dev 重试，不消耗轮换预算；
- **可观测**：表格日志 mode 后缀 `*`（如 `sync*`）= 本次尝试走 max 档；用量流水
  `"max":true` 同义。

## 安全声明

- **本地存储与脱敏**：所有账号凭证仅保存于本地 `auths/` 目录，控制台及日志中所有 Token 均严格脱敏输出。
- **环境隔离**：凭证文件、状态数据及环境配置文件默认加入 `.gitignore`，防止误提交泄漏。

## 开源协议

本项目基于 [MIT License](LICENSE) 许可发布。
