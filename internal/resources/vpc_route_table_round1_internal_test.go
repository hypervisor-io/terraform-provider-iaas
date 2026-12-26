package resources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

func TestVPCRoutingReadFailuresRetainStateExcept404(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"table", "route", "association"} {
		for _, tc := range []struct {
			name, payload string
			status        int
			missing       bool
		}{
			{"missing", `{"success":false,"reason":"not_found"}`, 404, true},
			{"forbidden", `{"success":false,"reason":"insufficient_permissions"}`, 403, false},
			{"unavailable", `{"success":false,"reason":"vpc_route_tables_unavailable"}`, 409, false},
			{"bad_success", `{"success":true}`, 200, false},
			{"missing_table_id", `{"success":true,"route_table":{"routes":[]}}`, 200, false},
			{"missing_row_id", `{"success":true,"route_table":{"id":"t","routes":[{}]}}`, 200, false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.payload))
				}))
				defer server.Close()
				c := client.New(server.URL, "test", time.Second, false)
				var r resource.Resource
				var m any
				switch kind {
				case "table":
					r = &vpcRouteTableResource{client: c}
					m = vpcRouteTableModel{ID: types.StringValue("t"), VPCID: types.StringValue("v"), Name: types.StringValue("Routes")}
				case "route":
					r = &vpcRouteResource{client: c}
					m = vpcRouteModel{ID: types.StringValue("r"), VPCID: types.StringValue("v"), RouteTableID: types.StringValue("t"), TargetID: types.StringNull()}
				default:
					r = &vpcRouteTableAssociationResource{client: c}
					m = vpcRouteTableAssociationModel{ID: types.StringValue("v/s"), VPCID: types.StringValue("v"), SubnetID: types.StringValue("s"), RouteTableID: types.StringValue("t")}
				}
				s := routingSchema(t, r)
				prior := routingState(t, s, m)
				out := resource.ReadResponse{State: prior}
				r.Read(ctx, resource.ReadRequest{State: prior}, &out)
				// A valid table read does not consume the routes collection. For route
				// lookup, every row must be identifiable before declaring absence.
				validTable := kind == "table" && tc.name == "missing_row_id"
				if tc.missing {
					if out.Diagnostics.HasError() || !out.State.Raw.IsNull() {
						t.Fatalf("404 state=%v diagnostics=%v", out.State.Raw, out.Diagnostics)
					}
					return
				}
				if validTable {
					if out.Diagnostics.HasError() {
						t.Fatal(out.Diagnostics)
					}
					return
				}
				if !out.Diagnostics.HasError() || !out.State.Raw.Equal(prior.Raw) {
					t.Fatalf("failure changed state: %v diagnostics=%v", out.State.Raw, out.Diagnostics)
				}
			})
		}
	}
}

func TestVPCRouteTableRefreshExposesUnavailableWithoutLosingDesiredState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"available":false,"route_table":{"id":"t","name":"Routes","is_main":false,"sync_state":"failed","revision":8}}`))
	}))
	defer server.Close()
	r := &vpcRouteTableResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	ctx := context.Background()
	prior := routingState(t, s, vpcRouteTableModel{ID: types.StringValue("t"), VPCID: types.StringValue("v"), Name: types.StringValue("Routes")})
	out := resource.ReadResponse{State: prior}
	r.Read(ctx, resource.ReadRequest{State: prior}, &out)
	if out.Diagnostics.HasError() {
		t.Fatal(out.Diagnostics)
	}
	var m vpcRouteTableModel
	if d := out.State.Get(ctx, &m); d.HasError() {
		t.Fatal(d)
	}
	if m.Available.IsNull() || m.Available.ValueBool() || m.ID.ValueString() != "t" || m.SyncState.ValueString() != "failed" || m.Revision.ValueInt64() != 8 {
		t.Fatalf("lost unavailable desired state: %+v", m)
	}
}

func TestVPCRouteConfigCanonicalDestinationAndTargetValidation(t *testing.T) {
	r := &vpcRouteResource{}
	s := routingSchema(t, r)
	for _, tc := range []struct {
		destination, kind string
		target            types.String
		bad               bool
	}{
		{"0.0.0.0/0", "blackhole", types.StringNull(), false},
		{"192.0.2.0/24", "instance", types.StringValue("instance"), false},
		{"192.0.2.1/24", "blackhole", types.StringNull(), true},
		{"::/0", "blackhole", types.StringNull(), true},
		{"0.0.0.0/00", "blackhole", types.StringNull(), true},
		{"0.0.0.0/0", "unreachable", types.StringNull(), true},
		{"0.0.0.0/0", "natgw", types.StringValue(" \t"), true},
		{"0.0.0.0/0", "blackhole", types.StringValue(""), true},
	} {
		m := vpcRouteModel{VPCID: types.StringValue("v"), RouteTableID: types.StringValue("t"), DestinationCIDR: types.StringValue(tc.destination), TargetType: types.StringValue(tc.kind), TargetID: tc.target}
		p := routingPlan(t, s, m)
		out := resource.ValidateConfigResponse{}
		r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: s, Raw: p.Raw}}, &out)
		if out.Diagnostics.HasError() != tc.bad {
			t.Fatalf("%+v: %v", tc, out.Diagnostics)
		}
	}
	for _, id := range []string{"v/..", "./t", "v/t/..", "v/%2e%2e", " v/t"} {
		if _, ok := vpcRoutingImportParts(id, 2); ok {
			t.Fatalf("unsafe import accepted: %q", id)
		}
	}
}

func TestVPCSubnetMainAssociationRefreshWorksWhenRoutingUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vpc/v/subnet/s/effective-routes" {
			_, _ = w.Write([]byte(`{"success":true,"available":false,"effective_routes":{"route_table_id":"main"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"subnet":{"id":"s","route_table_id":null}}`))
	}))
	defer server.Close()
	r := &vpcSubnetResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	m := routingSubnetModel()
	m.RouteTableID = types.StringValue("main")
	prior := routingState(t, s, m)
	out := resource.ReadResponse{State: prior}
	r.Read(context.Background(), resource.ReadRequest{State: prior}, &out)
	if out.Diagnostics.HasError() {
		t.Fatal(out.Diagnostics)
	}
	var refreshed vpcSubnetModel
	_ = out.State.Get(context.Background(), &refreshed)
	if refreshed.RouteTableID.ValueString() != "main" {
		t.Fatal(refreshed.RouteTableID)
	}
}

func TestVPCRouteTableDisassociation404RequiresVerifiedCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, payload            string
		deleteStatus, readStatus int
		complete                 bool
	}{
		{"subnet_missing", `{"success":false,"reason":"not_found"}`, 404, 404, true},
		{"already_inherited", `{"success":true,"subnet":{"id":"s","vpc_id":"v","route_table_id":null}}`, 404, 200, true},
		{"still_associated_hidden_main_target", `{"success":true,"subnet":{"id":"s","route_table_id":"t"}}`, 404, 200, false},
		{"changed_association", `{"success":true,"subnet":{"id":"s","route_table_id":"other"}}`, 404, 200, false},
		{"read_forbidden", `{"success":false,"reason":"insufficient_permissions"}`, 404, 403, false},
		{"missing_association_field", `{"success":true,"subnet":{"id":"s"}}`, 404, 200, false},
		{"empty_association_id", `{"success":true,"subnet":{"id":"s","route_table_id":""}}`, 404, 200, false},
		{"bad_association_type", `{"success":true,"subnet":{"id":"s","route_table_id":false}}`, 404, 200, false},
		{"missing_subnet_id", `{"success":true,"subnet":{"route_table_id":null}}`, 404, 200, false},
		{"wrong_subnet", `{"success":true,"subnet":{"id":"other","route_table_id":null}}`, 404, 200, false},
		{"wrong_vpc", `{"success":true,"subnet":{"id":"s","vpc_id":"other","route_table_id":null}}`, 404, 200, false},
		{"missing_success", `{"subnet":{"id":"s","route_table_id":null}}`, 404, 200, false},
		{"bare_object", `{"success":true,"id":"s","route_table_id":null}`, 404, 200, false},
		{"null_subnet", `{"success":true,"subnet":null}`, 404, 200, false},
		{"read_invalid_json", `upstream failure`, 404, 200, false},
		{"non404_delete_failure", ``, 403, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deletes, reads := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodDelete {
					deletes++
					if req.URL.Path != "/vpc/v/subnet/s/route-table" {
						t.Error(req.URL.Path)
					}
					w.WriteHeader(tc.deleteStatus)
					_, _ = w.Write([]byte(`{"success":false,"reason":"not_found"}`))
					return
				}
				reads++
				if req.Method != http.MethodGet || req.URL.Path != "/vpc/v/subnet/s" {
					t.Errorf("verification request %s %s", req.Method, req.URL.Path)
				}
				w.WriteHeader(tc.readStatus)
				_, _ = w.Write([]byte(tc.payload))
			}))
			defer server.Close()
			r := &vpcRouteTableAssociationResource{client: client.New(server.URL, "test", time.Second, false)}
			s := routingSchema(t, r)
			prior := routingState(t, s, vpcRouteTableAssociationModel{ID: types.StringValue("v/s"), VPCID: types.StringValue("v"), SubnetID: types.StringValue("s"), RouteTableID: types.StringValue("t")})
			out := resource.DeleteResponse{State: prior}
			r.Delete(context.Background(), resource.DeleteRequest{State: prior}, &out)
			if out.Diagnostics.HasError() == tc.complete {
				t.Fatalf("complete=%v diagnostics=%v", tc.complete, out.Diagnostics)
			}
			if !tc.complete && !out.State.Raw.Equal(prior.Raw) {
				t.Fatalf("failed disassociation lost state: %v", out.State.Raw)
			}
			expectedReads := 1
			if tc.deleteStatus != 404 {
				expectedReads = 0
			}
			if deletes != 1 || reads != expectedReads {
				t.Fatalf("deletes=%d reads=%d", deletes, reads)
			}
		})
	}
}

func TestVPCRouteTableAssociationRead404DoesNotHideExistingSubnet(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		status        int
		missing       bool
	}{
		{"subnet_missing", `{"success":false}`, 404, true},
		{"dangling_table", `{"success":true,"subnet":{"id":"s","route_table_id":"t"}}`, 200, false},
		{"missing_inherited_main_table", `{"success":true,"subnet":{"id":"s","route_table_id":null}}`, 200, false},
		{"uncertain_subnet", `{"success":true}`, 200, false},
		{"subnet_forbidden", `{"success":false}`, 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/vpc/v/subnet/s/effective-routes" {
					w.WriteHeader(404)
					_, _ = w.Write([]byte(`{"success":false,"reason":"not_found"}`))
					return
				}
				if req.URL.Path != "/vpc/v/subnet/s" {
					t.Error(req.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.payload))
			}))
			defer server.Close()
			r := &vpcRouteTableAssociationResource{client: client.New(server.URL, "test", time.Second, false)}
			s := routingSchema(t, r)
			prior := routingState(t, s, vpcRouteTableAssociationModel{ID: types.StringValue("v/s"), VPCID: types.StringValue("v"), SubnetID: types.StringValue("s"), RouteTableID: types.StringValue("t")})
			out := resource.ReadResponse{State: prior}
			r.Read(context.Background(), resource.ReadRequest{State: prior}, &out)
			if tc.missing {
				if out.Diagnostics.HasError() || !out.State.Raw.IsNull() {
					t.Fatal(out.Diagnostics)
				}
				return
			}
			if !out.Diagnostics.HasError() || !out.State.Raw.Equal(prior.Raw) {
				t.Fatalf("existing/uncertain subnet lost state: %v diagnostics=%v", out.State.Raw, out.Diagnostics)
			}
		})
	}
}

func TestVPCRouteRedactedTargetCannotPlanReplacement(t *testing.T) {
	for _, kind := range []string{"natgw", "vpn", "instance", "blackhole"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet {
					t.Fatalf("refresh attempted mutation: %s", req.Method)
				}
				_, _ = w.Write([]byte(`{"success":true,"available":false,"route_table":{"id":"t","routes":[{"id":"r","destination_cidr":"0.0.0.0/0","target_type":"` + kind + `","target_id":null}]}}`))
			}))
			defer server.Close()
			r := &vpcRouteResource{client: client.New(server.URL, "test", time.Second, false)}
			s := routingSchema(t, r)
			target := types.StringValue("known-target")
			if kind == "blackhole" {
				target = types.StringNull()
			}
			prior := routingState(t, s, vpcRouteModel{ID: types.StringValue("r"), VPCID: types.StringValue("v"), RouteTableID: types.StringValue("t"), DestinationCIDR: types.StringValue("0.0.0.0/0"), TargetType: types.StringValue(kind), TargetID: target})
			out := resource.ReadResponse{State: prior}
			r.Read(context.Background(), resource.ReadRequest{State: prior}, &out)
			if kind == "blackhole" {
				if out.Diagnostics.HasError() {
					t.Fatal(out.Diagnostics)
				}
				var state vpcRouteModel
				_ = out.State.Get(context.Background(), &state)
				if !state.TargetID.IsNull() {
					t.Fatal(state.TargetID)
				}
				return
			}
			if out.Diagnostics.HasError() || out.Diagnostics.WarningsCount() != 1 || !out.State.Raw.Equal(prior.Raw) {
				t.Fatalf("null target blocked planning or changed managed route: %v diagnostics=%v", out.State.Raw, out.Diagnostics)
			}
			detail := out.Diagnostics[0].Detail()
			for _, cause := range []string{"deleted", "source check", "view permissions", "without inferring deletion or replacement"} {
				if !strings.Contains(detail, cause) {
					t.Fatalf("warning omitted possible cause or retained-state behavior %q: %s", cause, detail)
				}
			}
		})
	}
}

func TestVPCRouteTargetUUIDCanonicalizationPreservesOnlySameKnownUUID(t *testing.T) {
	upper := "ABCDEFAB-1234-4234-8234-ABCDEFABCDEF"
	lower := "abcdefab-1234-4234-8234-abcdefabcdef"
	other := "abcdefab-1234-4234-8234-000000000000"
	for _, tc := range []struct {
		name     string
		prior    types.String
		api      any
		expected types.String
	}{
		{"same_uuid", types.StringValue(upper), lower, types.StringValue(upper)},
		{"changed_uuid", types.StringValue(upper), other, types.StringValue(other)},
		{"unknown_prior", types.StringUnknown(), lower, types.StringValue(lower)},
		{"null_prior", types.StringNull(), lower, types.StringValue(lower)},
		{"invalid_uuid", types.StringValue("TARGET-ID"), "target-id", types.StringValue("target-id")},
		{"empty_prior", types.StringValue(""), lower, types.StringValue(lower)},
		{"null_blackhole", types.StringNull(), nil, types.StringNull()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := vpcRouteState(map[string]any{"target_id": tc.api}, vpcRouteModel{TargetID: tc.prior})
			if !state.TargetID.Equal(tc.expected) {
				t.Fatalf("target=%v want=%v", state.TargetID, tc.expected)
			}
		})
	}
	for _, payload := range []string{``, `,"target_id":""`, `,"target_id":" \t"`, `,"target_id":false`, `,"target_id":17`, `,"target_id":[]`, `,"target_id":{}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, _ = w.Write([]byte(`{"success":true,"route_table":{"id":"t","routes":[{"id":"r","target_type":"instance"` + payload + `}]}}`))
		}))
		r := &vpcRouteResource{client: client.New(server.URL, "test", time.Second, false)}
		schema := routingSchema(t, r)
		prior := routingState(t, schema, vpcRouteModel{ID: types.StringValue("r"), VPCID: types.StringValue("v"), RouteTableID: types.StringValue("t"), TargetType: types.StringValue("instance"), TargetID: types.StringValue(upper)})
		out := resource.ReadResponse{State: prior}
		r.Read(context.Background(), resource.ReadRequest{State: prior}, &out)
		if !out.Diagnostics.HasError() || !out.State.Raw.Equal(prior.Raw) {
			t.Fatalf("unavailable target changed state: %s %v", payload, out.Diagnostics)
		}
		server.Close()
	}
}
