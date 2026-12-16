package datasources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

func TestLocationLegacyDisplayNameCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, selector, lookup, wantID, wantError string
		wantWarning                               bool
	}{
		{name: "legacy_display_name", selector: "New York", wantID: "id-new-york", wantWarning: true},
		{name: "legacy_ambiguous_display_name", selector: "Shared", wantError: "multiple location match"},
		{name: "display_fallback_is_exact", selector: "new york", wantError: "no location matching"},
		{name: "slug_conflicts_with_display_name", selector: "nyc", wantError: "multiple location match"},
		{name: "id_conflicts_with_display_name", selector: "ID-NEW-YORK", wantError: "multiple location match"},
		{name: "unique_id_has_no_warning", selector: "ID-UNIQUE", wantID: "id-unique"},
		{name: "unique_slug_has_no_warning", selector: "unique-slug", wantID: "id-unique"},
		{name: "same_row_slug_and_display_name_has_no_warning", selector: "same-row", wantID: "id-same-row"},
		{name: "explicit_name_has_no_warning", lookup: "New York", wantID: "id-new-york"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/cloud-service/locations" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
					map[string]any{"id": "id-new-york", "slug": "nyc", "display_name": "New York"},
					map[string]any{"id": "decoy", "slug": "other", "display_name": "nyc"},
					map[string]any{"id": "id-decoy", "slug": "third", "display_name": "ID-NEW-YORK"},
					map[string]any{"id": "shared-one", "display_name": "Shared"},
					map[string]any{"id": "shared-two", "display_name": "Shared"},
					map[string]any{"id": "id-unique", "slug": "unique-slug", "display_name": "Unique Location"},
					map[string]any{"id": "id-same-row", "slug": "same-row", "display_name": "same-row"},
				}})
			}))
			defer srv.Close()
			ctx := context.Background()
			d := &locationDataSource{client: client.New(srv.URL, "test-token", time.Second, false)}
			var sr datasource.SchemaResponse
			d.Schema(ctx, datasource.SchemaRequest{}, &sr)
			cfg := locationModel{Name: types.StringNull(), LookupName: types.StringNull()}
			if tc.selector != "" {
				cfg.Name = types.StringValue(tc.selector)
			}
			if tc.lookup != "" {
				cfg.LookupName = types.StringValue(tc.lookup)
			}
			state := tfsdk.State{Schema: sr.Schema}
			if diags := state.Set(ctx, &cfg); diags.HasError() {
				t.Fatal(diags)
			}
			resp := datasource.ReadResponse{State: tfsdk.State{Schema: sr.Schema}}
			d.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: state.Raw}}, &resp)
			if tc.wantError != "" {
				if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), tc.wantError) {
					t.Fatalf("diagnostics = %v", resp.Diagnostics)
				}
				return
			}
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			var got locationModel
			if diags := resp.State.Get(ctx, &got); diags.HasError() {
				t.Fatal(diags)
			}
			if got.ID.ValueString() != tc.wantID {
				t.Fatalf("id = %s, want %s", got.ID, tc.wantID)
			}
			warnings := resp.Diagnostics.Warnings()
			if (len(warnings) > 0) != tc.wantWarning {
				t.Fatalf("warnings = %v, wantWarning = %v", warnings, tc.wantWarning)
			}
			if tc.wantWarning {
				if len(warnings) != 1 || !strings.Contains(strings.ToLower(warnings[0].Summary()), "deprecated") {
					t.Fatalf("warnings = %v", warnings)
				}
				for _, hint := range []string{"id", "slug", "lookup_name"} {
					if !strings.Contains(warnings[0].Detail(), hint) {
						t.Errorf("warning missing %q: %s", hint, warnings[0].Detail())
					}
				}
			}
		})
	}
}
