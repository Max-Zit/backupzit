-- 0.82: API tokens of single sign-on users stop after some days without a
-- sign-in. The days count from this update at the earliest, so that no
-- token stops at the moment of the update.
INSERT INTO settings(key, value, updated_at) VALUES('sso_token_since', to_jsonb(now()), now()) ON CONFLICT (key) DO NOTHING;
