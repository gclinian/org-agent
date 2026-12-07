-- 0003_durable_inbox_and_conversations: per-recipient delivery tracking of
-- tasks, a durable inbound-event intake and the supervisor conversation log.

-- Tasks: the closing report to the assigner is tracked apart from the whole
-- closure, so retrying the assignee's notice never re-sends the report, and
-- a run of failed deliveries is timed so retries can be bounded.
ALTER TABLE tasks
    ADD COLUMN report_delivered_at    TIMESTAMPTZ,
    ADD COLUMN delivery_failed_since  TIMESTAMPTZ;

-- A task whose closure was already notified has had its report delivered.
UPDATE tasks SET report_delivered_at = closure_notified_at WHERE closure_notified_at IS NOT NULL;

-- Inbound events: the row now holds the event itself (domain.IncomingEvent
-- as JSON) and its processing state, so an accepted webhook survives a crash
-- and is handed out again until it is processed.
ALTER TABLE inbound_events
    ADD COLUMN payload        JSONB,
    ADD COLUMN processed_at   TIMESTAMPTZ,
    -- When the event was last handed out for processing (Record or ClaimStale).
    ADD COLUMN handed_out_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- How often it was handed out: 1 at Record, +1 per ClaimStale.
    ADD COLUMN deliveries     INTEGER NOT NULL DEFAULT 1 CHECK (deliveries >= 1);

-- Rows written before this migration were handled by the previous version
-- and carry no payload: they only keep de-duplicating and are never claimed.
UPDATE inbound_events SET processed_at = received_at, handed_out_at = received_at;

-- ClaimStale: unprocessed events, least recently handed out first. Rows
-- without a payload (written by a replica still on the previous version
-- during a rolling deploy) are handled by that replica and never claimed.
CREATE INDEX inbound_events_pending_idx ON inbound_events (handed_out_at, received_at)
    WHERE processed_at IS NULL AND payload IS NOT NULL;

-- The dialogue between a supervisor and their own agent, so that the answer
-- to a clarifying question is understood on any replica.
CREATE TABLE conversation_turns (
    -- Monotonic insertion order; breaks ties between equal timestamps.
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    employee_id  TEXT NOT NULL REFERENCES employees (id) ON DELETE CASCADE,
    role         TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    content      TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL
);

-- RecentTurns: the latest turns of one employee.
CREATE INDEX conversation_turns_employee_idx ON conversation_turns (employee_id, created_at DESC, id DESC);
