package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestVPCRoutingAvailabilitySurvivesReadEnvelopes(t *testing.T) {
	for _, available := range []string{"false", "true"} {
		t.Run(available, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"success":true,"available":` + available + `,"route_tables":[],"route_table":{"id":"t","routes":[]},"effective_routes":{"route_table_id":"t"}}`))
			}))
			defer server.Close()
			c := New(server.URL, "test", time.Second, false)
			list, err := c.ListVPCRouteTablesWithAvailability(context.Background(), "v")
			if err != nil || list.Available == nil || *list.Available != (available == "true") || len(list.RouteTables) != 0 {
				t.Fatalf("list=%+v err=%v", list, err)
			}
			table, err := c.GetVPCRouteTable(context.Background(), "v", "t")
			if err != nil || table["available"] != (available == "true") {
				t.Fatalf("table=%v err=%v", table, err)
			}
			effective, err := c.GetVPCEffectiveRoutes(context.Background(), "v", "s")
			if err != nil || effective["available"] != (available == "true") {
				t.Fatalf("effective=%v err=%v", effective, err)
			}
		})
	}
}

func TestVPCRoutingMalformedReadsAreNeverMissingResources(t *testing.T) {
	for _, payload := range []string{
		`null`, `{}`, `{"success":"true","route_table":{"id":"t"}}`, `{"success":true}`, `{"success":true,"route_table":{}}`,
		`{"success":true,"available":"false","route_table":{"id":"t"}}`,
		`{"success":true,"route_table":{"id":"t","routes":[{}]}}`,
		`{"success":true,"route_table":{"id":"t","routes":[{"id":"wanted"},{}]}}`,
		`{"success":true,"route_table":{"id":"t","routes":[{"id":null}]}}`,
		`{"success":true,"route_table":{"id":"t","routes":[null]}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(payload)) }))
			defer server.Close()
			_, err := New(server.URL, "test", time.Second, false).GetVPCRoute(context.Background(), "v", "t", "wanted")
			if err == nil || IsNotFound(err) {
				t.Fatalf("malformed success must be a hard error, got %v", err)
			}
		})
	}
}

func TestVPCRoutingMissingRouteIsTypedAndTargetsRemainRedacted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"available":false,"route_table":{"id":"t","routes":[{"id":"r","target_id":null}]}}`))
	}))
	defer server.Close()
	c := New(server.URL, "test", time.Second, false)
	row, err := c.GetVPCRoute(context.Background(), "v", "t", "r")
	if err != nil || row["target_id"] != nil {
		t.Fatalf("row=%v err=%v", row, err)
	}
	_, err = c.GetVPCRoute(context.Background(), "v", "t", "missing")
	var api *APIError
	if !errors.As(err, &api) || api.Status != 404 || api.Reason != "not_found" {
		t.Fatalf("missing route: %v", err)
	}
}

func TestVPCRoutingRejectsUnsafeIDsAndInvalidRouteBodiesBeforeHTTP(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; _, _ = w.Write([]byte(`{"success":true}`)) }))
	defer server.Close()
	c := New(server.URL, "test", time.Second, false)
	for _, id := range []string{"", " ", ".", "..", "a/b", "a\\b", "%2e%2e", " v "} {
		if _, err := c.GetVPCRouteTable(context.Background(), id, "t"); err == nil {
			t.Fatal(id)
		}
		if _, err := c.GetVPCRouteTable(context.Background(), "v", id); err == nil {
			t.Fatal(id)
		}
		if _, err := c.GetVPCEffectiveRoutes(context.Background(), "v", id); err == nil {
			t.Fatal(id)
		}
	}
	for _, body := range []map[string]any{
		{"destination_cidr": "10.0.0.1/24", "target_type": "blackhole"},
		{"destination_cidr": "::ffff:10.0.0.0/120", "target_type": "blackhole"},
		{"destination_cidr": "0.0.0.0/00", "target_type": "blackhole"},
		{"destination_cidr": "0.0.0.0/0", "target_type": "blackhole", "target_id": ""},
		{"destination_cidr": "0.0.0.0/0", "target_type": "instance", "target_id": " "},
		{"destination_cidr": "0.0.0.0/0", "target_type": "invalid"},
	} {
		if _, err := c.CreateVPCRoute(context.Background(), "v", "t", body); err == nil {
			t.Fatal(body)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid inputs made %d requests", calls)
	}
}

func TestVPCSubnetInlineRoutingRejectsBlankReferencesBeforeHTTP(t *testing.T) {
	c := New("http://127.0.0.1:1", "test", time.Second, false)
	for _, id := range []string{"", " ", "..", "%2e%2e"} {
		if _, err := c.CreateVPCSubnet(context.Background(), "v", map[string]any{"route_table_id": id}); err == nil {
			t.Fatalf("create accepted %q", id)
		}
		if _, err := c.UpdateVPCSubnet(context.Background(), "v", "s", map[string]any{"route_table_id": id}); err == nil {
			t.Fatalf("update accepted %q", id)
		}
	}
}
