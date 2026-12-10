-- Microsoft Hyper-V Server 2016/2019 ("Hyper-V Server 2019") and Azure Stack
-- HCI report a product name without the word Windows; 058 pinned their
-- operating system family as linux (#158). Correct the pinned family of
-- these agents, so they get the Windows agent package and Windows jobs.
UPDATE agents SET os_family = 'windows'
	WHERE os_family = 'linux' AND (lower(os) LIKE '%hyper-v server%' OR lower(os) LIKE '%azure stack hci%');
