-- 0001_init: the core schema of org-agent.
--
-- Primary keys are TEXT: the application generates UUID strings, seed rows
-- use readable ids. Every timestamp is TIMESTAMPTZ (an instant). Structured
-- documents (drafts, feedback, transcripts, results, quote items) are JSONB;
-- plain string lists are TEXT[].

-- The organisation directory. manager_id builds the reporting tree.
CREATE TABLE employees (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    aliases     TEXT[] NOT NULL DEFAULT '{}',
    role        TEXT NOT NULL CHECK (role IN ('boss', 'manager', 'staff')),
    title       TEXT NOT NULL DEFAULT '',
    department  TEXT NOT NULL DEFAULT '',
    email       TEXT NOT NULL DEFAULT '',
    manager_id  TEXT REFERENCES employees (id),
    active      BOOLEAN NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (manager_id IS NULL OR manager_id <> id)
);

-- Serves the recursive walk of ListSubordinates.
CREATE INDEX employees_manager_idx ON employees (manager_id);

-- Messaging-platform accounts. An account resolves to exactly one employee
-- and an employee has at most one account per channel.
CREATE TABLE employee_identities (
    channel_type      TEXT NOT NULL CHECK (channel_type <> ''),
    external_user_id  TEXT NOT NULL CHECK (external_user_id <> ''),
    employee_id       TEXT NOT NULL REFERENCES employees (id) ON DELETE CASCADE,
    -- Monotonic binding order ("oldest binding first").
    binding_seq       BIGINT GENERATED ALWAYS AS IDENTITY,
    bound_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (channel_type, external_user_id),
    UNIQUE (employee_id, channel_type)
);

-- Units of work a supervisor hands to a subordinate's agent. A task row is
-- everything an agent needs to resume it on any replica.
CREATE TABLE tasks (
    id                       TEXT PRIMARY KEY,
    -- NULL means "no de-duplication"; never the empty string.
    dedup_key                TEXT CHECK (dedup_key <> ''),
    title                    TEXT NOT NULL,
    instructions             TEXT NOT NULL DEFAULT '',
    original_request         TEXT NOT NULL DEFAULT '',
    assigner_id              TEXT NOT NULL REFERENCES employees (id),
    assignee_id              TEXT NOT NULL REFERENCES employees (id),
    source_channel           TEXT NOT NULL DEFAULT '',
    status                   TEXT NOT NULL CHECK (status IN (
                                 'DISPATCHED', 'IN_PROGRESS', 'WAITING_APPROVAL', 'REVISION_REQUESTED',
                                 'REVISING', 'APPROVED', 'COMPLETED', 'FAILED')),
    revision                 INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    draft                    JSONB,                                -- domain.Draft, NULL when absent
    feedback                 JSONB NOT NULL DEFAULT '[]'::jsonb,   -- []domain.Feedback
    transcript               JSONB NOT NULL DEFAULT '[]'::jsonb,   -- []domain.ChatMessage
    result                   JSONB,                                -- domain.TaskResult, NULL when absent
    failure_reason           TEXT NOT NULL DEFAULT '',
    -- Fencing token of the current work claim.
    attempt                  INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    lease_expires_at         TIMESTAMPTZ,
    card_delivered_revision  INTEGER NOT NULL DEFAULT 0,
    closure_notified_at      TIMESTAMPTZ,
    created_at               TIMESTAMPTZ NOT NULL,
    updated_at               TIMESTAMPTZ NOT NULL,
    closed_at                TIMESTAMPTZ
);

-- Idempotent creation: one task per de-duplication key.
CREATE UNIQUE INDEX tasks_dedup_key_uniq ON tasks (dedup_key) WHERE dedup_key IS NOT NULL;
-- LatestAwaitingFeedback and List by assignee.
CREATE INDEX tasks_assignee_status_idx ON tasks (assignee_id, status, updated_at DESC);
-- List by assigner, newest first.
CREATE INDEX tasks_assigner_created_idx ON tasks (assigner_id, created_at DESC, id DESC);
-- Unfiltered List, newest first.
CREATE INDEX tasks_created_idx ON tasks (created_at DESC, id DESC);
-- Reconciler scan: every candidate has no closure notification yet, which
-- keeps this index small as finished tasks accumulate.
CREATE INDEX tasks_attention_idx ON tasks (updated_at, id) WHERE closure_notified_at IS NULL;
-- Reconciler scan of expired leases.
CREATE INDEX tasks_lease_idx ON tasks (lease_expires_at) WHERE status = 'IN_PROGRESS';

-- Append-only audit log of a task.
CREATE TABLE task_events (
    id           BIGSERIAL PRIMARY KEY,
    task_id      TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    type         TEXT NOT NULL,
    from_status  TEXT NOT NULL DEFAULT '',
    to_status    TEXT NOT NULL DEFAULT '',
    -- An employee id, 'system' or 'agent'.
    actor        TEXT NOT NULL DEFAULT '',
    payload      JSONB,
    created_at   TIMESTAMPTZ NOT NULL
);

CREATE INDEX task_events_task_idx ON task_events (task_id, id);

-- Webhook de-duplication inbox: one row per (channel, platform event id).
CREATE TABLE inbound_events (
    channel_type  TEXT NOT NULL,
    event_id      TEXT NOT NULL CHECK (event_id <> ''),
    received_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (channel_type, event_id)
);

-- Serves the retention purge.
CREATE INDEX inbound_events_received_idx ON inbound_events (received_at);

-- Mock CRM: customer quotations. Money is whole New Taiwan dollars.
CREATE TABLE mock_quotes (
    id              TEXT PRIMARY KEY,
    quote_no        TEXT NOT NULL,
    customer_name   TEXT NOT NULL,
    contact_name    TEXT NOT NULL DEFAULT '',
    sales_owner_id  TEXT NOT NULL DEFAULT '',
    sales_owner     TEXT NOT NULL DEFAULT '',
    quote_date      TIMESTAMPTZ NOT NULL,
    valid_until     TIMESTAMPTZ NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('draft', 'sent', 'negotiating', 'won', 'lost')),
    currency        TEXT NOT NULL DEFAULT 'TWD',
    subtotal        BIGINT NOT NULL,
    tax             BIGINT NOT NULL,
    total           BIGINT NOT NULL,
    payment_terms   TEXT NOT NULL DEFAULT '',
    delivery_terms  TEXT NOT NULL DEFAULT '',
    items           JSONB NOT NULL DEFAULT '[]'::jsonb,   -- []domain.QuoteItem
    notes           TEXT NOT NULL DEFAULT ''
);

CREATE INDEX mock_quotes_date_idx ON mock_quotes (quote_date DESC, id);

-- Mock calendar. owner_id deliberately has no foreign key: it stands in for
-- an external calendar system that knows nothing about our directory.
CREATE TABLE mock_meetings (
    id               TEXT PRIMARY KEY,
    owner_id         TEXT NOT NULL CHECK (owner_id <> ''),
    title            TEXT NOT NULL,
    starts_at        TIMESTAMPTZ NOT NULL,
    ends_at          TIMESTAMPTZ NOT NULL,
    attendees        TEXT[] NOT NULL DEFAULT '{}',
    location         TEXT NOT NULL DEFAULT '',
    agenda           TEXT NOT NULL DEFAULT '',
    -- 'seed' rows are owned by the demo seed and replaced on every run.
    source           TEXT NOT NULL CHECK (source IN ('seed', 'agent')),
    task_id          TEXT NOT NULL DEFAULT '',
    idempotency_key  TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (ends_at > starts_at)
);

-- Makes CreateMeeting idempotent under concurrency.
CREATE UNIQUE INDEX mock_meetings_idempotency_uniq ON mock_meetings (idempotency_key) WHERE idempotency_key <> '';
-- ListMeetings by owner and time window.
CREATE INDEX mock_meetings_owner_start_idx ON mock_meetings (owner_id, starts_at);
