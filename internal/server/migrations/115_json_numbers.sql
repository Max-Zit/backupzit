-- 0.86: agents reported lists and statistics as JSON that was stored as it
-- came. A number such as 1e100000 takes a few bytes there and is written out
-- with all its digits, so a row with many of them could not be read any more,
-- nor could the lists it is in. Such values are dropped here without writing
-- them out; the console stores none since (storableJSON). An agent sends its
-- lists again with its next report. The results of runs are looked through in
-- the background after the start (runnumbers.go): a long history takes minutes.
UPDATE agents SET inventory=NULL, inventory_at=NULL WHERE inventory IS NOT NULL AND EXISTS (
    SELECT 1 FROM jsonb_path_query(inventory, 'strict $.** ? (@.type() == "number")') v WHERE abs(v::numeric) > 1e40 OR scale(v::numeric) > 80);
UPDATE agents SET hypervisor=NULL, hypervisor_at=NULL WHERE hypervisor IS NOT NULL AND EXISTS (
    SELECT 1 FROM jsonb_path_query(hypervisor, 'strict $.** ? (@.type() == "number")') v WHERE abs(v::numeric) > 1e40 OR scale(v::numeric) > 80);
UPDATE vmware_hosts SET inventory=NULL, inventory_at=NULL WHERE inventory IS NOT NULL AND EXISTS (
    SELECT 1 FROM jsonb_path_query(inventory, 'strict $.** ? (@.type() == "number")') v WHERE abs(v::numeric) > 1e40 OR scale(v::numeric) > 80);
