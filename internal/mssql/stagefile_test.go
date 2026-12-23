package mssql

import "testing"

func TestStageFile(t *testing.T) {
	used := map[string]bool{}
	for _, c := range [][2]string{{"shop?prod", "shop_prod.bak"}, {"shop_prod", "shop_prod-2.bak"}, {"Shop:Prod", "Shop_Prod-3.bak"}, {"other", "other.bak"}} {
		if got := stageFile(c[0], ".bak", used); got != c[1] {
			t.Errorf("%s: %s, want %s", c[0], got, c[1])
		}
	}
}
