package panel

import (
	"encoding/json"
	"testing"
)

func TestCommonNodeAuditField(t *testing.T) {
	var cm CommonNode
	if err := json.Unmarshal([]byte(`{"protocol":"vless","audit":{"enable":true,"endpoint":"https://a/ingest","token":"t","interval":30,"max_dests_per_user":20}}`), &cm); err != nil {
		t.Fatal(err)
	}
	if cm.Audit == nil || !cm.Audit.Enable || cm.Audit.Endpoint != "https://a/ingest" || cm.Audit.Token != "t" || cm.Audit.Interval != 30 || cm.Audit.MaxDestsPerUser != 20 {
		t.Fatalf("audit not parsed: %+v", cm.Audit)
	}
	var none CommonNode
	if err := json.Unmarshal([]byte(`{"protocol":"vless"}`), &none); err != nil {
		t.Fatal(err)
	}
	if none.Audit != nil {
		t.Fatal("missing audit should stay nil")
	}
}
