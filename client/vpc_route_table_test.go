package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestVPCRoutingContracts(t *testing.T) {
	tests := []struct {
		name, method, path, response string
		call                         func(*Client) error
	}{
		{"list", "GET", "/api/vpc/v/route-tables", `{"success":true,"route_tables":[{"id":"table"}]}`, func(c *Client) error {
			rows, e := c.ListVPCRouteTables(context.Background(), "v")
			if e == nil && (len(rows) != 1 || rows[0]["id"] != "table") {
				t.Error(rows)
			}
			return e
		}},
		{"create", "POST", "/api/vpc/v/route-tables", `{"success":true,"route_table":{"id":"table"}}`, func(c *Client) error {
			_, e := c.CreateVPCRouteTable(context.Background(), "v", map[string]any{"name": "Routes"})
			return e
		}},
		{"show", "GET", "/api/vpc/v/route-tables/table", `{"success":true,"route_table":{"id":"table","routes":[]}}`, func(c *Client) error { _, e := c.GetVPCRouteTable(context.Background(), "v", "table"); return e }},
		{"update", "PATCH", "/api/vpc/v/route-tables/table", `{"success":true,"route_table":{"id":"table"}}`, func(c *Client) error {
			_, e := c.UpdateVPCRouteTable(context.Background(), "v", "table", map[string]any{"name": "Changed"})
			return e
		}},
		{"delete", "DELETE", "/api/vpc/v/route-tables/table", `{"success":true}`, func(c *Client) error { return c.DeleteVPCRouteTable(context.Background(), "v", "table") }},
		{"add_route", "POST", "/api/vpc/v/route-tables/table/routes", `{"success":true,"route":{"id":"route","target_id":null}}`, func(c *Client) error {
			_, e := c.CreateVPCRoute(context.Background(), "v", "table", map[string]any{"destination_cidr": "0.0.0.0/0", "target_type": "blackhole"})
			return e
		}},
		{"delete_route", "DELETE", "/api/vpc/v/route-tables/table/routes/route", `{"success":true}`, func(c *Client) error { return c.DeleteVPCRoute(context.Background(), "v", "table", "route") }},
		{"associate", "PUT", "/api/vpc/v/route-tables/table/subnets/subnet", `{"success":true,"subnet":{"id":"subnet","route_table_id":null}}`, func(c *Client) error {
			_, e := c.AssociateVPCRouteTable(context.Background(), "v", "table", "subnet")
			return e
		}},
		{"disassociate", "DELETE", "/api/vpc/v/subnet/subnet/route-table", `{"success":true,"subnet":{"id":"subnet","route_table_id":null}}`, func(c *Client) error {
			row, e := c.DisassociateVPCRouteTable(context.Background(), "v", "subnet")
			if e == nil && row["route_table_id"] != nil {
				t.Error(row)
			}
			return e
		}},
		{"effective", "GET", "/api/vpc/v/subnet/subnet/effective-routes", `{"success":true,"effective_routes":{"subnet_id":"subnet","route_table_id":"main","routes":[]}}`, func(c *Client) error { _, e := c.GetVPCEffectiveRoutes(context.Background(), "v", "subnet"); return e }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count++
				if r.Method != tc.method || r.URL.Path != tc.path {
					t.Errorf("request %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.response))
			}))
			defer server.Close()
			if err := tc.call(New(server.URL+"/api", "test", time.Second, false)); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("requests=%d", count)
			}
		})
	}
}

func TestVPCRouteReadUsesParentAndReturnsTypedMissing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vpc/v/route-tables/t" {
			t.Error(r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"success":true,"route_table":{"id":"t","routes":[{"id":"r","target_id":null}]}}`))
	}))
	defer server.Close()
	c := New(server.URL, "test", time.Second, false)
	row, err := c.GetVPCRoute(context.Background(), "v", "t", "r")
	if err != nil || row["id"] != "r" {
		t.Fatalf("row=%v err=%v", row, err)
	}
	_, err = c.GetVPCRoute(context.Background(), "v", "t", "missing")
	if !IsNotFound(err) {
		t.Fatal(err)
	}
}

func TestVPCRoutingTypedErrorsAndNonReplayCreate(t *testing.T) {
	for _, status := range []int{404, 409, 422, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			count := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count++
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "reason": "route_target_not_attached", "message": "Rejected"})
			}))
			defer server.Close()
			_, err := New(server.URL, "test", time.Second, false).CreateVPCRouteTable(context.Background(), "v", map[string]any{"name": "x"})
			var api *APIError
			if !errors.As(err, &api) || api.Status != status || api.Reason != "route_target_not_attached" || count != 1 {
				t.Fatalf("calls=%d err=%v", count, err)
			}
		})
	}
}

func TestVPCRoutingEmptyParentAndMalformedListRefused(t *testing.T) {
	c := New("http://127.0.0.1:1", "test", time.Second, false)
	if _, err := c.GetVPCRouteTable(context.Background(), "", "t"); err == nil {
		t.Fatal("empty parent accepted")
	}
	if _, err := c.AssociateVPCRouteTable(context.Background(), "v", "t", ""); err == nil {
		t.Fatal("empty subnet accepted")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"route_tables":{}}`))
	}))
	defer server.Close()
	if _, err := New(server.URL, "test", time.Second, false).ListVPCRouteTables(context.Background(), "v"); err == nil {
		t.Fatal("malformed named list accepted")
	}
}
