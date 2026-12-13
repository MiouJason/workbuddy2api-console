# WB2API Console (Pure Go Edition)

纯 Go 后端 + Vue 3 SPA 控制台构建的高性能 WorkBuddy 多账号 API 网关，支持高并发无 GIL 转发、每账号隔离连接池与 uTLS Chrome TLS 指纹、原生 HTTP/SOCKS5 代理槽、实时 RPM/TPM 监控、自动额度刷新、视觉图片兼容转码与多协议适配。

## 核心特性

- **多协议兼容**：
  - OpenAI Chat Completions (`/v1/chat/completions`)、Responses (`/v1/responses`)、Models (`/v1/models`)
  - Anthropic Messages (`/v1/messages` 与 `/anthropic/v1/messages`)
  - 生图与异步生视频媒体接口 (`/v1/media/*`)
- **高可用多账号池与防风控**：
  - 无锁账号池与会话亲和、默认单号并发容量与全局/单号保留积分控制（`reserve_credits` / `reserveCreditsOverride`）
  - uTLS Chrome 指纹 + 桌面客户端身份模拟、403 单号独立冷却（不连坐）、无状态 500 自动轮换与 60s 去重刷新
  - 池满/冷却语义化 `429` (`pool_busy` + `Retry-After`)、按模型 `reasoning_effort` 规则覆盖、流式末尾 `usage` 帧兼容
  - 签到防风控错峰（随机顺序、账号间随机延时、整点随机抖动）与 401/12153 诊断落盘
  - `settings.json` UTF-8 BOM 兼容与损坏保护（自动 `.corrupt-*` 备份、拒绝回退默认密码、`.bak` 滚动备份）
- **实时监控与视觉转码**：
  - 60 秒滑窗实时 `RPM` / `TPM` / 并发监控与今日/累计人民币（`¥`）费用统计卡片
  - 额度自动刷新：对话完成后 3s 结算 + 60s 单号防抖自动同步 + 后台可配置分钟级错峰巡检 + 前端无感刷新
  - 视觉图片自动转码（`auto` / `png` / `jpeg` / `off`）：支持将 `BMP / TIFF / SVG / AVIF / HEIC / JP2 / ICO / TGA` 转为上游支持的 PNG/JPEG（内置纯 Go BMP 快速通道 + 容器内 ImageMagick 全套编解码器）

## 目录结构

- `cmd/wb-gateway/`：Go 网关入口、路由、并发槽、流式转发、实时指标与异步批量任务
- `internal/`：核心业务模块
  - `config` / `identity` / `account` / `upstream`：配置热加载、出站身份指纹、账号池调度与 uTLS/代理连接池
  - `protocol`：WAF/11-128 清洗、思考参数与工具修复、SSE 转发、Responses/Anthropic 桥接、视觉图片转码
  - `analytics` / `pricing` / `usage`：增量用量统计、定价同步与异步 `usage.jsonl` 写入
  - `billing` / `tasks` / `scheduler`：OAuth 登录、积分自动刷新、签到/成长任务/猫猫旅行与定时调度
  - `media` / `proxyintel` / `panel` / `admin` / `catalog` / `logbus`：媒体路由、代理槽探活、PBKDF2 面板认证与管理接口
- `web/`：Vue 3 + TypeScript + Tailwind CSS 控制台前端源码与预构建产物（`web/dist`）
- `accounts/`、`usage/`：运行时数据挂载目录（仅保留 `README.txt`，凭证与日志已被 `.gitignore` 排除）

## 快速部署

```bash
# 1. 复制环境变量模板并修改为你的 API Key
cp .env.example .env

# 2. Docker Compose 一键构建并启动（默认监听 7863 端口）
docker compose up -d --build
```

### 本地开发与测试

```bash
# Go 后端检查与竞态测试
go vet ./...
go test -race ./...

# 编译静态二进制
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o wb-gateway ./cmd/wb-gateway

# 前端开发构建（可选，仓库已附带最新 web/dist）
cd web && npm install && npm run build
```
