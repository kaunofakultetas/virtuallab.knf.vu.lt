-- Migration 005: idle stop.

-- Why the VM was last stopped, when the lab stopped it rather than a person
-- (src/idle.ts): shown to its owner. Any start, stop or reboot clears it.
ALTER TABLE instances ADD COLUMN stopped_reason TEXT;
