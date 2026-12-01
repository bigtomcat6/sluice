-- Add nullable dispatch observation in place. NULL means the transport call is
-- unknown; existing rows are never rewritten, because a legacy row without
-- direct evidence may not be claimed as not dispatched.
-- stage: request_observation
ALTER TABLE request_records ADD COLUMN dispatch_started INTEGER CHECK(dispatch_started IS NULL OR (typeof(dispatch_started)='integer' AND dispatch_started IN (0,1)));

-- stage: attempt_observation
ALTER TABLE request_attempts ADD COLUMN dispatch_started INTEGER CHECK(dispatch_started IS NULL OR (typeof(dispatch_started)='integer' AND dispatch_started IN (0,1)));
