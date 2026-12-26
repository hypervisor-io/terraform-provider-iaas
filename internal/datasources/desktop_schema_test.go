package datasources

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Desktop data sources (Beta): schema validity and row mapping, in the style of
// the sandbox-volumes and webhook unit tests.

func TestDesktopSchemasAreValid(t *testing.T) {
	cases := []struct {
		name     string
		source   datasource.DataSource
		optional []string
	}{
		{"iaas_desktop", NewDesktopDataSource(), nil},
		{"iaas_desktops", NewDesktopsDataSource(), []string{"search", "state", "desktop_user_id", "project_id"}},
		{"iaas_desktop_users", NewDesktopUsersDataSource(), []string{"search", "status", "totp"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp datasource.SchemaResponse
			tc.source.Schema(context.Background(), datasource.SchemaRequest{}, &resp)
			if diags := resp.Schema.ValidateImplementation(context.Background()); diags.HasError() {
				t.Fatalf("schema: %v", diags)
			}
			for _, k := range tc.optional {
				if !resp.Schema.Attributes[k].IsOptional() {
					t.Errorf("%s must be an optional filter", k)
				}
			}
		})
	}
}

func TestDesktopRowsToListMapsFieldsAndKeepsNulls(t *testing.T) {
	rows := []map[string]any{
		{"id": "d1", "instance_id": "i1", "name": "Office PC", "hostname": "office-pc", "state": "ready", "reachable": true, "in_use": false, "user": "anna", "last_connected_at": "2026-12-26T10:00:00+00:00"},
		{"id": "d2", "instance_id": "i2", "name": "Dev PC", "hostname": "dev-pc", "state": "preparing", "reachable": false, "in_use": false, "user": nil, "last_connected_at": nil},
	}
	list, diags := rowsToList(rows, desktopRowAttrTypes, desktopRowToValues)
	if diags.HasError() {
		t.Fatalf("rowsToList: %v", diags)
	}
	if len(list.Elements()) != 2 {
		t.Fatalf("desktops = %v; want two", list)
	}
	first := list.Elements()[0].(types.Object).Attributes()
	if first["user"].(types.String).ValueString() != "anna" || !first["reachable"].(types.Bool).ValueBool() {
		t.Fatalf("first = %v", first)
	}
	second := list.Elements()[1].(types.Object).Attributes()
	if !second["user"].(types.String).IsNull() || !second["last_connected_at"].(types.String).IsNull() {
		t.Fatalf("second = %v; want null user and last_connected_at", second)
	}
}

func TestDesktopUserRowsToListMapsFields(t *testing.T) {
	rows := []map[string]any{
		{"id": "u1", "username": "anna", "display_name": "Anna", "desktops": 1.0, "last_login_at": "2026-12-26T10:00:00+00:00", "totp": true, "enabled": true, "can_manage": true},
		{"id": "u2", "username": "bob", "display_name": nil, "desktops": 0.0, "last_login_at": nil, "totp": false, "enabled": false, "can_manage": false},
	}
	list, diags := rowsToList(rows, desktopUserRowAttrTypes, desktopUserRowToValues)
	if diags.HasError() {
		t.Fatalf("rowsToList: %v", diags)
	}
	first := list.Elements()[0].(types.Object).Attributes()
	if first["desktops"].(types.Int64).ValueInt64() != 1 || !first["totp"].(types.Bool).ValueBool() {
		t.Fatalf("first = %v", first)
	}
	second := list.Elements()[1].(types.Object).Attributes()
	if !second["display_name"].(types.String).IsNull() || !second["last_login_at"].(types.String).IsNull() {
		t.Fatalf("second = %v; want null display_name and last_login_at", second)
	}
	if second["desktops"].(types.Int64).ValueInt64() != 0 {
		t.Fatalf("second desktops = %v; want 0", second["desktops"])
	}
}

func TestDesktopRowsToListEmpty(t *testing.T) {
	list, diags := rowsToList(nil, desktopRowAttrTypes, desktopRowToValues)
	if diags.HasError() {
		t.Fatalf("rowsToList: %v", diags)
	}
	if len(list.Elements()) != 0 {
		t.Fatalf("desktops = %v; want empty", list)
	}
}
