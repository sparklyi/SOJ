# SOJ 数据库设计

**PostgreSQL 16，19 张业务表，142 列。** [空库建表 SQL](../internal/migrations/000001_initial.up.sql)包含表、约束、索引和权限初始数据。[逐字段清单](schema-fields.zh-CN.md)给出目标字段、可空性及原主分支 295 个字段的设计取舍。

[初始化说明](schema-cutover.md)适用于全新数据库。迁移程序另有一张跟踪执行记录的 `schema_migrations`，不计入业务表。迁移不会转换或删除旧库。

## 核心取舍

- 业务规则由代码统一校验。数据库保留字段类型、非空、主外键、唯一性和索引，不使用 `CHECK`。状态用 `smallint`，代码负责枚举判断、合法状态转换、字段组合与时间先后校验。
- 只用 JWT。无刷新表、会话表、设备管理、令牌黑名单或服务端续期。
- 采用单文件文本源码、单一判题引擎和 ACM 计分。正式源码随提交入库，自测只在 Redis 短暂保留，测试包放对象存储。
- 当前题面直接放在题目上。自动校验即查即返，人工审核保留意见。换测试包创建新记录，不手工维护版本号。
- 每次逻辑判题独立记录。入队就有判题 ID，传输重试沿用该行，主动重判另开一行。没有单独任务表、重判明细表和提交反向指针。
- 每场只固化一份冻结榜。终榜使用完全结算的当前分数，比赛重判期间暂时显示“结算中”。

[查看命名约定与改名对照](#命名约定与改名对照)

## 业务表

### 账号、权限与审计（5 张）

| 表 | 列数 | 一行负责什么 |
| --- | ---: | --- |
| [`users`](../internal/migrations/000001_initial.up.sql#L5) | 9 | 登录邮箱、密码摘要、显示名、简介、启停状态和独立的软删除时间。 |
| [`roles`](../internal/migrations/000001_initial.up.sql#L18) | 5 | 角色 ID、唯一角色码、显示名、作用范围和内置标记。角色可以尚未分配给任何人。 |
| [`role_permissions`](../internal/migrations/000001_initial.up.sql#L26) | 2 | 每行将一个角色关联到一个权限点。 |
| [`role_assignments`](../internal/migrations/000001_initial.up.sql#L129) | 6 | 每行是一份有效授权。无比赛 ID 为全局授权，有比赛 ID 只在该场有效。 |
| [`audit_events`](../internal/migrations/000001_initial.up.sql#L33) | 8 | 管理员对账号、授权和其他资源的操作。对象用类型和稳定标识定位。 |

### 题库与审核（5 张）

| 表 | 列数 | 一行负责什么 |
| --- | ---: | --- |
| [`problems`](../internal/migrations/000001_initial.up.sql#L47) | 14 | 题目、Markdown 正文、样例、可见性、审核状态与默认限额。 |
| [`test_case_sets`](../internal/migrations/000001_initial.up.sql#L70) | 9 | 一份不可覆盖的测试包。只存对象键、摘要和必要元数据。 |
| [`tags`](../internal/migrations/000001_initial.up.sql#L84) | 2 | 标签目录。保留中文和标点，名称忽略大小写防重。 |
| [`problem_tags`](../internal/migrations/000001_initial.up.sql#L90) | 2 | 一题多标签、一个标签多题。两列联合主键。 |
| [`problem_review_events`](../internal/migrations/000001_initial.up.sql#L97) | 7 | 送审、退改和批准，保留操作者、原因和发生时间。 |

### 提交与判题（5 张）

| 表 | 列数 | 一行负责什么 |
| --- | ---: | --- |
| [`languages`](../internal/migrations/000001_initial.up.sql#L179) | 6 | 编程语言、运行环境标识、启停和资源限额。 |
| [`submissions`](../internal/migrations/000001_initial.up.sql#L189) | 7 | 一次正式提交，保存提交人、题目、可选比赛、语言及单文件源码。 |
| [`judge_attempts`](../internal/migrations/000001_initial.up.sql#L221) | 19 | 一次正式初判或重判，从入队到结束，固定采用的测试包和用例限制。 |
| [`test_case_results`](../internal/migrations/000001_initial.up.sql#L254) | 5 | 一次判题中实际执行的一个测试点。记录结论、耗时和可用的内存数据。 |
| [`rejudge_batches`](../internal/migrations/000001_initial.up.sql#L207) | 9 | 一次批量重判的范围、发起信息和取消信息。判题记录直接引用批次。 |

### 比赛与榜单（4 张）

| 表 | 列数 | 一行负责什么 |
| --- | ---: | --- |
| [`contests`](../internal/migrations/000001_initial.up.sql#L109) | 15 | 比赛资料、发布状态、赛程、冻结榜发布、最终结算和软删除。 |
| [`contest_problems`](../internal/migrations/000001_initial.up.sql#L142) | 4 | 将题目加入比赛，保存场内题号和展示顺序。 |
| [`contest_participants`](../internal/migrations/000001_initial.up.sql#L152) | 6 | 一场比赛中的一位参赛者，保存场内昵称、报名时间、当前解题数和罚时。 |
| [`contest_frozen_standings`](../internal/migrations/000001_initial.up.sql#L165) | 7 | 每场每人一条封榜成绩，记录名次、展示顺序、解题数、罚时和各题表现。 |

## 关系和写入规则

### 登录与角色

**用户表。** 登录邮箱 `varchar(254)`，密码摘要 `varchar(255)`，用户名 `varchar(64)`，可选简介 `varchar(500)`。用户名沿用[注册接口长度](../api/openapi.yaml)且允许重名。邮箱长度参考 [Django EmailField](https://github.com/django/django/blob/main/django/db/models/fields/__init__.py)，在代码中去除首尾空格并校验格式和长度。数据库按 `lower(email)` 全表唯一，软删除后仍占用该邮箱。长度上限用于说明数据边界，参见 [PostgreSQL 字符类型](https://www.postgresql.org/docs/16/datatype-character.html)。

**启停与软删除。** `status` 用 `smallint`，1 表示正常，0 表示停用。应用仅允许这两个值。`deleted_at` 有值即已删除，软删除和恢复仅设置或清空此时间，保留原启停状态。每次写入变更同步维护 `updated_at`。登录及每次请求的账号检查都要求 `status = 1 AND deleted_at IS NULL`，未知状态默认拒绝。
注册和登录返回 `user`、`access_token` 和 `expires_in`。JWT 只需用户 ID、签发和过期时间，服务端固定允许的签名算法并要求过期时间。过期重新登录，退出由客户端清除凭据。已复制的 JWT 到期前仍可使用。登录有效期由配置决定，比赛中应允许用户保留编辑内容再登录。

认证后按用户 ID 查询当前账号状态及授权。账号停用或角色变化在下一次请求生效。普通业务代码只判断权限和资源归属，角色名、角色关系及管理员权限均以数据库为准。

- 初始数据包含 9 个角色和 19 个权限点的分配。`admin` 和 `root` 均显式授予全部 16 项全局权限，`contest.manage_all` 覆盖全部场次的读、管理与裁判操作。三项单场权限只在指定比赛生效。新增权限默认不授予任何角色。
- 角色使用自增 `bigint` 主键 `id`。角色编码和显示名均使用 `varchar(64)`。编码单独唯一，应用统一使用小写字母、数字和下划线，以字母开头。显示名可以修改。`scope` 使用 `smallint`，1 为全局，2 为单场比赛，无默认值，由代码校验。内置角色禁止删除，已分配的自定义角色须先解除授权才能删除。
- `role_permissions` 以 `(role_id, permission_code)` 为主键。`role_id` 引用 `roles.id`，删除自定义角色时级联清理权限映射。`permission_code` 使用 `varchar(64)`，对应应用支持的[权限目录](../internal/authz/permissions.go)。角色的权限组合保存在数据库，变更操作记入审计。
- 全局与单场授权共用一表。`role_id` 直接关联 `roles.id`。授权时应用在同一事务中锁定角色并检查 `roles.scope`，全局授权必须不带比赛 ID，单场授权必须指定比赛。存在有效授权时禁止修改角色范围。`NULLS NOT DISTINCT` 防止同一用户重复取得相同的全局授权。
- 写入端对照可执行的权限目录检查权限码、作用域及可委派性。内置角色标记不等于超级权限。保留最后一个可用的应急管理员，授权变更和审计同一事务完成。脚本不会创建任何默认账号或密码。

### 管理审计

每次管理操作与一条审计事件同事务写入，业务回滚时事件一起回滚。事件只追加。`actor_user_id` 只在系统自动操作时为空，用户软删除后仍可追溯。`action` 为稳定操作码，例如 `role.permissions.updated`。`object_type` 由代码定义，1 用户、2 角色、3 题目、4 比赛、5 语言。`object_id` 统一使用相应对象的数字主键，应用校验动作与目标匹配。目标删除后保留事件，不做跨表外键。

`reason` 记录说明。`metadata` 仅记录操作特有的差异，例如新增和移除的权限点。按操作码限定允许写入的键，禁止记录密码、令牌或整份请求。索引支持全局时间倒序及按指定对象回看。

### 题面、标签与测试包

题目以 `id` 定位，标题和来源各限 255 字符。`content` 用 Markdown 统一保存题意、输入说明、输出说明和提示。`samples` 单独保存为有序的 JSONB 数组，默认 `[]`。题目列表只选摘要列。`difficulty` 由代码限定为 1 简单、2 中等、3 困难，默认为 2。默认时限 1,000 毫秒，内存 262,144 KB，沿用[现有出题默认值](../internal/problem/problem_authoring.go)。

初始为私有草稿。`status` 表示审核进度，`visibility` 表示可见范围，`deleted_at` 单独记录软删除。公开题库要求 `status = 3 AND visibility = 1 AND deleted_at IS NULL`。草稿允许空正文，应用在送审和发布前校验正文非空、样例结构、正数限额和当前测试包。软删除不改变审核状态，恢复时清空删除时间。已删除题目不允许审核、交题或加入比赛。

标签在题库中共享。应用去除首尾空白后校验名称长度为 1–64 个字符。保留原始大小写、中文和标点，用 [PostgreSQL 表达式唯一索引](https://www.postgresql.org/docs/16/indexes-expressional.html)对 `lower(name)` 去重。遇到同名标签复用原 ID，给题目打标签时不能改写全局名称。

参考 [django-taggit 的标签和关联模型](https://github.com/jazzband/django-taggit/blob/master/taggit/models.py)，题目通过关联表复用标签。SOJ 直接按标签 ID 筛选，省去 `slug`。标签响应同时返回 ID 和名称，列表用 `tag_id` 筛选。`C++` 与 `C#` 可以共存。

`problem_tags` 用 `(problem_id, tag_id)` 作联合主键，保证每道题只能关联同一标签一次。反向索引 `(tag_id, problem_id)` 支持按标签查题。移除某题的标签只删除对应关联。题目软删除时保留关联，公开查询仍按题目可见性、审核状态和删除时间筛选。物理删除题目时级联清理该题的关联，仍被引用的标签禁止直接删除。参见 [PostgreSQL 多对多关系与删除规则](https://www.postgresql.org/docs/16/ddl-constraints.html#DDL-CONSTRAINTS-FK)。

正式测试包保存在对象存储中，`storage_key` 存[服务生成的对象键](../internal/problem/service.go)。`checksum_sha256` 使用 64 位小写十六进制字符串，`size_bytes` 记录 ZIP 的字节数，`case_count` 按[配对后的测试点](../internal/problem/testcase_archive.go)计数。上传时由应用校验包内容和元数据，已存包禁止覆盖。切换当前包时锁题，在同一事务先取消旧包的当前标记，再将新包设为当前包。部分唯一索引保证最多一个当前包，送审和批准时还需校验确实有一个。批准时事务外回读对象并核验摘要和用例数，事务内锁题、复核送审事件及包 ID 未变，再更新状态并记录审核意见。审核期间修改内容必须重新送审。

### 人工审核记录

题目当前状态以 `problems.status` 为准。`problem_review_events` 支持[作者和审核员查看处理记录](../internal/problem/rbac_policy.go)，每次送审、退改或批准追加一行。申请人或审核人统一记为 `actor_user_id`。通用管理审计无需再复制审核意见。审核记录只保存动作和意见，无法还原当时的题面。

沿用[现有送审和处理规则](../internal/problem/review.go)。`action` 为 1 送审、2 退改、3 批准，分别进入审核中、退改、已发布。应用根据动作推导目标状态。`from_status` 取锁定后、更新前的题目状态，保留从草稿送审和退改后重新送审的区别。退改理由由应用校验，去掉首尾空白后必须有内容，审核意见最多 1,000 个字符。

参照 [Gitea 的审核记录](https://github.com/go-gitea/gitea/blob/main/models/issues/review.go#L116)保留动作、操作者、意见和时间。应用在[同一事务](https://www.postgresql.org/docs/16/tutorial-transactions.html)内锁定题目、复核来源状态和送审记录、更新题目并写入事件。按[单题审核记录查询](../internal/postgres/queries/problem_reviews.sql)建立索引 `(problem_id, created_at DESC, id DESC)`。

### 编程语言

`submissions.language_id` 引用 `languages.id`。自测启动时读取语言配置。`slug` 直接取[语言配置目录名](../internal/language/language.go)，例如 `cpp17` 和 `python3`。它是执行端查找配置的唯一标识，展示名可以修改。参考 [DOMjudge 的语言标识设计](https://github.com/DOMjudge/domjudge/blob/main/webapp/src/Entity/Language.php#L23)，内部 ID 与外部标识各有用途。当前只使用一个判题引擎。目录移除时停用该行，保留已有引用。编译命令、运行命令和镜像由部署配置维护。

沿用[目录同步规则](../internal/submission/repository.go)。`time_limit_ms` 和 `memory_limit_kb` 均为必填整数，数据库不设默认值。首次导入读取语言配置，缺省值由[配置加载器](../internal/language/language.go)提供。后续同一 `slug` 的[冲突更新](https://www.postgresql.org/docs/16/sql-insert.html)只同步变化的名称，保留管理员维护的启停和限额。应用校验标识格式、非空名称和正数限额。语言接口与调度不依赖创建和修改时间，启停操作已有管理审计。

[自测](../internal/submission/run_service.go)使用语言限额。[正式判题](../internal/judgecore/core.go)优先使用本次判题的测试点限额，语言值作为后备。[编译超时](../internal/judgecore/sandbox/docker.go)由沙箱单独控制。

### 正式提交

`submissions` 每行记录一次交题，首次判题和重判共享同一份源码。普通练习的 `contest_id` 为空，比赛提交用 `(contest_id, problem_id)` 引用本场题单，参赛资格和提交时间由[比赛准入逻辑](../internal/submission/submission_creator.go)校验。相同用户可以多次提交同一道题。应用只在实际交题时写入 `submitted_at`，重判沿用原提交时间。

以现有[一次提交一个源码字符串](../api/openapi.yaml)的产品输入为界。API 限制请求大小，源码和提交一并落库，避免源码对象上传与数据库写入之间的孤立文件。worker 只在派发时读取源码，通过受控判题通道交付执行端，不向执行端开放业务库。日志和死信只记定位所需的标识和错误，不复制源码。取源码接口单独鉴权，普通列表和榜单不读取源码。测试包继续通过对象键读取并验证摘要。

### 临时自测

沿用[自测接口](../api/openapi.yaml)和[独立的 Redis 自测队列](../internal/app/judge_streams.go)。复用 Redis 供多个 API 实例与执行端共享状态。自测不写 PostgreSQL 或对象存储，不生成正式提交、判题和成绩记录。没有自测历史列表。保留用户权限校验和输入输出大小限制。

- **受理。** 用[原子操作](https://redis.io/docs/latest/develop/programmability/eval-intro/)检查用户并发上限、登记自测和入队。临时键保存所属用户、语言、可选题目、源码、输入和状态。执行期限覆盖排队与运行，并发名额也有截止时间。队列只传自测 ID，避免源码和输入滞留在消息或死信中。
- **完成。** 只允许未过期、未完成的自测写回一次。移除源码与输入，释放并发名额，保留归属信息、状态和输出供轮询。从完成时起设置[结果有效期](https://redis.io/docs/latest/commands/expire/)，轮询不续期。参考 [RQ 对任务和结果有效期的处理](https://github.com/rq/rq/blob/master/rq/job.py#L1500)，具体时长按配置确定。
- **过期。** 自测键过期或被淘汰后，查询返回 404，前端提示重新运行。过期任务不再执行，迟到的结果不得重建记录。消费者[确认消息](https://redis.io/docs/latest/commands/xack/)与临时数据过期分开处理。Redis 不可用时自测暂不可用，不转写业务库。

### 正式判题

```mermaid
flowchart LR
    P[problems] --> S[submissions]
    P --> T[test_case_sets]
    S --> A[judge_attempts]
    T --> A
    B[rejudge_batches] --> A
    A --> C[test_case_results]
```

1. **提交。** 同一事务锁题，校验题目和比赛准入，插入提交和首次待判记录。记录实际包 ID、用例时限、内存上限。`judge_attempts.problem_id` 同时参与两个复合外键，保证提交和测试包属于同一题。比赛提交另有场次与题目复合外键。
2. **派发。** 工作进程按 `COALESCE(retry_at, created_at), id` 领取 `status = 0` 且已到期的行，使用 [FOR UPDATE SKIP LOCKED](https://www.postgresql.org/docs/16/sql-select.html#SQL-FOR-UPDATE-SHARE) 避免抢到同一行。领取后改为派发中（1），清空 `retry_at` 并提交事务。[成功投递](../internal/submission/worker.go)后标记已派发（2），首次确认才填 `dispatched_at`。目前异步流程没有可靠的沙箱启动回执。投递超时或失败时沿用原判题 ID，增加 `retry_count` 并设置 `retry_at`。每次派发回写检查状态和重试次数，避免迟到回执覆盖新进度。
3. **结算。** 锁判题行，只对非终态处理一次。写测试点、更新判定和更新场内成绩必须同一事务提交。应用保证仅完成（3）时 `verdict` 非空，答案错误、编译错误也是有效结论。系统失败（4）、取消（5）均无判题结论。终态写入 `finished_at`，所有状态变动更新 `updated_at`。已结束的判题不会被迟到的派发回执或重复结果改写。
4. **重判。** 选择练习题时只选该题的非比赛提交，选择比赛时只选该场的提交且必须已结束。按提交 ID 有序锁定，按目标范围用 `INSERT … SELECT` 创建批次成员。每份提交最多一条活跃判题。`UNIQUE NULLS NOT DISTINCT (rejudge_batch_id, submission_id)` 同时限制每份提交最多一条初判、每个批次最多重判一次。只取消尚未派发且从未成功投递的成员，其余继续结算。批次进度按成员聚合，保留取消人、原因和时间。

### 重判批次

`rejudge_batches` 与 `judge_attempts.rejudge_batch_id` 对应。参考 [DOMjudge 的批量重判](https://github.com/DOMjudge/domjudge/blob/main/webapp/src/Entity/Rejudging.php)和[判题关联](https://github.com/DOMjudge/domjudge/blob/main/webapp/src/Entity/Judging.php#L143)，一批只记录一次发起动作，逐份提交的状态由判题记录表示。沿用[现有范围筛选](../internal/postgres/queries/submissions.sql)，应用保证 `problem_id`、`contest_id` 恰好一个有值。没有可重判提交时不建空批次。

`requested_at` 是系统受理重判的时间，`canceled_at` 表示取消操作生效的时间。取消时写入 `canceled_by_user_id`、`cancel_reason`、`canceled_at`，并在同一事务取消仍在排队且确认未投递的判题。已派发的判题继续结算。投递回执丢失时停止重试，允许已执行的结果在超时前写回。取消信息由应用校验，三项同时为空或同时有值。重复取消不覆盖首次操作。所有成员都结束后才取最大 `finished_at` 作为批次结束时间。进度按批次聚合，完成数包括答案错误等有效结论，失败数只统计系统失败。无需批次明细表和多份计数。

发起及取消原因用 `varchar(500)`，去除首尾空白后须有 1 至 500 个字符。应用按 Unicode 码点校验，避免中文原因被提前拒绝。

### 有效成绩

**执行进度与生效成绩分开查。** 最新一次执行可以正在排队、已经取消或失败。这些状态均不覆盖此前的有效成绩。下列查询的 `$1` 是提交 ID，`$2` 是读取截止时刻。实时取当前时刻，封榜取 `freeze_at`，并在外层限定 `submitted_at < freeze_at`。

```sql
SELECT id, verdict, finished_at
FROM judge_attempts
WHERE submission_id = $1
  AND status = 3  -- 已完成
  AND finished_at <= $2
ORDER BY finished_at DESC, id DESC
LIMIT 1;
```

没有符合条件的行表示当时没有有效结论。已完成判题不再覆盖修改，重新执行另开行。接口可以同时返回最近执行状态和上次有效成绩。取一页时用一次批量查询结合 LATERAL，避免逐条发起数据库请求。

**判题详情。** [正式判题代码](../internal/judgecore/core.go)分别取各点最大耗时、最大内存，两者可能来自不同测试点。先选当页提交的有效判题，再按 `judge_attempt_id` 聚合 `MAX(time_ms)`、`MAX(memory_kb)`。编译失败时可无测试点，两项都返回空值。

`compile_output` 保存可展示的编译诊断，按 UTF-8 字符边界截断，沿用[现有 4096 字节上限](../internal/submission/judge_repository.go)。`error_message` 只留管理员可见的派发或系统错误摘要，成功后清空。自测的标准错误留在 Redis。保留本次语言运行环境和[排查所需的链路标识](observability-trial-loop.md)。沙箱后端和配置改随判题 ID 写入运维日志，日志过期后不能再从数据库查询。

### 测试点结果

`test_case_results` 使用 `(judge_attempt_id, case_index)` 联合主键，按判题 ID 和序号查询。序号以[测试包解析后的顺序](../internal/problem/testcase_archive.go)从 1 开始，同一包的排序在上传和判题时必须一致。每次重判用新的判题 ID。沿用[DOMjudge 的判题与测试点唯一关系](https://github.com/DOMjudge/domjudge/blob/main/webapp/src/Entity/JudgingRun.php#L20)，本项目通过判题记录定位已固定的测试包。联合主键已有[索引](https://www.postgresql.org/docs/16/ddl-constraints.html#DDL-CONSTRAINTS-PRIMARY-KEYS)，无需单独为 `judge_attempt_id` 建索引。

只写入有判定的测试点。应用校验测试点序号、结论和资源用量。通过判定必须覆盖全部测试点，逐点结果与总判定需要一致。结论沿用判题编码，1 通过、2 答案错误、4 运行错误、5 超时、6 超内存、7 超输出。编译错误发生在[逐点运行前](../internal/judgecore/core.go)，只更新判题。系统失败和取消由判题状态表示。重判各自汇总，计算首个失败点时按测试点序号排序。

[沙箱按毫秒测量耗时](../internal/judgecore/sandbox/docker.go)。保留实际的 0 毫秒。内存未采集时写入空值，按[非空值取最大值](https://www.postgresql.org/docs/16/functions-aggregate.html)。没有结果行时，两项汇总均为空。

[提交详情](../internal/submission/handler.go)根据判定生成通用提示。正式结果消息不传原始差异、标准输出或标准错误。数据库保留受限的编译输出，题目隐藏输入和标准答案不会出现在结果中。

### 比赛资料与赛程

标题沿用题目标题的 255 字符上限。说明可空，使用长文本。应用按[比赛创建接口](../api/openapi.yaml)要求显式选择可见性，0 私有、1 公开。私有比赛必须有邀请码，按[现有编码](../internal/contest/service.go)保存 64 字符摘要。改为公开时同时清空摘要。

`status` 只记录发布状态，0 草稿、1 已发布。软删除单独写入 `deleted_at`，保留发布状态。已删除场次从正常列表排除，禁止报名、提交和新建重判，保留既有数据。列表按 `start_at DESC, id DESC` 分页。

沿用[赛程校验规则](../internal/contest/service.go)，应用要求 `start_at < end_at` 且 `start_at <= freeze_at <= end_at`。已发布且未删除的比赛按当前时间显示未开始、进行中或已结束。开赛时开始接受提交，达到结束时刻即停止。`freeze_at = end_at` 表示赛中没有封榜期。提前结束时若未到原封榜时刻，同步将封榜时间调至新的结束时刻。赛后重判资格按已发布、未删除且当前时间已到 `end_at` 判断。

参考 [DOMjudge 的赛程与结算字段](https://github.com/DOMjudge/domjudge/blob/main/webapp/src/Entity/Contest.php#L104)。`freeze_at` 是预定的统计截止时刻，`frozen_standings_published_at` 是冻结榜已写入并可读的时间。即使无人参赛也能判断空榜已生成。`standings_finalized_at` 标记当前终榜完成结算，赛后重判期间清空。

### 比赛题单

`contest_problems` 的联合主键为 `(contest_id, problem_id)`，比赛提交通过同一对列引用题单。每场比赛中的题号和展示顺序分别唯一。参照 [ICPC Contest API 的题号和顺序](https://ccs-specs.icpc.io/2023-06/contest_api#problems)和 [DOMjudge 的场内题号约束](https://github.com/DOMjudge/domjudge/blob/main/webapp/src/Entity/ContestProblem.php#L27)，允许 `P2`、`P10` 等自定义题号。题号最多 16 个字符，应用去除首尾空白并校验非空。`display_order` 与榜单展示顺序命名一致，沿用[题单数组位置加一](../internal/contest/service.go)的规则。按该列升序显示，避免按题号文本排序时 `P10` 排在 `P2` 之前。

[题单写入接口](../api/openapi.yaml)没有单独的场内标题，沿用[关联题库获取标题](../internal/postgres/queries/contests.sql)的方式。只允许新关联已发布的公开题，或由操作者拥有或可管理的已发布比赛专用题。开赛前普通选手看不到题单。开赛后固定题目、题号和展示顺序。题库改名后，往届题单和榜单也显示新标题，已保存的排名与成绩不变。比赛工作区读取题目和题面时都传入 `contest_id`，按本场资格、题单及开放时间校验。普通题库不会因此开放仅比赛可见的题目。

### 比赛参赛者

`contest_participants` 只存有效参赛者。`(contest_id, user_id)` 作为联合主键，冻结榜用这两个字段引用参赛者。报名和取消均在事务中锁定比赛并复核时间。开赛前取消直接删除，允许重新报名。开赛后固定名单和场内昵称。赛务人员未参赛时仍可按权限交题，因此比赛提交不对参赛表增加强制外键。

沿用[独立的场内昵称](../internal/contest/policy.go)，上限与用户名一致，应用去除首尾空白后校验 1 至 64 个字符。不同选手可以重名，修改账号名不会改变场内昵称。联系时按权限读取账号当前邮箱。报名时无需另填邮箱。

保留 `solved_count` 和 `penalty_minutes` 作为可重算的排名数据。参照[现有排名分页](../internal/postgres/queries/contests.sql)，索引按场次、解题数降序、罚时升序、场内昵称和用户 ID 排列，可用 [PostgreSQL 有序索引](https://www.postgresql.org/docs/16/indexes-ordering.html)直接取一页。名次只比较解题数和罚时，分数相同则并列，昵称和用户 ID 只用于稳定排序。[现有分页逻辑](../internal/contest/scoreboard.go)跨页保留并列名次。实时成绩变化时须允许刷新榜单。

### 冻结榜

`contest_frozen_standings` 以 `(contest_id, user_id)` 为主键，同时引用 `contest_participants`。每位参赛者在一场比赛中最多有一行冻结成绩。场内昵称开赛后固定，按这两个字段关联读取。冻结榜的实际发布时间已在 `contests` 记录，省去独立的快照头表。

[现有排榜规则](../internal/contest/scoreboard.go)允许并列。按解题数降序、罚时升序计算 `rank`，再按场内昵称（`COLLATE "C"`）和用户 ID 排出唯一的 `display_order`。两者分别对应 [PostgreSQL 的 rank 和 row_number](https://www.postgresql.org/docs/16/functions-window.html)。前三名可以是 1、1、3，分页顺序始终是 1、2、3。一次写入这两个值，查询时利用 `UNIQUE (contest_id, display_order)` 从上页末尾向后读，无需每页重算全场名次。

`problem_results` 以一位参赛者的逐题成绩为单位，按题单顺序整组写入和读取，符合 [PostgreSQL 对 JSON 文档粒度的建议](https://www.postgresql.org/docs/16/datatype-json.html#JSON-DOC-DESIGN)。只保存封榜时可公开的数据，如题目 ID、计罚失败次数、首次通过的提交时刻和该题罚时。题号从锁定的题单读取。应用校验题目与题单一一对应。若接口需要显示封榜后的隐藏提交次数，按当页选手另行统计，不能带出隐藏判定或回写冻结成绩。

[DOMjudge 的排名缓存](https://github.com/DOMjudge/domjudge/blob/main/webapp/src/Entity/RankCache.php)区分公开成绩和受限成绩。[ICPC 榜单接口](https://ccs-specs.icpc.io/2023-06/contest_api#scoreboard-format)按参赛单位返回总分和逐题结果。SOJ 每场只封榜一次，实时分数继续随判题更新，已发布的冻结榜保持不变。

### 比赛排名

- **实时榜。** 已发布且未删除的比赛在开赛前允许报名或取消，开赛时锁定名单和题单，在 `[start_at, end_at)` 内接受提交。报名使用场内昵称，联系邮箱从账号读取。赛务人员的非参赛提交不进入排名。按解题数、罚时、场内名和用户 ID 做游标分页，按当页用户计算题格，保证两次读取使用同一数据库快照。
- **计分。** 沿用[对参赛者逐行加锁](../internal/submission/contest_projection_repository.go)的方式，在判题结算事务内锁定本场参赛者，再按本场提交的有效判定重算。每题按提交时间和提交 ID 排序，取首次通过，罚时为从开赛到通过提交的整分钟数加此前每次计罚失败的 20 分钟。系统故障和取消不计失败。重判可改变首次通过位置，不使用简单的加一、减一。
- **冻结榜。** 以封榜时刻回看各提交当时的有效结论，一次生成每位参赛者的成绩和题格。名次允许并列，分页序号必须唯一。锁场次后写入全部冻结行与 `frozen_standings_published_at`，空榜也写该时间。发布完成前不得向普通参赛者回退展示实时榜。此后重判不修改冻结成绩。
- **最终榜。** 比赛结束且无在途判题后设置 `standings_finalized_at`。发起该场重判时同一事务将其清空，结算完成后重置。读榜游标校验结算时间，发生变化要求从首页重读。创建比赛批次和终榜结算均先锁场次，避免并发误发布。

## 验证

- [空库初始化](../internal/app/migrate_integration_test.go)检查建表、重复执行、权限初始数据和已有库拒绝流程。
- [数据库集成测试](../internal/postgres/db)覆盖游标、可见性、标签、判题重试以及封榜与当前成绩。
- [Redis 自测](../internal/submission/run_redis_test.go)覆盖并发名额、重复处理、运行中断、过期与迟到结果。
- [端到端冒烟测试](../deploy/smoke.sh)覆盖注册、自测、上传、送审、正式判题、比赛、重判及取消。

## 命名约定与改名对照

SOJ 采用小写英文和下划线，表名用复数名词。主键使用 `id` 或天然联合键，外键以 `_id` 结尾。多个字段都指向用户时，名字标明业务角色。布尔列使用 `is_`，时间点使用 `_at`，数量和时长标明计数含义或单位。计划时刻与实际发生的事件分别命名。执行状态用 `status`，评测结论用 `verdict`。这些是项目约定，借鉴 [Active Record 的命名习惯](https://guides.rubyonrails.org/active_record_basics.html#naming-conventions)，并遵循 [PostgreSQL 标识符规则](https://www.postgresql.org/docs/16/sql-syntax-lexical.html#SQL-SYNTAX-IDENTIFIERS)。

原表与当前字段的完整对应关系见[逐列对照](schema-fields.zh-CN.md#逐列对照)。

| 对象 | 原名称或草稿 | 当前名称 | 说明 |
| --- | --- | --- | --- |
| 标签目录 | `problem_tags` | `tags` | 每行定义一个可复用标签。 |
| 题目与标签关联 | `problem_tag_links` | `problem_tags` | 每行只关联一题和一个标签。 |
| 测试包 | `testcase_sets`、`testcase_set_id` | `test_case_sets`、`test_case_set_id` | 所有测试点相关表名统一使用 test case。 |
| 逐点结果 | `judge_case_results`、`attempt_id` | `test_case_results`、`judge_attempt_id` | 指向 `judge_attempts`，区别于提交。 |
| 系统角色、语言启停 | `system_role`、`enabled` | `is_system`、`is_enabled` | 与 `is_current` 保持一致。 |
| 授权人 | `granted_by` | `granted_by_user_id` | 与被授权人 `user_id` 区分。 |
| 测试包上传 | `created_by`、`created_at` | `uploaded_by_user_id`、`uploaded_at` | 在上传成功登记时记录操作人和时间。 |
| 题目审核 | `decision` | `action` | 包含送审、退改、批准。送审也属于操作。 |
| 重判发起 | `requested_by`、`reason`、`created_at` | `requested_by_user_id`、`request_reason`、`requested_at` | 发起原因与取消原因分开。 |
| 重判取消 | `canceled_by` | `canceled_by_user_id` | 记录实际执行取消的用户。 |
| 终榜结算时间 | `finalized_at` | `standings_finalized_at` | 指明结算对象，和比赛结束时间 `end_at` 区分。 |
| 题号与顺序 | `alias`、`sort_order` | `label`、`display_order` | 题号供显示，按题单顺序排列。 |
| 冻结榜发布时间 | `frozen_published_at` | `frozen_standings_published_at` | 区分封榜时刻与冻结榜发布时间。 |
| 参赛名单 | `contest_registrations` | `contest_participants` | 只保留有效参赛者和当前成绩，不记录报名历史。 |
| 排名 | `accepted_count`、`ordinal`、`cells` | `solved_count`、`display_order`、`problem_results` | 解题数按题去重，显示顺序与并列名次独立，题格保存每题表现。 |
