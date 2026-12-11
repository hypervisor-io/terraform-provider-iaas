package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAdminChangeInstanceResources(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/instance/inst-1/resources" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"success":true,"data":{"ram":4096,"cpu_cores":2,"pending_restart":true}}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)

	item, err := c.AdminChangeInstanceResources(context.Background(), "inst-1", map[string]int64{"ram": 4096}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotBody) != 1 || gotBody["ram"] != float64(4096) {
		t.Errorf("only the given field is sent, got %v", gotBody)
	}
	if item["pending_restart"] != true || item["ram"] != float64(4096) {
		t.Errorf("item = %v", item)
	}
	if _, err := c.AdminChangeInstanceResources(context.Background(), "", map[string]int64{"ram": 1}, ""); err == nil {
		t.Error("empty id must fail")
	}
	if _, err := c.AdminChangeInstanceResources(context.Background(), "inst-1", nil, ""); err == nil {
		t.Error("no field must fail")
	}
}
