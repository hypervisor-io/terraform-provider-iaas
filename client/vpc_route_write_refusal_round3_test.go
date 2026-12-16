package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestVPCRoutingEveryWritePreservesGatewayProofRefusal(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		call func(*Client) error
	}{
		{"create_table", func(c *Client) error {
			_, e := c.CreateVPCRouteTable(ctx, "v", map[string]any{"name": "Routes"})
			return e
		}},
		{"rename_table", func(c *Client) error {
			_, e := c.UpdateVPCRouteTable(ctx, "v", "t", map[string]any{"name": "Routes"})
			return e
		}},
		{"delete_table", func(c *Client) error { return c.DeleteVPCRouteTable(ctx, "v", "t") }},
		{"create_route", func(c *Client) error {
			_, e := c.CreateVPCRoute(ctx, "v", "t", map[string]any{"destination_cidr": "0.0.0.0/0", "target_type": "blackhole"})
			return e
		}},
		{"delete_route", func(c *Client) error { return c.DeleteVPCRoute(ctx, "v", "t", "r") }},
		{"associate", func(c *Client) error { _, e := c.AssociateVPCRouteTable(ctx, "v", "t", "s"); return e }},
		{"disassociate", func(c *Client) error { _, e := c.DisassociateVPCRouteTable(ctx, "v", "s"); return e }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"success":false,"reason":"vpc_route_tables_unavailable","message":"Custom routing is currently unavailable for this VPC."}`))
			}))
			defer server.Close()
			err := tc.call(New(server.URL, "test", time.Second, false))
			var api *APIError
			if !errors.As(err, &api) || api.Status != http.StatusConflict || api.Reason != ReasonVPCRouteTablesUnavailable || IsNotFound(err) || calls != 1 {
				t.Fatalf("lost refusal, treated it as missing, or replayed: calls=%d err=%v", calls, err)
			}
		})
	}
}
