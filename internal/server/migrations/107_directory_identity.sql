-- 0.84: who a directory (LDAP) or single sign-on account belongs to, as the
-- directory itself identifies the person (objectGUID, entryUUID, the
-- provider's subject): the name typed at the sign-in can have several
-- spellings. '' = not known yet, filled in at the next sign-in.
ALTER TABLE users ADD COLUMN directory_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX users_directory_id ON users (source, directory_id) WHERE directory_id <> '';
-- Directory users sign in once more, so that their accounts are linked.
DELETE FROM sessions WHERE user_id IN (SELECT id FROM users WHERE source = 'ldap');
-- When somebody else last set the password of a local account, and who.
ALTER TABLE users ADD COLUMN password_reset_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN password_reset_by TEXT NOT NULL DEFAULT '';
-- When the account itself changed it after that.
ALTER TABLE users ADD COLUMN password_own_at TIMESTAMPTZ;
