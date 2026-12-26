# SOJ 数据库字段清单

[空库建表脚本](../internal/migrations/000001_initial.up.sql)定义 **19 张业务表、142 列**。[设计说明](schema-review.zh-CN.md)介绍表关系及关键写入流程。本文对照 [原主分支建表脚本](https://github.com/sparklyi/SOJ/blob/a83ed0901b83629bb604899151de564128cc98a4/internal/migrations/000001_baseline.up.sql)，逐项解释为什么保留、合并、调整或取消原字段。

| 业务 | 原表数 | 原字段 | 新表数 | 新字段 |
| --- | ---: | ---: | ---: | ---: |
| 账号、权限与审计 | 7 | 45 | 5 | 30 |
| 题库与审核 | 8 | 69 | 5 | 34 |
| 提交与判题 | 9 | 132 | 5 | 46 |
| 比赛与榜单 | 6 | 49 | 4 | 32 |
| **合计** | **30** | **295** | **19** | **142** |

## 逐列对照

原来的 295 列分别归类为保留 75、调整 38、归并 46、按需计算 33、取消 103。每个原字段按业务职责只计一次，保留的字段也可以调整名称和物理类型。命名调整见[改名对照](schema-review.zh-CN.md#命名约定与改名对照)。归并可能把多个字段变成一列，调整也可能增加约束所需的字段。新表的 142 列按建库后的 PostgreSQL 目录统计。下列 `?` 表示允许空值，类型、默认值及主外键、唯一性见 SQL。取值范围、格式、状态转换和跨字段业务校验由代码负责，不设数据库 `CHECK`。

### 账号、权限与审计（45 → 30 列）

| 原表 | 原字段 | 处理方式 | 理由和去向 |
| --- | --- | --- | --- |
| `users` | `id`、`password_hash`、`bio`、`created_at`、`updated_at` | 保留 | 账号主键、密码摘要、可选简介和资料时间。JWT 取代服务端登录状态，密码登录仍需摘要。 |
| `users` | `email`、`username` | 调整 | 邮箱去首尾空格，按小写唯一，删除账号不释放邮箱。用户名是显示名，可重名。 |
| `users` | `status` | 调整 | `smallint`，1 正常，0 停用。新增独立的 `deleted_at timestamptz` 记录软删除。恢复账号只清空删除时间，保留原启停状态。 |
| `users` | `avatar_url` | 取消 | 新项目没有头像上传或管理功能，不预留空列。 |
| `refresh_tokens` | `id`、`user_id`、`token_hash`、`device_id`、`user_agent`、`ip`、`expires_at`、`revoked_at`、`created_at` | 取消 | 只用 JWT，过期重新登录，客户端退出时清除 JWT。 |
| `roles` | `code`、`display_name` | 保留 | 两者均为 `varchar(64)`。另设 `bigint` 自增主键 `id`，角色码单独唯一，显示名可修改且不参与鉴权。新增普通角色只改数据。 |
| `roles` | `scope` | 调整 | `smallint`，1 表示全局、2 表示单场比赛。创建角色时显式选择范围，应用校验合法值。 |
| `roles` | `system_role` | 调整 | `is_system boolean`，默认 `false`。应用禁止删除内置角色，内置标记不授予任何权限。 |
| `role_permissions` | `role_code`、`permission_code` | 调整 | `role_id` 引用 `roles.id`，与 `varchar(64)` 的 `permission_code` 组成复合主键。写入端对照权限目录，拒绝未知、越界或不可委派的权限。 |
| `user_role_assignments` | `id`、`user_id`、`role_code`、`granted_by`、`granted_at` | 归并 | 统一为 `role_assignments`，角色用 `role_id` 关联，授权人用 `granted_by_user_id`，全局授权的 `contest_id` 为空。 |
| `user_role_assignments` | `revoked_at` | 取消 | 只保留有效授权。取消授权与记录审计在同一事务。 |
| `contest_role_assignments` | `id`、`contest_id`、`user_id`、`role_code`、`granted_by`、`granted_at` | 归并 | 统一为 `role_assignments`，角色用 `role_id` 关联，授权人用 `granted_by_user_id`，比赛授权必须绑定具体场次。 |
| `contest_role_assignments` | `revoked_at` | 取消 | 取消后删除授权记录，审计保留操作人和原因。 |
| `audit_events` | `id`、`actor_user_id`、`action`、`object_type`、`reason`、`created_at` | 保留 | 操作码 `varchar(64)`，对象类型 `smallint`，理由 `varchar(500)`。只有系统自动操作允许没有操作者。 |
| `audit_events` | `object_id` | 调整 | 统一为必填 `bigint`。与 `object_type` 一起定位目标，角色现在也有数值 ID。 |
| `audit_events` | `metadata` | 调整 | 只放动作独有的内容。权限差异用原生 JSON 数组，不将数组再次编码成字符串。 |

**目标字段**

| 表 | 列数 | 字段 |
| --- | ---: | --- |
| `users` | 9 | `id`、`email`、`password_hash`、`username`、`bio?`、`status`、`created_at`、`updated_at`、`deleted_at?` |
| `roles` | 5 | `id`、`code`、`display_name`、`scope`、`is_system` |
| `role_permissions` | 2 | `role_id`、`permission_code` |
| `role_assignments` | 6 | `id`、`user_id`、`role_id`、`contest_id?`、`granted_by_user_id?`、`granted_at` |
| `audit_events` | 8 | `id`、`actor_user_id?`、`action`、`object_type`、`object_id`、`reason?`、`metadata`、`created_at` |

用户登录要求 `status = 1 AND deleted_at IS NULL`。邮箱、密码摘要、用户名、个人简介分别是 `varchar(254)`、`varchar(255)`、`varchar(64)` 和 `varchar(500)`。应用负责统一格式及长度校验。

角色范围只存 `roles.scope`。应用按角色范围校验 `contest_id` 是否应为空。审计对象由 `object_type` 与 `object_id` 共同定位。授权变更审计与 JWT 的有效期彼此独立。

### 题库与审核（69 → 34 列）

| 原表 | 原字段 | 处理方式 | 理由和去向 |
| --- | --- | --- | --- |
| `problems` | `id`、`owner_user_id`、`title`、`difficulty`、`visibility`、`created_at`、`updated_at` | 保留 | 标题只存一份。可见性和审核状态独立。修改正文、样例及限制时更新题目时间。 |
| `problems` | `slug` | 取消 | [题目详情路由](../internal/problem/routes.go#L18)用 ID，链接采用 `/problems/{id}`，标题可直接修改。 |
| `problems` | `status`、`archived_from_status` | 调整 | 审核状态只含草稿、审核中、退改和已发布。软删除使用 `deleted_at`，恢复时清空即可，无需保存上一状态。 |
| `problems` | `published_at` | 按需计算 | 首次发布时间取首个批准事件的时间。是否对外开放按当前审核状态、删除时间和可见范围判断。 |
| `problems` | `time_limit_ms`、`memory_limit_kb` | 调整 | 题目给出新判题的默认限制。入队时把采用的值写入判题，后续修改题目不影响在途任务。 |
| `problem_statements` | `description`、`input_description`、`output_description`、`samples`、`hint`、`source` | 归并 | 题意、输入说明、输出说明和提示合并为 `problems.content`。`samples` 单独保存有序样例数组，`source` 单独记录来源。 |
| `problem_statements` | `problem_id`、`title` | 归并 | 由题目自身的 ID 与标题承接。 |
| `problem_statements` | `id`、`version`、`is_current`、`created_at` | 取消 | 同题只有当前正文，没有独立题面身份和递增序号。 |
| `testcase_sets` | `id`、`problem_id`、`storage_key`、`checksum_sha256`、`size_bytes`、`case_count`、`created_by`、`created_at` | 保留 | `test_case_sets` 每行标识一份不可覆盖的测试包，上传人和时间用 `uploaded_by_user_id`、`uploaded_at`。对象键 `varchar(255)` 唯一，摘要 `varchar(64)` 用于校验，允许不同包有相同内容。 |
| `testcase_sets` | `is_current` | 调整 | 部分唯一索引保证每题最多一个当前包。切换时锁题，送审和发布均要求存在当前包。 |
| `testcase_sets` | `version` | 取消 | 包 ID 已能定位实际使用的内容，不再逐题分配序号。 |
| `problem_tags` | `id` | 保留 | 标签目录改名为 `tags`，题目与筛选参数使用稳定的标签 ID。 |
| `problem_tags` | `name` | 调整 | `varchar(64)`。应用去除首尾空白，校验 1–64 个字符，保留中文、原始大小写和标点。按 `lower(name)` 唯一，遇到同名标签复用已有 ID。 |
| `problem_tags` | `slug` | 取消 | 取消有损转换。原实现将 C++、C#、C 压成同一个标识，纯中文可能变为空串。 |
| `problem_tag_links` | `problem_id`、`tag_id` | 保留 | 关联表改名为 `problem_tags`，联合主键阻止重复关联，按标签反查另建索引。 |
| `problem_check_runs` | `id`、`problem_id`、`statement_id`、`testcase_set_id`、`requested_by`、`status`、`started_at`、`finished_at`、`created_at`、`updated_at` | 取消 | 上传与发布时同步校验，无独立检查作业。 |
| `problem_check_runs` | `summary`、`error_message` | 取消 | 当次结果直接返回，批准发布前重新读取对象并核对摘要和测试点数量。 |
| `problem_check_findings` | `id`、`run_id`、`created_at` | 取消 | 不为错误提示分配持久化 ID。 |
| `problem_check_findings` | `severity`、`code`、`message`、`case_index`、`testcase_key`、`details` | 取消 | 仍可在响应中展示错误定位信息，无需落库。 |
| `problem_review_events` | `id`、`problem_id`、`actor_user_id`、`decision`、`from_status`、`created_at` | 保留 | `action` 和 `from_status` 均为 `smallint`。前者记录动作（1 送审、2 退改、3 批准），后者区分从草稿送审和退改后重提。事件只追加。 |
| `problem_review_events` | `to_status` | 按需计算 | 三个动作的目标状态唯一，按动作返回即可。 |
| `problem_review_events` | `comment` | 调整 | `varchar(1000)`。退改时应用去除首尾空白后校验原因非空，送审和批准可空。 |

**目标字段**

| 表 | 列数 | 字段 |
| --- | ---: | --- |
| `problems` | 14 | `id`、`owner_user_id`、`title`、`difficulty`、`visibility`、`status`、`content?`、`samples`、`source?`、`time_limit_ms`、`memory_limit_kb`、`created_at`、`updated_at`、`deleted_at?` |
| `test_case_sets` | 9 | `id`、`problem_id`、`storage_key`、`checksum_sha256`、`size_bytes`、`case_count`、`is_current`、`uploaded_by_user_id`、`uploaded_at` |
| `tags` | 2 | `id`、`name` |
| `problem_tags` | 2 | `problem_id`、`tag_id` |
| `problem_review_events` | 7 | `id`、`problem_id`、`actor_user_id`、`action`、`from_status`、`comment?`、`created_at` |

草稿允许无正文，送审和发布必须有内容。`deleted_at` 与审核状态独立，恢复不会丢失先前状态。测试包是不可覆盖的对象，换包插入新记录。

### 提交与判题（132 → 46 列）

| 原表 | 原字段 | 处理方式 | 理由和去向 |
| --- | --- | --- | --- |
| `languages` | `id`、`name`、`enabled` | 保留 | 语言名称用 `varchar(64)`，启停用 `is_enabled`。配置目录提供名称，管理员维护启停。 |
| `languages` | `default_time_limit_ms`、`default_memory_limit_kb` | 调整 | 分别改为 `time_limit_ms`、`memory_limit_kb`，均为 `integer NOT NULL`，无数据库默认值。自测使用语言限额，正式判题以测试点限额为先。 |
| `languages` | `engine_language_id` | 调整 | 当前值就是语言配置目录名，统一命名为 `slug`，使用 `varchar(32)` 并约束唯一。 |
| `languages` | `engine` | 取消 | 只使用一个判题引擎，不为每种语言重复存相同常量。 |
| `languages` | `created_at`、`updated_at` | 取消 | 语言列表、配置同步及判题派发均无需这两个时间。管理员启停操作已记入审计。 |
| `artifacts` | `id`、`owner_type`、`owner_id`、`kind`、`storage_key`、`checksum_sha256`、`size_bytes`、`content_type`、`created_at` | 取消 | 正式源码存入 `submissions`，自测源码暂存 Redis，测试包保留独立对象存储。 |
| `submissions` | `id`、`user_id`、`problem_id`、`contest_id`、`language_id`、`submitted_at` | 保留 | 一次正式提交的不可变事实。练习的 `contest_id` 为空，比赛提交必须引用本场题单。 |
| `submissions` | `source_artifact_id` | 调整 | 改为非空的 `source_code`。源码与提交一起写入，判题和重判共享该份源码。 |
| `submissions` | `testcase_set_id` | 归并 | 移到 `judge_attempts`，与该次实际时限、内存上限一并固定。初判与提交同一事务创建。 |
| `submissions` | `status` | 按需计算 | 只看是否有在途判题及本次处理状态。重判进行中仍可找到上一次有效结论。 |
| `submissions` | `effective_attempt_id`、`judged_at`、`first_judged_at` | 按需计算 | 按同一提交、已完成且有判定的行取最近或最早的 `finished_at`。封榜查询额外限制结算时点。取消和系统失败不产生成绩。 |
| `submissions` | `updated_at` | 按需计算 | 提交本身不变，最后活动时间取对应判题的最近进展。 |
| `runs` | `id`、`user_id`、`problem_id`、`language_id`、`status`、`source_artifact_id`、`stdin`、`stdout`、`stderr`、`compile_output`、`time_ms`、`memory_kb`、`error_message`、`created_at`、`finished_at`、`updated_at` | 取消 | 整表取消。自测状态、输入和结果只在 Redis 短期保存，结束后移除源码与输入，轮询结果过期自动删除。 |
| `judge_tasks` | `submission_id`、`status` | 归并 | 正式任务由 `judge_attempts` 负责。 |
| `judge_tasks` | `attempts`、`next_run_at` | 归并 | 正式判题用 `retry_count` 和 `retry_at` 控制重试，首次入队可立即派发。消息重投沿用同一行，主动重判另建记录。 |
| `judge_tasks` | `last_error`、`created_at`、`updated_at` | 归并 | 派发和执行的系统错误共用 `error_message`，只保留脱敏后的简短原因。另记录入队和最近进展时间。 |
| `judge_tasks` | `id`、`stream_id`、`run_id` | 取消 | 正式判题以判题 ID 去重。流消息编号仅供消费确认，自测 ID 留在 Redis。 |
| `judge_attempts` | `id`、`rejudge_batch_id`、`error_message`、`trace_id` | 保留 | 记录判题身份和批次归属。内部错误摘要限 500 个字符，链路标识限 64 个字符，仅供授权人员查看。 |
| `judge_attempts` | `time_ms`、`memory_kb` | 按需计算 | 对当前页有效判题的测试点分别取耗时、内存最大值。没有测试点时返回空值。 |
| `judge_attempts` | `compile_output_summary` | 调整 | `compile_output varchar(4096)` 保留经过截断的编译诊断。编译失败时可以没有测试点。 |
| `judge_attempts` | `stderr_summary` | 取消 | 正式判题按测试点保留判定，不存标准错误原文。自测标准错误只在 Redis 临时保留。 |
| `judge_attempts` | `submission_id`、`testcase_set_id` | 调整 | 两者必填。增加 `problem_id` 参与两个复合外键，从数据库层阻止给提交选错题的包。 |
| `judge_attempts` | `run_id`、`task_id` | 取消 | 不再通过任务中转，自测不产生正式判题。 |
| `judge_attempts` | `language_id` | 按需计算 | 从不可变提交读取，语言运行环境单独记录。 |
| `judge_attempts` | `attempt_no` | 按需计算 | 按同一提交内的判题顺序展示，真实标识只用判题 ID。 |
| `judge_attempts` | `status` | 调整 | 拆为执行状态 `status` 和判题结论 `verdict`，均用 `smallint`。执行完成才有判题结论，系统失败和取消不影响此前成绩。 |
| `judge_attempts` | `created_at`、`started_at`、`finished_at`、`updated_at` | 调整 | 记录入队、首次成功投递、终态生效和最近进展。首次投递用 `dispatched_at`，不能冒充沙箱启动时间。 |
| `judge_attempts` | `protocol_version`、`judge_core_version`、`judge_engine`、`judge_agent_id` | 取消 | 协议属于消息，构建及实例信息经 `trace_id` 到运行日志定位。禁止把请求协议名当成内核标识。 |
| `judge_attempts` | `checker_hash`、`validator_hash` | 取消 | 当前没有独立上传的检查器或校验器，不为不存在的对象预留字段。 |
| `judge_attempts` | `language_runtime` | 保留 | `varchar(128)`，记录本次实际使用的语言运行环境，供重判前后核对。 |
| `judge_attempts` | `sandbox_backend`、`sandbox_profile` | 取消 | 运行时按判题 ID 和 `trace_id` 写入运维日志。日志过期后数据库无法还原当次沙箱配置。 |
| `judge_attempts` | `testcase_set_hash` | 按需计算 | 按此次使用的不可变包 ID 获取校验值，执行端读取对象时验证。 |
| `judge_attempts` | `manifest` | 取消 | 运行环境和跟踪信息已有明确列，不再把整份消息复制成 JSON。 |
| `judge_attempts` | `error_class` | 按需计算 | 编译错误由结论表示，系统失败由执行状态表示，无需重复分类。 |
| `judge_attempts` | `first_failed_case_index`、`checker_message` | 按需计算 | 按测试点序号取首个未通过点，应用按该点的判定生成提示。 |
| `judge_attempts` | `first_failed_group` | 取消 | 无分组评测，不保留占位符。 |
| `judge_case_results` | `attempt_id`、`case_index`、`time_ms`、`memory_kb` | 保留 | `test_case_results` 使用 `judge_attempt_id` 与从 1 开始的测试点序号作联合主键。耗时可为 0 毫秒，内存未采集时为空。 |
| `judge_case_results` | `status` | 调整 | 改名为 `verdict smallint`，沿用正式判题结论编码。只为实际执行且有结论的测试点写入记录。 |
| `judge_case_results` | `checker_message` | 按需计算 | 按测试点结论生成对用户可见的提示，不直接返回沙箱错误输出。 |
| `judge_case_results` | `output_diff_summary` | 取消 | 当前差异摘要包含标准答案和程序输出片段，隐藏测试点不保存或返回这些内容。 |
| `judge_case_results` | `id`、`created_at` | 取消 | 业务不需要单点独立 ID。用例随判题批量提交，插入时间不是执行时刻。 |
| `judge_case_results` | `group_name`、`testcase_key`、`score` | 取消 | 按测试包和用例序号定位。采用 ACM 计分，不保存分组或每点分值。 |
| `judge_case_results` | `exit_code`、`signal` | 取消 | 只在异常诊断日志中按判题 ID 和测试点序号记录，不参与判定后的业务查询。 |
| `rejudge_batches` | `id`、`requested_by`、`reason`、`created_at` | 保留 | 发起人、原因和受理时间分别用 `requested_by_user_id`、`request_reason varchar(500)` 和 `requested_at`，原因不能为空。 |
| `rejudge_batches` | `problem_id`、`contest_id` | 调整 | 只能选一个。按题仅重判练习提交，按场次重判指定比赛。创建批次时按目标筛选并锁定提交。 |
| `rejudge_batches` | `filters` | 取消 | 目标类型和关联的判题已经说明选中了哪些提交。 |
| `rejudge_batches` | `status`、`total_count`、`completed_count`、`failed_count`、`canceled_count` | 按需计算 | 由批次取消动作与成员执行状态汇总，按状态筛选在分页前完成。答案错误仍计为执行完成。 |
| `rejudge_batches` | `started_at`、`finished_at`、`updated_at` | 按需计算 | 按需算最早投递、所有成员终态后的最晚结束时间及最近进展。取消请求时间不代表全部执行已结束。 |
| `rejudge_batches` | `error_message` | 调整 | 取消理由用 `cancel_reason varchar(500)`，搭配 `canceled_by_user_id`、`canceled_at`，三项全有或全无。系统错误留在对应判题。 |
| `rejudge_batch_items` | `batch_id`、`submission_id`、`attempt_id` | 归并 | 带 `rejudge_batch_id` 的判题就是批次成员。同一批次和提交只能有一条记录。 |
| `rejudge_batch_items` | `status`、`error_message`、`started_at`、`finished_at`、`created_at`、`updated_at` | 归并 | 进度和错误从执行行读取，取消原因只在批次保存一次。 |
| `rejudge_batch_items` | `id`、`task_id` | 取消 | 入队就有判题 ID，不再分配另一套明细和任务编号。 |

**目标字段**

| 表 | 列数 | 字段 |
| --- | ---: | --- |
| `languages` | 6 | `id`、`slug`、`name`、`is_enabled`、`time_limit_ms`、`memory_limit_kb` |
| `submissions` | 7 | `id`、`user_id`、`problem_id`、`contest_id?`、`language_id`、`source_code`、`submitted_at` |
| `judge_attempts` | 19 | `id`、`submission_id`、`problem_id`、`test_case_set_id`、`rejudge_batch_id?`、`time_limit_ms`、`memory_limit_kb`、`status`、`verdict?`、`retry_count`、`retry_at?`、`compile_output?`、`error_message?`、`language_runtime?`、`trace_id?`、`created_at`、`dispatched_at?`、`finished_at?`、`updated_at` |
| `test_case_results` | 5 | `judge_attempt_id`、`case_index`、`verdict`、`time_ms`、`memory_kb?` |
| `rejudge_batches` | 9 | `id`、`problem_id?`、`contest_id?`、`requested_by_user_id`、`request_reason`、`requested_at`、`canceled_by_user_id?`、`cancel_reason?`、`canceled_at?` |

`time_limit_ms`、`memory_limit_kb` 保存判题时的用例限额，实际消耗由各测试点的 `time_ms` 和 `memory_kb` 汇总。`problem_id` 同时参与两个复合外键，约束提交和测试包必须属于同一题。只有正式提交的源码入库，重判复用提交源码。

### 比赛与榜单（49 → 32 列）

| 原表 | 原字段 | 处理方式 | 理由和去向 |
| --- | --- | --- | --- |
| `contests` | `id`、`owner_user_id`、`title`、`description`、`created_at`、`updated_at` | 保留 | 标题与题目一致，使用 `varchar(255)`。说明为可选长文本。比赛资料的修改时间不随每次计分更新。 |
| `contests` | `visibility`、`invite_code_hash` | 调整 | `visibility smallint` 显式指定 0 私有、1 公开。私有比赛必须填写邀请码，存储 64 字符摘要。公开比赛清空摘要。 |
| `contests` | `status`、`start_at`、`end_at`、`freeze_at` | 调整 | 只保存草稿和已发布。进行中和已结束按赛程判断，原删除操作改用 `deleted_at` 软删除。应用维护开赛、封榜和结束的时间顺序。 |
| `contests` | `score_revision` | 取消 | 不按计分序号复制榜单。用真实的封榜发布时间和最终结算时间表示结果可读。 |
| `contest_problems` | `contest_id`、`problem_id`、`alias`、`sort_order` | 保留 | `label varchar(16)` 保存场内题号，`display_order integer` 保存从 1 开始的题单位置，两者分别在同一比赛内唯一。开赛时锁定题单，标题从 `problems.title` 读取。 |
| `contest_registrations` | `contest_id`、`user_id`、`registered_at`、`display_name` | 保留 | 改名为 `contest_participants`。场次与用户组成主键，`display_name varchar(64)` 保存报名时填写的场内昵称，允许重名。 |
| `contest_registrations` | `id`、`status`、`email` | 取消 | 报名成功即存在，开赛前取消时删行，开赛后锁定名单。需要联系时按权限读账号邮箱，不另收一份。 |
| `contest_registrations` | `accepted_count`、`penalty_minutes` | 保留 | `solved_count` 按通过的题目去重，`penalty_minutes` 记录总罚时。两者支持排名索引。锁定参赛者后在结算事务中按有效判题重算，客户端不可写分。 |
| `contest_problem_results` | `contest_id`、`user_id`、`problem_id`、`status`、`attempts`、`accepted_at`、`penalty_minutes`、`last_submission_id` | 按需计算 | 先分页，再从该页选手的有效判题计算题格。按提交时间及 ID 排序，首次通过即停止计罚。 |
| `contest_problem_results` | `updated_at` | 取消 | 不存逐题缓存，无需刷新时刻。 |
| `contest_score_snapshots` | `contest_id`、`generated_at` | 归并 | 每场只发布一次冻结榜。实际发布时间、终榜结算时间归比赛，即使无人报名也能表示已完成。 |
| `contest_score_snapshots` | `problems` | 归并 | 题号和顺序取自开赛时锁定的 `contest_problems`，题目名称取自 `problems.title`。历史榜单展示当前题名。 |
| `contest_score_snapshots` | `id`、`kind`、`source_revision` | 取消 | 不存多份终榜。结算后复用实时排名，比赛重判期间终榜显示结算中。 |
| `contest_score_snapshot_rows` | `snapshot_id` | 归并 | 冻结成绩直接按 `contest_id` 归属比赛，不再通过头表。 |
| `contest_score_snapshot_rows` | `display_name` | 按需计算 | 按场次和用户关联 `contest_participants`，读取开赛时锁定的场内昵称。 |
| `contest_score_snapshot_rows` | `ordinal`、`rank`、`user_id`、`accepted_count`、`penalty_minutes` | 归并 | 固定到 `contest_frozen_standings`。`display_order` 在场内唯一，名次允许并列，每个报名者最多一行。 |
| `contest_score_snapshot_rows` | `cells` | 归并 | `problem_results` 保存一个选手封榜时的题格数组。读一页只需取该页选手，禁止把整场榜单写成一个大数组。 |

**目标字段**

| 表 | 列数 | 字段 |
| --- | ---: | --- |
| `contests` | 15 | `id`、`owner_user_id`、`title`、`description?`、`visibility`、`invite_code_hash?`、`status`、`start_at`、`freeze_at`、`end_at`、`frozen_standings_published_at?`、`standings_finalized_at?`、`created_at`、`updated_at`、`deleted_at?` |
| `contest_problems` | 4 | `contest_id`、`problem_id`、`label`、`display_order` |
| `contest_participants` | 6 | `contest_id`、`user_id`、`display_name`、`registered_at`、`solved_count`、`penalty_minutes` |
| `contest_frozen_standings` | 7 | `contest_id`、`user_id`、`rank`、`display_order`、`solved_count`、`penalty_minutes`、`problem_results` |

`freeze_at` 表示预定封榜时刻，`frozen_standings_published_at` 表示冻结榜实际发布时间，`standings_finalized_at` 表示终榜结算时间。实际发布时刻使空榜和未生成的榜单可以区分。

## 字段使用边界

- **时间。** 数据库统一使用 `timestamptz`。服务在实际执行状态变化时写入 `updated_at`。判题的 `finished_at` 在结果落库时使用数据库时间，避免依赖不同执行端的时钟。
- **文本与结构化数据。** 源码是 UTF-8 文本。题目样例、冻结题格均以一个有序数组为单位读写。审计附加信息为对象。只有这三个字段使用 JSONB。
- **资源和诊断。** API 限制源码、标准输入和输出的大小，判题端截断编译及错误信息。普通用户只能读取授权范围内的内容，管理诊断与用户反馈分别处理。列表不读取源码。
- **数据生命周期。** 临时自测使用 Redis 自动过期，源码和输入在自测结束时移除。正式判题与测试点需要支持重判和封榜回看，按提交保留。管理操作独立审计，不通过复制整行或整份消息实现追溯。
