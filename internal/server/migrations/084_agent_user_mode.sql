-- Linux agents run without root (user mode, #161): the agent reports it with
-- every poll (agents 0.76 and newer); the console then gives it only what it
-- can run without root and no automatic updates.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS user_mode BOOLEAN NOT NULL DEFAULT false;
