-- 0005_inbox_processing_claim: remember which copy of an inbound event a
-- worker started on, and when, so a copy is refused only while another copy
-- is actually being handled (EventInbox.StartProcessing).

-- started_delivery: the delivery number of the copy that started last.
-- started_at: when it started. Both are NULL when no copy has started, or
-- after the started copy gave the event up (StopProcessing). Rows written by
-- a replica still on the previous release (during a rolling deploy) never
-- carry a start mark, which reads as "nobody started"; that release does not
-- touch these columns, so the CHECK cannot break it.
ALTER TABLE inbound_events
    ADD COLUMN started_delivery  INTEGER,
    ADD COLUMN started_at        TIMESTAMPTZ,
    ADD CONSTRAINT inbound_events_start_mark_check CHECK ((started_delivery IS NULL) = (started_at IS NULL));
