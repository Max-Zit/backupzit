package pve

import "testing"

func TestIsReplicaOf(t *testing.T) {
	conf := "description: " + replicaMarker(1000) + " (web), updated from the backup\nmemory: 2048\n"
	if !isReplicaOf(conf, 1000) || isReplicaOf(conf, 100) || isReplicaOf(conf, 10) || isReplicaOf("memory: 2048\n", 100) {
		t.Error("the replica of guest 1000 is that guest's only")
	}
	if !isReplicaOf("#"+replicaMarker(100), 100) || !isReplicaOf(conf+replicaMarker(100)+"\n", 100) {
		t.Error("replica of guest 100 not recognized")
	}
}
