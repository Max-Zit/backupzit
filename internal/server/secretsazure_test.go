package server_test

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// Azure keys and SAS tokens stored in plaintext by an earlier version are
// encrypted at start like the other secrets.
func TestLegacyAzureSecretsAreEncrypted(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	id, err := e.store.CreateTarget(ctx, server.Target{Name: "az", Kind: "azure", URL: "azure://acct/container", AzureKey: "azure-Key-1", AzureSAS: "sas-Token-2", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE storage_targets SET azure_key='legacy-key', azure_sas='legacy-sas' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := e.store.EncryptExistingSecrets(ctx); err != nil || n != 1 {
		t.Fatalf("migrate: %d %v", n, err)
	}
	var k, sas string
	e.pool.QueryRow(ctx, `SELECT azure_key, azure_sas FROM storage_targets WHERE id=$1`, id).Scan(&k, &sas)
	if !strings.HasPrefix(k, "enc:v1:") || !strings.HasPrefix(sas, "enc:v1:") {
		t.Fatalf("azure secrets still in plaintext: %q %q", k, sas)
	}
	if tg, err := e.store.GetTarget(ctx, id); err != nil || tg.AzureKey != "legacy-key" || tg.AzureSAS != "legacy-sas" {
		t.Fatalf("round trip: %+v %v", tg, err)
	}
}
