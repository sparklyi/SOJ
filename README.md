<h1 align="center">
  <a href="https://github.com/sparklyi/SOJ"><picture><img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/sundial.svg" width="164" height="131" alt="SOJ"></picture></a><br>
  Sundial Online&nbsp;Judge
</h1>

<p align="center">SOJ is a self-hosted online judge for practice and programming contests.</p>

<p align="center">
  <a href="https://github.com/sparklyi/SOJ/releases/latest"><img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/release.svg" alt="Latest release"></a>
  <a href="https://github.com/sparklyi/SOJ/actions/workflows/ci.yml"><img src="https://github.com/sparklyi/SOJ/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/license.svg" alt="MIT"></a>
</p>

<p align="center">
  <a href="http://43.172.84.99/en">Demo</a> ·
  <a href="#getting-started">Setup</a> ·
  <a href="#documentation">Docs</a> ·
  <a href="https://github.com/sparklyi/SOJ/issues">Issues</a> ·
  <a href="README.zh-CN.md">中文</a>
</p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/workspace-dark.webp">
  <img src="https://raw.githubusercontent.com/sparklyi/SOJ/main/docs/images/workspace-light.webp" alt="Maximum Subarray in SOJ, with the problem statement, C++17 solution, and accepted verdict">
</picture>

## Architecture

This repository contains the Go backend. The API saves each submission and returns immediately.
A separate judge agent compiles and runs the code in a sandbox.

![SOJ backend architecture](docs/architecture.svg)

| Process | Responsibility |
| --- | --- |
| `soj-api` | Gin API for accounts, problems, submissions and contests. |
| `soj-worker` | Dispatches judge attempts, consumes results, reconciles retries and publishes standings. |
| `soj-judge-agent` | Consumes judge requests, limits concurrency per language, runs `judgecore`, and publishes results. |
| `soj-migrate` | Runs PostgreSQL migrations. |

## Data flow

1. `POST /submissions` commits the source and a queued judge attempt together, then returns `202`.
2. The worker claims the attempt and sends the source and test archive reference on a private Redis stream.
3. The agent verifies the archive, compiles and runs the submission, and publishes the result.
4. The worker stores the verdict, test case measurements and any contest score change in one transaction. A stale acknowledgement cannot overwrite a completed attempt.

[PostgreSQL stores 19 business tables](docs/schema-review.zh-CN.md). Start with an [empty database](docs/schema-cutover.md). MinIO holds test archives. Redis holds temporary self-runs and carries judge messages. Clients receive an access JWT and sign in again on expiration. Logging out clears the client token.

Only `soj-judge-agent` can hold the Docker socket, and the containers that run user code get
neither the socket nor any credentials.

SOJ ships **7 languages**: C, C++17, Go, Java, Node.js, Python 3, and Rust. A language is a
directory with a `language.yaml`, so adding one means adding a directory and restarting the API.
The sandbox is swappable — `fake`, `process`, or `docker` (gVisor/`runsc`) — so the whole pipeline
runs without a sandbox runtime.

## Getting started

Start the local stack with Docker and Compose v2.

```bash
make up
```

For optional end-to-end verification, run `make smoke`. It creates development fixtures and
exercises registration, problem authoring, testcase upload, publishing, submission, judging,
rejudging, contest creation, and scoreboard reads.

For an intentional reset, follow [Local Reset](docs/v2-deploy.md#local-reset).
Resetting deletes local PostgreSQL, Redis, and MinIO data.

| Service | URL |
| --- | --- |
| API | `http://localhost:8080` |
| Worker health / metrics | `http://localhost:8081` |
| Judge-agent health / metrics | `http://localhost:8082` |
| MinIO console | `http://localhost:9001` |
| Prometheus | `http://localhost:9090` |

To run the processes directly, install [Go 1.26.0](https://go.dev/) or later, as specified in `go.mod`.

```bash
go run ./cmd/soj-migrate up
go run ./cmd/soj-api
go run ./cmd/soj-worker
go run ./cmd/soj-judge-agent
```

Start the Next.js frontend from its own repository.

```bash
git clone https://github.com/sparklyi/SOJ-web.git && cd SOJ-web
npm ci && cp .env.example .env.local && npm run dev   # http://localhost:3000
```

## Documentation

| Document | Contents |
| --- | --- |
| [docs/v2-architecture.md](docs/v2-architecture.md) | Modules, deployment, and observability |
| [docs/v2-api-guide.md](docs/v2-api-guide.md) | API conventions and the response envelope |
| [docs/v2-worker.md](docs/v2-worker.md) | Dispatch, retries, dead letters, and reconciliation |
| [docs/v2-deploy.md](docs/v2-deploy.md) | Configuration and production deployment |
| [docs/judge-runtime-readiness.md](docs/judge-runtime-readiness.md) | Sandbox readiness checks and recovery |
| [docs/observability-trial-loop.md](docs/observability-trial-loop.md) | Dashboards, alerts, and trace diagnosis |

## Contributing

[Bug reports](https://github.com/sparklyi/SOJ/issues) and pull requests are welcome.
New contributors can start with issues labeled `good first issue`.

Fork the repository and clone your fork:

```bash
git clone https://github.com/<your-username>/SOJ.git
cd SOJ
git remote add upstream https://github.com/sparklyi/SOJ.git
git checkout -b fix/short-description
```

Run the checks before pushing:

```bash
make test            # integration tests use SOJ_TEST_DATABASE_DSN and SOJ_TEST_REDIS_ADDR
make vet
make lint            # golangci-lint v2
make compose-config
```

Open a pull request against `main`. Keep commits focused and follow Conventional Commits. CI runs
these checks plus a Docker smoke test; doc-only changes skip CI.

## License

Released under the [MIT License](LICENSE).

Contact: WeChat `sparkyi1026` · Email `sparkyi@foxmail.com`
