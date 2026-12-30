-- 0.86: the SSH host key an ESXi host presented while none was confirmed;
-- it is shown for confirmation and used only after that.
ALTER TABLE vmware_hosts ADD COLUMN ssh_key_seen TEXT NOT NULL DEFAULT '';
