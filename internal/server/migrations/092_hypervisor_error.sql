-- 0.80: why an agent could not read its hypervisor's VM list (#197), shown on
-- the Agents page. Empty: no problem, or an agent that does not report it.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS hypervisor_error TEXT NOT NULL DEFAULT '';
