package mssql

import (
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestIsSystem(t *testing.T) {
	for _, name := range []string{"master", "Master", "MODEL", "msdb"} {
		if !IsSystem(name) {
			t.Errorf("%s is a system database", name)
		}
	}
	for _, name := range []string{"shop", "tempdb2", ""} {
		if IsSystem(name) {
			t.Errorf("%s is not a system database", name)
		}
	}
}

func TestFindDB(t *testing.T) {
	sn := &repo.Snapshot{SQL: &repo.SQLBackup{Databases: []repo.SQLDatabase{
		{Name: "Shop"}, {Name: "hr"},
	}}}
	if db := findDB(sn, "shop"); db == nil || db.Name != "Shop" {
		t.Errorf("case-insensitive: %+v", db)
	}
	if db := findDB(sn, "hr"); db == nil {
		t.Error("exact name not found")
	}
	if db := findDB(sn, "nope"); db != nil {
		t.Errorf("an unknown database: %+v", db)
	}
	if db := findDB(nil, "shop"); db != nil || findDB(&repo.Snapshot{}, "shop") != nil {
		t.Error("snapshots without SQL have no databases")
	}
}
