-- 0101_claude_permission_mode
--
-- Claude's provider config replaced the bypassPermissions boolean with a
-- permissionMode select (v2.21.0). Rows saved before that still carry
-- only the boolean. The spawn path maps it at runtime, but the settings
-- forms read permissionMode directly: the web select showed blank, and
-- the mobile form seeded the schema default ("auto") and saved it,
-- silently turning a bypass box into auto mode.
--
-- Rewrite the boolean into an explicit permissionMode so every surface
-- sees the real setting. bypassPermissions=true becomes
-- "bypassPermissions". false is dropped, which leaves Claude's own
-- default (auto), the same behaviour the boolean gave. Rows that already
-- have permissionMode keep it. Idempotent.

UPDATE providers
SET config = CASE
        WHEN (config->>'bypassPermissions')::boolean
            THEN (config - 'bypassPermissions') || '{"permissionMode": "bypassPermissions"}'::jsonb
        ELSE config - 'bypassPermissions'
    END,
    updated_at = NOW()
WHERE id = 'claude'
  AND config ? 'bypassPermissions'
  AND NOT config ? 'permissionMode';

-- A row with both keys: permissionMode wins, drop the stale boolean.
UPDATE providers
SET config = config - 'bypassPermissions',
    updated_at = NOW()
WHERE id = 'claude'
  AND config ? 'bypassPermissions'
  AND config ? 'permissionMode';
