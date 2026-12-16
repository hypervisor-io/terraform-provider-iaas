package resources

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

func TestVPCRouteImportNullTargetRefusesIncompleteStateAndRecovers(t *testing.T) {
	for _, kind := range []string{"natgw", "vpn", "instance", "blackhole"} {
		t.Run(kind, func(t *testing.T) {
			target := "null"
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests++
				if req.Method != http.MethodGet || req.URL.Path != "/vpc/v/route-tables/t" {
					t.Errorf("import refresh attempted unexpected request: %s %s", req.Method, req.URL.Path)
				}
				_, _ = fmt.Fprintf(w, `{"success":true,"route_table":{"id":"t","routes":[{"id":"r","destination_cidr":"0.0.0.0/0","target_type":%q,"target_id":%s}]}}`, kind, target)
			}))
			defer server.Close()
			ctx := context.Background()
			r := &vpcRouteResource{client: client.New(server.URL, "test", time.Second, false)}
			s := routingSchema(t, r)
			imported := resource.ImportStateResponse{State: routingNullState(s)}
			r.ImportState(ctx, resource.ImportStateRequest{ID: "v/t/r"}, &imported)
			if imported.Diagnostics.HasError() {
				t.Fatal(imported.Diagnostics)
			}
			out := resource.ReadResponse{State: imported.State}
			r.Read(ctx, resource.ReadRequest{State: imported.State}, &out)
			if kind == "blackhole" {
				if out.Diagnostics.HasError() {
					t.Fatal(out.Diagnostics)
				}
			} else {
				// A first read has no known target to preserve. This must remain an
				// error, as before the warning-only refresh change, rather than
				// accepting partial state and allowing a replacement from redaction.
				if !out.Diagnostics.HasError() || !out.State.Raw.Equal(imported.State.Raw) {
					t.Fatalf("null target accepted incomplete import: %v diagnostics=%v", out.State.Raw, out.Diagnostics)
				}
				target = `"known-target"`
				out = resource.ReadResponse{State: imported.State}
				r.Read(ctx, resource.ReadRequest{State: imported.State}, &out)
				if out.Diagnostics.HasError() {
					t.Fatal(out.Diagnostics)
				}
			}
			var state vpcRouteModel
			if d := out.State.Get(ctx, &state); d.HasError() {
				t.Fatal(d)
			}
			if state.ID.ValueString() != "r" || state.VPCID.ValueString() != "v" || state.RouteTableID.ValueString() != "t" || state.DestinationCIDR.ValueString() != "0.0.0.0/0" || state.TargetType.ValueString() != kind {
				t.Fatalf("incomplete imported state after successful read: %+v", state)
			}
			expectedRequests := 2
			if kind == "blackhole" {
				expectedRequests = 1
				if !state.TargetID.IsNull() {
					t.Fatal(state.TargetID)
				}
			} else if state.TargetID.ValueString() != "known-target" {
				t.Fatal(state.TargetID)
			}
			if requests != expectedRequests {
				t.Fatalf("requests=%d want=%d", requests, expectedRequests)
			}
		})
	}
}
