-- Jobs for several agents go by facts an agent cannot change later by
-- claiming something else (0.71 X1): the operating system family it reported
-- first, and the Hyper-V failover cluster it is trusted as a node of (listed
-- by a trusted node of that cluster, or confirmed by an administrator).
-- Agents keep what they report now, so they stay in their jobs.
ALTER TABLE agents ADD COLUMN os_family TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN hv_cluster_ok TEXT NOT NULL DEFAULT '';
UPDATE agents SET os_family = CASE
	WHEN os = '' THEN ''
	WHEN lower(os) LIKE '%windows%' THEN 'windows'
	WHEN lower(os) LIKE '%darwin%' OR lower(os) LIKE '%macos%' OR lower(os) LIKE '%mac os%' THEN 'macos'
	ELSE 'linux' END;
UPDATE agents SET hv_cluster_ok = COALESCE(hypervisor->>'cluster_name', '')
	WHERE hypervisor IS NOT NULL AND jsonb_typeof(hypervisor) = 'object' AND hypervisor->>'platform' = 'hyperv';
