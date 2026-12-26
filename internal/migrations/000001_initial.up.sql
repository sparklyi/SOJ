-- PostgreSQL 16. Fresh installs only. The migrator owns the transaction.

-- 取值范围、格式和跨字段业务规则由应用层校验。
-- 账号与授权。登录只签发 JWT，权限由授权关系决定。
CREATE TABLE users (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    email varchar(254) NOT NULL,
    password_hash varchar(255) NOT NULL,
    username varchar(64) NOT NULL,
    bio varchar(500),
    status smallint NOT NULL DEFAULT 1,  -- 1 正常，0 停用
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE UNIQUE INDEX users_email_uq ON users (lower(email));

CREATE TABLE roles (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    code varchar(64) NOT NULL UNIQUE,
    display_name varchar(64) NOT NULL,
    scope smallint NOT NULL,  -- 1 全局，2 单场比赛
    is_system boolean NOT NULL DEFAULT false
);

CREATE TABLE role_permissions (
    role_id bigint NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    permission_code varchar(64) NOT NULL,
    PRIMARY KEY (role_id, permission_code)
);

-- 审计只追加。目标由对象类型及 ID 确定，目标删除后仍保留事件。
CREATE TABLE audit_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    actor_user_id bigint REFERENCES users (id),
    action varchar(64) NOT NULL,
    object_type smallint NOT NULL,  -- 1 用户，2 角色，3 题目，4 比赛，5 语言
    object_id bigint NOT NULL,
    reason varchar(500),
    metadata jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_events_by_object ON audit_events (object_type, object_id, created_at DESC, id DESC);
CREATE INDEX audit_events_recent ON audit_events (created_at DESC, id DESC);

-- 题目只维护当前正文。软删除不改变审核状态，恢复时清空 deleted_at。
CREATE TABLE problems (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    owner_user_id bigint NOT NULL REFERENCES users (id),
    title varchar(255) NOT NULL,
    difficulty smallint NOT NULL DEFAULT 2,  -- 1 简单，2 中等，3 困难
    visibility smallint NOT NULL DEFAULT 0,  -- 0 私有，1 公开，2 仅比赛
    status smallint NOT NULL DEFAULT 0,  -- 0 草稿，1 审核中，2 退改，3 已发布
    content text,  -- Markdown 题面，草稿可空
    samples jsonb NOT NULL DEFAULT '[]',
    source varchar(255),
    time_limit_ms integer NOT NULL DEFAULT 1000,
    memory_limit_kb integer NOT NULL DEFAULT 262144,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE INDEX problems_public_recent ON problems (created_at DESC, id DESC)
    WHERE status = 3 AND visibility = 1 AND deleted_at IS NULL;
CREATE INDEX problems_review_queue ON problems (updated_at, id)
    WHERE status = 1 AND deleted_at IS NULL;
CREATE INDEX problems_by_owner ON problems (owner_user_id, created_at DESC, id DESC);

-- 包对象只读，换包插新行。在同一事务锁题并切换当前包。
CREATE TABLE test_case_sets (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    problem_id bigint NOT NULL REFERENCES problems (id),
    storage_key varchar(255) NOT NULL UNIQUE,
    checksum_sha256 varchar(64) NOT NULL,
    size_bytes bigint NOT NULL,
    case_count integer NOT NULL,
    is_current boolean NOT NULL DEFAULT false,
    uploaded_by_user_id bigint NOT NULL REFERENCES users (id),
    uploaded_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (problem_id, id)
);
CREATE UNIQUE INDEX test_case_sets_one_current ON test_case_sets (problem_id) WHERE is_current;

CREATE TABLE tags (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name varchar(64) NOT NULL
);
CREATE UNIQUE INDEX tags_name_uq ON tags (lower(name));

CREATE TABLE problem_tags (
    problem_id bigint NOT NULL REFERENCES problems (id) ON DELETE CASCADE,
    tag_id bigint NOT NULL REFERENCES tags (id),
    PRIMARY KEY (problem_id, tag_id)
);
CREATE INDEX problem_tags_by_tag ON problem_tags (tag_id, problem_id);

CREATE TABLE problem_review_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    problem_id bigint NOT NULL REFERENCES problems (id),
    actor_user_id bigint NOT NULL REFERENCES users (id),
    action smallint NOT NULL,  -- 1 送审，2 退改，3 批准
    from_status smallint NOT NULL,  -- 操作前的 problems.status
    comment varchar(1000),  -- 退改时由应用要求填写原因
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX problem_review_events_recent ON problem_review_events (problem_id, created_at DESC, id DESC);

-- 赛程决定比赛阶段。软删除保留发布状态，榜单时间记录实际发生的事件。
CREATE TABLE contests (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    owner_user_id bigint NOT NULL REFERENCES users (id),
    title varchar(255) NOT NULL,
    description text,
    visibility smallint NOT NULL,  -- 0 私有，1 公开
    invite_code_hash varchar(64),
    status smallint NOT NULL DEFAULT 0,  -- 0 草稿，1 已发布
    start_at timestamptz NOT NULL,
    freeze_at timestamptz NOT NULL,
    end_at timestamptz NOT NULL,
    frozen_standings_published_at timestamptz,
    standings_finalized_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE INDEX contests_by_start ON contests (start_at DESC, id DESC) WHERE deleted_at IS NULL;

-- 仅保存有效授权。应用按角色范围校验比赛 ID，取消时删除授权并写审计。
CREATE TABLE role_assignments (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (id),
    role_id bigint NOT NULL REFERENCES roles (id),
    contest_id bigint REFERENCES contests (id),
    granted_by_user_id bigint REFERENCES users (id),
    granted_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (user_id, contest_id, role_id)
);
CREATE INDEX role_assignments_by_contest ON role_assignments (contest_id, user_id)
    WHERE contest_id IS NOT NULL;

-- 题号由出题人指定，展示顺序取题单中的位置。标题从 problems 读取。
CREATE TABLE contest_problems (
    contest_id bigint NOT NULL REFERENCES contests (id),
    problem_id bigint NOT NULL REFERENCES problems (id),
    label varchar(16) NOT NULL,
    display_order integer NOT NULL,
    PRIMARY KEY (contest_id, problem_id),
    UNIQUE (contest_id, label),
    UNIQUE (contest_id, display_order)
);

CREATE TABLE contest_participants (
    contest_id bigint NOT NULL REFERENCES contests (id),
    user_id bigint NOT NULL REFERENCES users (id),
    display_name varchar(64) NOT NULL,
    registered_at timestamptz NOT NULL DEFAULT now(),
    solved_count integer NOT NULL DEFAULT 0,
    penalty_minutes integer NOT NULL DEFAULT 0,
    PRIMARY KEY (contest_id, user_id)
);
CREATE INDEX contest_participants_rank ON contest_participants
    (contest_id, solved_count DESC, penalty_minutes, display_name COLLATE "C", user_id);

-- 每场每人一条封榜成绩，名次允许并列，展示顺序在场内唯一。
CREATE TABLE contest_frozen_standings (
    contest_id bigint NOT NULL,
    user_id bigint NOT NULL,
    rank integer NOT NULL,
    display_order integer NOT NULL,
    solved_count integer NOT NULL,
    penalty_minutes integer NOT NULL,
    problem_results jsonb NOT NULL,
    PRIMARY KEY (contest_id, user_id),
    UNIQUE (contest_id, display_order),
    FOREIGN KEY (contest_id, user_id) REFERENCES contest_participants (contest_id, user_id)
);

-- slug 对应语言配置目录。首次同步写入限额，之后由管理员维护启停和限额。
CREATE TABLE languages (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    slug varchar(32) NOT NULL UNIQUE,
    name varchar(64) NOT NULL,
    is_enabled boolean NOT NULL DEFAULT true,
    time_limit_ms integer NOT NULL,
    memory_limit_kb integer NOT NULL
);

-- 正式提交保存单文件源码。列表查询显式选列，避免顺带返回源码。
CREATE TABLE submissions (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (id),
    problem_id bigint NOT NULL REFERENCES problems (id),
    contest_id bigint,
    language_id bigint NOT NULL REFERENCES languages (id),
    source_code text NOT NULL,
    submitted_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (problem_id, id),
    FOREIGN KEY (contest_id, problem_id) REFERENCES contest_problems (contest_id, problem_id)
);
CREATE INDEX submissions_by_user ON submissions (user_id, submitted_at DESC, id DESC);
CREATE INDEX submissions_by_problem ON submissions (problem_id, submitted_at DESC, id DESC);
CREATE INDEX submissions_by_contest_user ON submissions (contest_id, user_id, problem_id, submitted_at, id)
    WHERE contest_id IS NOT NULL;
CREATE INDEX submissions_recent ON submissions (submitted_at DESC, id DESC);

-- 每批限定一题的练习提交或一场已结束的比赛。应用校验目标二选一。
CREATE TABLE rejudge_batches (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    problem_id bigint REFERENCES problems (id),
    contest_id bigint REFERENCES contests (id),
    requested_by_user_id bigint NOT NULL REFERENCES users (id),
    request_reason varchar(500) NOT NULL,
    requested_at timestamptz NOT NULL DEFAULT now(),
    canceled_by_user_id bigint REFERENCES users (id),
    cancel_reason varchar(500),
    canceled_at timestamptz
);
CREATE INDEX rejudge_batches_recent ON rejudge_batches (requested_at DESC, id DESC);

-- 一行是一次逻辑判题。problem_id 同时参加两个外键，阻止跨题取包。
CREATE TABLE judge_attempts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    submission_id bigint NOT NULL,
    problem_id bigint NOT NULL,
    test_case_set_id bigint NOT NULL,
    rejudge_batch_id bigint REFERENCES rejudge_batches (id),
    time_limit_ms integer NOT NULL,
    memory_limit_kb integer NOT NULL,
    status smallint NOT NULL DEFAULT 0,  -- 0 排队，1 派发中，2 已派发，3 完成，4 系统失败，5 取消
    verdict smallint,  -- 1 通过，2 答案错误，3 编译错误，4 运行错误，5 超时，6 超内存，7 超输出
    retry_count smallint NOT NULL DEFAULT 0,
    retry_at timestamptz,
    compile_output varchar(4096),
    error_message varchar(500),
    language_runtime varchar(128),
    trace_id varchar(64),
    created_at timestamptz NOT NULL DEFAULT now(),
    dispatched_at timestamptz,
    finished_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (rejudge_batch_id, submission_id),
    FOREIGN KEY (problem_id, submission_id) REFERENCES submissions (problem_id, id),
    FOREIGN KEY (problem_id, test_case_set_id) REFERENCES test_case_sets (problem_id, id)
);
CREATE UNIQUE INDEX judge_attempts_one_active ON judge_attempts (submission_id) WHERE finished_at IS NULL;
CREATE INDEX judge_attempts_ready ON judge_attempts (COALESCE(retry_at, created_at), id)
    WHERE status = 0;
CREATE INDEX judge_attempts_inflight ON judge_attempts (updated_at)
    WHERE status IN (1, 2);
CREATE INDEX judge_attempts_by_submission ON judge_attempts (submission_id, id DESC);
CREATE INDEX judge_attempts_result ON judge_attempts (submission_id, finished_at DESC, id DESC)
    WHERE status = 3;

CREATE TABLE test_case_results (
    judge_attempt_id bigint NOT NULL REFERENCES judge_attempts (id) ON DELETE CASCADE,
    case_index integer NOT NULL,
    verdict smallint NOT NULL,  -- 同 judge_attempts.verdict，编译错误不生成测试点记录
    time_ms integer NOT NULL,  -- 实际耗时，不足 1 毫秒可为 0
    memory_kb integer,  -- 未采集时为空
    PRIMARY KEY (judge_attempt_id, case_index)
);

-- 普通角色可以按需增减。初始管理员权限显式写入，新增权限默认不授予。
INSERT INTO roles (code, display_name, scope, is_system) VALUES
    ('user', 'User', 1, true),
    ('author', 'Author', 1, true),
    ('reviewer', 'Reviewer', 1, true),
    ('operator', 'Operator', 1, true),
    ('admin', 'Administrator', 1, true),
    ('root', 'Root Administrator', 1, true),
    ('contest_staff', 'Contest Staff', 2, true),
    ('contest_manager', 'Contest Manager', 2, true),
    ('contest_judge', 'Contest Judge', 2, true);

INSERT INTO role_permissions (role_id, permission_code)
SELECT r.id, p.permission_code
FROM (VALUES
    ('author', 'problem.create'),
    ('author', 'problem.edit_own'),
    ('author', 'problem.submit_review'),
    ('reviewer', 'problem.review'),
    ('reviewer', 'problem.publish'),
    ('operator', 'submission.rejudge'),
    ('operator', 'judge.inspect'),
    ('contest_staff', 'contest.read'),
    ('contest_manager', 'contest.read'),
    ('contest_manager', 'contest.manage'),
    ('contest_judge', 'contest.read'),
    ('contest_judge', 'contest.judge')
) AS p(code, permission_code)
JOIN roles r ON r.code = p.code;

-- 全局 contest.manage_all 覆盖所有场次；单场权限仅来自该比赛的授权。
INSERT INTO role_permissions (role_id, permission_code)
SELECT r.id, p.permission_code
FROM roles r
CROSS JOIN (VALUES
    ('audit.read'),
    ('problem.create'),
    ('problem.edit_own'),
    ('problem.submit_review'),
    ('problem.review'),
    ('problem.publish'),
    ('problem.manage_all'),
    ('submission.rejudge'),
    ('contest.create'),
    ('contest.manage_all'),
    ('judge.inspect'),
    ('user.manage'),
    ('role.grant'),
    ('role.revoke'),
    ('role.permission.manage'),
    ('system.manage')
) AS p(permission_code)
WHERE r.code IN ('admin', 'root');
