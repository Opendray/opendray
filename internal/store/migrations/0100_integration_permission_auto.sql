-- 0100_integration_permission_auto
--
-- Adds 'auto' to integrations.permission_mode: Claude Code's auto mode,
-- where a second Claude approves or blocks each tool call and pauses for
-- a human only after repeated blocks. Providers without an equivalent
-- treat it as 'default'. Existing rows keep their mode.

ALTER TABLE integrations DROP CONSTRAINT IF EXISTS integrations_permission_mode_check;
ALTER TABLE integrations ADD CONSTRAINT integrations_permission_mode_check
    CHECK (permission_mode IN ('default', 'bypass', 'auto'));
