# Sundial Online Judge

[![Go](https://img.shields.io/badge/Go-1.26.0-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![CI](https://github.com/sparklyi/SOJ/actions/workflows/ci.yml/badge.svg)](https://github.com/sparklyi/SOJ/actions/workflows/ci.yml)

English | [简体中文](README.zh-CN.md)

**Live demo: <http://43.172.84.99/>**

SOJ (Sundial Online Judge) is a self-hosted online judge for problem authoring, contests, and
automatic judging.

When you submit, the API returns right away. A background process compiles and runs the code in an
isolated sandbox and writes the verdict back to the database, so slow or crashed judging never
blocks the request or loses the submission.

This repository is the Go backend. The Next.js frontend lives in
[SOJ-web](https://github.com/sparklyi/SOJ-web).

## Architecture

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

To run the processes directly, install Go 1.26.0 or later, as specified in `go.mod`.

```bash
go run ./cmd/soj-migrate up
go run ./cmd/soj-api
go run ./cmd/soj-worker
go run ./cmd/soj-judge-agent
```

The frontend is a separate repository:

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

Bug reports and pull requests are welcome. Issues labelled `good first issue` are a good place to
start; the frontend lives in [SOJ-web](https://github.com/sparklyi/SOJ-web).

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
