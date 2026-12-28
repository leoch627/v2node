package panel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-resty/resty/v2"
)

func TestGetUserAlive(t *testing.T) {
	status, body := 200, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &Client{client: resty.New().SetBaseURL(srv.URL)}
	get := func(s int, b string) *AliveMap {
		t.Helper()
		status, body = s, b
		m, err := c.GetUserAlive(context.Background())
		if err != nil || m == nil {
			t.Fatal(m, err)
		}
		return m
	}
	if m := get(200, `{"alive":{"7":2}}`); m.Alive[7] != 2 || m.NetLimit || m.Allow != nil {
		t.Errorf("old panel: %+v", m)
	}
	m := get(200, `{"alive":{},"net_limit":true,"allow":{"7":{"4":["1.2.3.0/24"],"6":["2001:db8::/64"]}}}`)
	if !m.NetLimit || m.Allow[7]["4"][0] != "1.2.3.0/24" || m.Allow[7]["6"][0] != "2001:db8::/64" {
		t.Errorf("net limit: %+v", m)
	}
	for _, m := range []*AliveMap{get(500, `{"alive":{"7":2}}`), get(200, `{"alive":{"7":2},"net_limit":true,"allow":"x"}`)} {
		if len(m.Alive) != 0 || m.NetLimit || len(m.Allow) != 0 {
			t.Errorf("failure must not limit anyone: %+v", m)
		}
	}
}
