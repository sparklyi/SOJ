<h1 align="center">
  <a href="https://github.com/sparklyi/SOJ"><picture><img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/sundial.svg" width="164" height="131" alt="SOJ"></picture></a><br>
  Sundial Online&nbsp;Judge
</h1>

<p align="center">SOJ 是一个自托管在线评测系统，支持出题、练习和编程比赛。</p>

<p align="center">
  <a href="https://github.com/sparklyi/SOJ/releases/latest"><img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/release.svg" alt="最新版本"></a>
  <a href="https://github.com/sparklyi/SOJ/actions/workflows/ci.yml"><img src="https://github.com/sparklyi/SOJ/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/license.svg" alt="MIT"></a>
</p>

<p align="center">
  <a href="http://43.172.84.99/zh-CN">在线体验</a> ·
  <a href="#快速开始">快速开始</a> ·
  <a href="#文档">文档</a> ·
  <a href="https://github.com/sparklyi/SOJ/issues">反馈</a> ·
  <a href="README.md">EN</a>
</p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/workspace-zh-CN-dark.webp">
  <img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/workspace-zh-CN-light.webp" alt="在 SOJ 中用 C++17 解答「最大子段和」，查看题目、代码和通过的评测结果">
</picture>

## 架构

本仓库包含 SOJ 的 Go 后端。API 保存提交后立即返回，评测服务在沙箱中异步运行代码。

![SOJ 架构](docs/architecture.zh-CN.svg)

| 程序 | 职责 |
| --- | --- |
| `soj-api` | 提供账号、题目、提交和比赛接口。 |
| `soj-worker` | 派发判题、保存结果、处理重试并发布榜单。 |
| `soj-judge-agent` | 消费评测请求，按语言限制并发，跑 `judgecore`，投递结果。 |
| `soj-migrate` | 运行 PostgreSQL 迁移。 |

## 数据流

1. `POST /submissions` 将源码和首次待判记录放在同一事务写入，返回 `202`。
2. worker 领取到期的判题记录，将源码和固定的测试包引用发到专用 Redis 队列。
3. judge agent 校验测试包，编译并执行代码，再投递结果。
4. worker 在同一事务中写入判定、测试点资源消耗和场内成绩。重复消息不会覆盖已完成的判定。

[PostgreSQL 存储 19 张业务表](docs/schema-review.zh-CN.md)。新安装需要[空数据库](docs/schema-cutover.md)。MinIO 保存测试包，Redis 传递判题消息并临时存储自测。登录签发 JWT，到期后重新登录，退出时由客户端清除令牌。只有 judge agent 可以持有 Docker socket。

SOJ 自带 **7 种语言**：C、C++17、Go、Java、Node.js、Python 3、Rust。一门语言就是一个带
`language.yaml` 的目录，加语言只要加目录再重启 API。沙箱可以换：`fake`、`process`、`docker`
（gVisor/`runsc`），所以没有沙箱运行时也能把整个流程跑通。

## 快速开始

使用 Docker（Compose v2）启动本地服务。

```bash
make up
```

可选运行 `make smoke` 做端到端验证。它会创建开发测试数据，并覆盖注册、出题、上传测试点、发布、提交、
评测、重测、办比赛和查看记分板。

需要主动重置时，参阅[本地重置](docs/v2-deploy.md#local-reset)。重置会删除本地 PostgreSQL、Redis 和 MinIO 数据。

| 服务 | 地址 |
| --- | --- |
| API | `http://localhost:8080` |
| Worker 健康检查 / 指标 | `http://localhost:8081` |
| Judge-agent 健康检查 / 指标 | `http://localhost:8082` |
| MinIO 控制台 | `http://localhost:9001` |
| Prometheus | `http://localhost:9090` |

直接运行进程需要安装 [Go 1.26.0](https://go.dev/) 或更新版本，最低版本由 `go.mod` 指定。

```bash
go run ./cmd/soj-migrate up
go run ./cmd/soj-api
go run ./cmd/soj-worker
go run ./cmd/soj-judge-agent
```

单独启动 Next.js 前端。

```bash
git clone https://github.com/sparklyi/SOJ-web.git && cd SOJ-web
npm ci && cp .env.example .env.local && npm run dev   # http://localhost:3000
```

## 文档

| 文档 | 内容 |
| --- | --- |
| [docs/v2-architecture.md](docs/v2-architecture.md) | 模块划分、部署和可观测性 |
| [docs/v2-api-guide.md](docs/v2-api-guide.md) | API 约定和响应封装 |
| [docs/v2-worker.md](docs/v2-worker.md) | 分发、重试、死信和对账 |
| [docs/v2-deploy.md](docs/v2-deploy.md) | 配置和生产部署 |
| [docs/judge-runtime-readiness.md](docs/judge-runtime-readiness.md) | 沙箱就绪检查和恢复 |
| [docs/observability-trial-loop.md](docs/observability-trial-loop.md) | 看板、告警和 trace 排查 |

## 参与开发

欢迎[反馈问题](https://github.com/sparklyi/SOJ/issues)或提交 Pull Request。初次参与可以从带有 `good first issue` 标签的问题入手。

先 fork 仓库，再 clone 你自己的 fork：

```bash
git clone https://github.com/<your-username>/SOJ.git
cd SOJ
git remote add upstream https://github.com/sparklyi/SOJ.git
git checkout -b fix/short-description
```

推之前跑一遍检查：

```bash
make test            # 集成测试使用 SOJ_TEST_DATABASE_DSN 和 SOJ_TEST_REDIS_ADDR
make vet
make lint            # 需要 golangci-lint v2
make compose-config
```

对 `main` 提 pull request。提交尽量聚焦，遵循 Conventional Commits。CI 会跑同样的检查，
外加一次 Docker smoke 测试；纯文档改动会跳过 CI。

## 许可证

以 [MIT 许可证](LICENSE) 发布。

联系：微信 `sparkyi1026` · 邮箱 `sparkyi@foxmail.com`
