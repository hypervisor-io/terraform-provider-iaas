package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

func routingSubnetModel() vpcSubnetModel {
	return vpcSubnetModel{ID: types.StringValue("s"), VPCID: types.StringValue("v"), Cidr: types.StringValue("10.0.1.0/24"), Type: types.StringValue("private"), Name: types.StringValue("Subnet"), RouteTableID: types.StringNull(), Netmask: types.StringValue("255.255.255.0"), Gateway: types.StringValue("10.0.1.1"), Used: types.Int64Value(0), Free: types.Int64Value(253), UsedPercentage: types.Float64Value(0)}
}

func TestVPCSubnetUnconfiguredRouteTableAllowsStandaloneAssociation(t *testing.T) {
	ctx := context.Background()
	current := any(nil)
	var patches []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "PATCH" {
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			patches = append(patches, body)
			if value, exists := body["route_table_id"]; exists {
				current = value
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "subnet": map[string]any{"id": "s", "route_table_id": current, "name": "Subnet"}})
	}))
	defer server.Close()
	r := &vpcSubnetResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	initial := routingSubnetModel()
	prior := routingState(t, s, initial)
	// The standalone association is applied after the subnet has been created.
	current = "standalone-table"
	read := resource.ReadResponse{State: prior}
	r.Read(ctx, resource.ReadRequest{State: prior}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	var refreshed vpcSubnetModel
	if d := read.State.Get(ctx, &refreshed); d.HasError() {
		t.Fatal(d)
	}
	if !refreshed.RouteTableID.IsNull() {
		t.Fatal("refresh adopted an unmanaged association")
	}
	refreshed.Name = types.StringValue("Renamed")
	out := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{Plan: routingPlan(t, s, refreshed), State: read.State}, &out)
	if out.Diagnostics.HasError() {
		t.Fatal(out.Diagnostics)
	}
	if _, exists := patches[0]["route_table_id"]; exists || current != "standalone-table" {
		t.Fatalf("standalone association was overwritten: %v", patches)
	}
}

func TestVPCSubnetClearingConfiguredRouteTableSendsExplicitNull(t *testing.T) {
	ctx := context.Background()
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = json.NewDecoder(req.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"success":true,"subnet":{"id":"s","route_table_id":null,"name":"Subnet"}}`))
	}))
	defer server.Close()
	r := &vpcSubnetResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	prior := routingSubnetModel()
	prior.RouteTableID = types.StringValue("custom")
	plan := prior
	plan.RouteTableID = types.StringNull()
	out := resource.UpdateResponse{State: routingState(t, s, prior)}
	r.Update(ctx, resource.UpdateRequest{Plan: routingPlan(t, s, plan), State: out.State}, &out)
	if out.Diagnostics.HasError() {
		t.Fatal(out.Diagnostics)
	}
	value, present := body["route_table_id"]
	if !present || value != nil {
		t.Fatalf("clearing must send JSON null: %v", body)
	}
	var state vpcSubnetModel
	_ = out.State.Get(ctx, &state)
	if !state.RouteTableID.IsNull() {
		t.Fatal(state.RouteTableID)
	}
}

func TestVPCSubnetConfiguredMainUUIDResolvesNormalizedNullOnCreateAndRead(t *testing.T) {
	ctx := context.Background()
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/vpc/v/subnet/s/effective-routes" {
			gets++
			_, _ = w.Write([]byte(`{"success":true,"effective_routes":{"route_table_id":"main"}}`))
			return
		}
		if req.Method == "POST" {
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body["route_table_id"] != "main" {
				t.Error(body)
			}
		}
		_, _ = w.Write([]byte(`{"success":true,"subnet":{"id":"s","route_table_id":null}}`))
	}))
	defer server.Close()
	r := &vpcSubnetResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	plan := routingSubnetModel()
	plan.RouteTableID = types.StringValue("main")
	created := resource.CreateResponse{State: routingNullState(s)}
	r.Create(ctx, resource.CreateRequest{Plan: routingPlan(t, s, plan)}, &created)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	read := resource.ReadResponse{State: created.State}
	r.Read(ctx, resource.ReadRequest{State: created.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	var state vpcSubnetModel
	_ = read.State.Get(ctx, &state)
	if state.RouteTableID.ValueString() != "main" || gets != 2 {
		t.Fatalf("state=%v effective reads=%d", state.RouteTableID, gets)
	}
}

func TestVPCSubnetConfiguredRouteTableMissingFromOldAPIIsNotInvented(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"subnet":{"id":"s"}}`))
	}))
	defer server.Close()
	r := &vpcSubnetResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	plan := routingSubnetModel()
	plan.RouteTableID = types.StringValue("custom")
	out := resource.CreateResponse{State: routingNullState(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: routingPlan(t, s, plan)}, &out)
	if !out.Diagnostics.HasError() {
		t.Fatal("older API silently accepted a configured routing field")
	}
	var committed vpcSubnetModel
	if d := out.State.Get(context.Background(), &committed); d.HasError() {
		t.Fatal(d)
	}
	if committed.ID.ValueString() != "s" || !committed.RouteTableID.IsNull() {
		t.Fatalf("committed state lost or invented routing: %+v", committed)
	}
}

// The API can explicitly clear a managed field, while an omitted old-version
// response field preserves state. Null must never become an empty UUID string.
func TestVPCSubnetRouteTableStateNullAndOmission(t *testing.T) {
	prior := routingSubnetModel()
	prior.RouteTableID = types.StringValue("custom")
	if !vpcSubnetStateFromAPI(map[string]any{"route_table_id": nil}, prior).RouteTableID.IsNull() {
		t.Fatal("null not preserved")
	}
	if vpcSubnetStateFromAPI(map[string]any{}, prior).RouteTableID.ValueString() != "custom" {
		t.Fatal("omitted field erased prior value")
	}
}

func TestVPCSubnetRoutingOnlyUpdateOmitsUnknownOptionalComputedName(t *testing.T) {
	for _, clear := range []bool{false, true} {
		t.Run(map[bool]string{false: "attach", true: "clear"}[clear], func(t *testing.T) {
			ctx := context.Background()
			var body map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				_ = json.NewDecoder(req.Body).Decode(&body)
				value := any("custom")
				if clear {
					value = nil
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "subnet": map[string]any{"id": "s", "name": "Subnet", "route_table_id": value}})
			}))
			defer server.Close()
			r := &vpcSubnetResource{client: client.New(server.URL, "test", time.Second, false)}
			s := routingSchema(t, r)
			prior := routingSubnetModel()
			plan := prior
			plan.Name = types.StringUnknown()
			if clear {
				prior.RouteTableID = types.StringValue("custom")
				plan.RouteTableID = types.StringNull()
			} else {
				plan.RouteTableID = types.StringValue("custom")
			}
			out := resource.UpdateResponse{State: routingState(t, s, prior)}
			r.Update(ctx, resource.UpdateRequest{Plan: routingPlan(t, s, plan), State: out.State}, &out)
			if out.Diagnostics.HasError() {
				t.Fatal(out.Diagnostics)
			}
			if _, exists := body["name"]; exists {
				t.Fatalf("unknown name sent: %v", body)
			}
			value, present := body["route_table_id"]
			if !present || (clear && value != nil) || (!clear && value != "custom") {
				t.Fatalf("incorrect routing mutation: %v", body)
			}
		})
	}
}

func TestVPCSubnetCommittedIDSurvivesEffectiveRouteLookupFailure(t *testing.T) {
	for _, status := range []int{403, 504} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			count := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == "POST" {
					count++
					_, _ = w.Write([]byte(`{"success":true,"subnet":{"id":"committed","route_table_id":null,"name":"Subnet"}}`))
					return
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"success":false,"message":"Effective routes unavailable"}`))
			}))
			defer server.Close()
			r := &vpcSubnetResource{client: client.New(server.URL, "test", time.Millisecond*100, false)}
			s := routingSchema(t, r)
			plan := routingSubnetModel()
			plan.RouteTableID = types.StringValue("main")
			out := resource.CreateResponse{State: routingNullState(s)}
			r.Create(context.Background(), resource.CreateRequest{Plan: routingPlan(t, s, plan)}, &out)
			if !out.Diagnostics.HasError() {
				t.Fatal("lookup failure not reported")
			}
			var state vpcSubnetModel
			if d := out.State.Get(context.Background(), &state); d.HasError() {
				t.Fatal(d)
			}
			if state.ID.ValueString() != "committed" || count != 1 {
				t.Fatalf("committed subnet lost: state=%v createCalls=%d", state.ID, count)
			}
		})
	}
}
