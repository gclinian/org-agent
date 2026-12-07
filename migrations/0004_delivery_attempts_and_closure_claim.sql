-- 0004_delivery_attempts_and_closure_claim: count the failed deliveries of a
-- task and let one worker at a time send its closing messages.

-- delivery_failures: failed deliveries of the current run, which began at
-- delivery_failed_since; zero exactly when delivery_failed_since is NULL.
-- Delivery is given up only after it failed for long enough AND often
-- enough. No CHECK ties the two columns together: a replica of the previous
-- release (during a rolling deploy) still sets and clears
-- delivery_failed_since alone, and the new code tolerates such rows.
--
-- closure_claimed_until: set while one worker sends the closing messages of
-- a terminal task, so two workers or replicas never send them at the same
-- time. A claim that is not released expires.
ALTER TABLE tasks
    ADD COLUMN delivery_failures      INTEGER NOT NULL DEFAULT 0 CHECK (delivery_failures >= 0),
    ADD COLUMN closure_claimed_until  TIMESTAMPTZ;

-- A failure run already under way has had at least one failure.
UPDATE tasks SET delivery_failures = 1 WHERE delivery_failed_since IS NOT NULL;

-- ConversationRepository.Purge deletes old turns of every employee.
CREATE INDEX conversation_turns_created_idx ON conversation_turns (created_at);
