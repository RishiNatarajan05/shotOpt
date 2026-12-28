-- ShotOpt job queue.
--
-- One table of jobs plus one of edges. The design constraints, in order of how
-- much they shaped it:
--
--   1. A worker that is killed must lose nothing but its own in-flight job.
--   2. A worker that is paused past its lease, then resumes, must not be able
--      to commit. That is what the fence column is for.
--   3. Claiming must not serialise workers against each other, which is why
--      claims use FOR UPDATE SKIP LOCKED rather than a lock or a sequence.
--
-- Everything here is plain SQL against stock Postgres. No extensions.

create table if not exists runs (
    id          text primary key,
    source      text        not null,
    config_key  text        not null,
    created_at  timestamptz not null default now(),
    finished_at timestamptz
);

create table if not exists jobs (
    id      bigserial primary key,
    run_id  text not null references runs (id) on delete cascade,

    -- kind is the DAG stage; key identifies the unit of work within it and is
    -- the Phase 2 content-addressed cache key wherever one exists. The pair is
    -- unique per run, so enqueueing the same plan twice is a no-op rather than
    -- a duplicate. That is what makes a crashed scheduler safe to restart.
    kind text not null,
    key  text not null,

    -- pending: waiting on dependencies.  ready: claimable.
    -- running: leased.  done: committed.  dead: out of attempts.
    state text not null default 'pending',

    -- Counted down as dependencies finish, rather than re-queried. A job
    -- becomes ready exactly when this hits zero, in the same transaction that
    -- completed its last dependency.
    deps_remaining int not null default 0,

    attempts     int not null default 0,
    max_attempts int not null,

    -- Incremented on every claim, and again whenever a lease is reaped. A
    -- commit must present the fence it was issued, so a worker that was
    -- declared dead cannot write a result after its job was handed to someone
    -- else. This is the whole stale-write defence.
    fence bigint not null default 0,

    worker_id        text,
    lease_expires_at timestamptz,

    -- Retry backoff: a reaped job is not claimable again until this passes.
    run_after timestamptz not null default now(),

    payload jsonb not null default '{}'::jsonb,
    result  jsonb,
    error   text,

    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now(),

    constraint jobs_run_kind_key_unique unique (run_id, kind, key),
    constraint jobs_state_valid check (state in ('pending', 'ready', 'running', 'done', 'dead')),

    -- A leased job must say who holds it and until when; a job in any other
    -- state must not. Without this a bug that forgets to clear the lease would
    -- be invisible until the reaper misbehaved.
    constraint jobs_lease_consistent check (
        (state = 'running' and worker_id is not null and lease_expires_at is not null)
        or (state <> 'running' and worker_id is null and lease_expires_at is null)
    ),

    -- A job may only be claimable once nothing is left to wait for.
    constraint jobs_ready_has_no_deps check (state <> 'ready' or deps_remaining = 0)
);

create table if not exists job_deps (
    job_id     bigint not null references jobs (id) on delete cascade,
    depends_on bigint not null references jobs (id) on delete cascade,
    primary key (job_id, depends_on),
    constraint job_deps_no_self_edge check (job_id <> depends_on)
);

-- The claim query's index: candidates are ordered by (run_after, id) within a
-- run and a state, so a claim scans only jobs it could actually take.
create index if not exists jobs_claimable_idx
    on jobs (run_id, state, run_after, id)
    where state = 'ready';

-- The reaper's index: only leased jobs have an expiry, so this stays small
-- however many jobs the run has.
create index if not exists jobs_lease_idx
    on jobs (lease_expires_at)
    where state = 'running';

create index if not exists job_deps_depends_on_idx on job_deps (depends_on);
