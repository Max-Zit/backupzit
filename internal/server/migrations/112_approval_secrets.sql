-- 0.85: requests that are decided keep no secrets (approvalWithoutSecrets);
-- those decided before still held them.
UPDATE approvals SET payload = CASE
    WHEN action = 'job.update' THEN payload - 'm365_secret'
    WHEN action IN ('settings.ldap', 'settings.sso') THEN payload - 'sealed'
    WHEN action = 'user.create' THEN payload - 'hash'
    ELSE '{}'::jsonb END
WHERE status <> 'pending'
  AND (action IN ('job.update', 'settings.ldap', 'settings.sso', 'user.create') AND jsonb_typeof(payload) = 'object'
       OR action = 'user.password');
