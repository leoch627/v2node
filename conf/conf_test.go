package conf

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAuditConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	_ = os.WriteFile(p, []byte(`{
		"Log": {"Level": "info"},
		"Nodes": [{"ApiHost": "https://a", "NodeID": 1, "ApiKey": "k"}],
		"Audit": {"Enable": true, "Endpoint": "https://analyzer/api/ingest/node", "Token": "t", "Interval": 30, "MaxDestsPerUser": 20}
	}`), 0o644)
	c := New()
	if err := c.LoadFromPath(p); err != nil {
		t.Fatal(err)
	}
	a := c.Audit
	if a == nil || !a.Enable || a.Endpoint != "https://analyzer/api/ingest/node" || a.Token != "t" || a.Interval != 30 || a.MaxDestsPerUser != 20 {
		t.Fatalf("bad audit config: %+v", a)
	}

	p2 := filepath.Join(dir, "config2.json")
	_ = os.WriteFile(p2, []byte(`{"Nodes": [{"ApiHost": "https://a", "NodeID": 1, "ApiKey": "k"}]}`), 0o644)
	c2 := New()
	if err := c2.LoadFromPath(p2); err != nil {
		t.Fatal(err)
	}
	if c2.Audit != nil {
		t.Fatal("audit should be nil when not configured")
	}
}
