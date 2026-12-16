package datasources_test

import (
	"net/http"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

// TestUnitLocation_lookup - mock-backed data-source proof.
//
// data "iaas_location" "t" { name = "nyc" } reads GET
// /cloud-service/locations (paginator), matches the SLUG name, and exposes the
// computed id/display_name/country.
func TestUnitLocation_lookup(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.Handle("GET", "/cloud-service/locations", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"current_page": 1,
			"data": []any{
				map[string]any{"id": "loc-nyc", "name": "New York City", "slug": "nyc", "display_name": "New York", "country": "US"},
				map[string]any{"id": "loc-lon", "name": "lon", "display_name": "London", "country": "GB"},
			},
			"total": 2,
		})
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_location" "t" {
  name = "nyc"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.iaas_location.t", "id", "loc-nyc"),
					resource.TestCheckResourceAttr("data.iaas_location.t", "slug", "nyc"),
					resource.TestCheckResourceAttr("data.iaas_location.t", "display_name", "New York"),
					resource.TestCheckResourceAttr("data.iaas_location.t", "country", "US"),
				),
			},
		},
	})
}

// TestUnitLocation_matchByDisplayName explicitly selects display_name using lookup_name.
func TestUnitLocation_matchByDisplayName(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.Handle("GET", "/cloud-service/locations", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"data": []any{
				map[string]any{"id": "loc-nyc", "name": "nyc", "display_name": "New York", "country": "US"},
			},
		})
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_location" "t" {
  lookup_name = "New York"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check:  resource.TestCheckResourceAttr("data.iaas_location.t", "id", "loc-nyc"),
			},
		},
	})
}

// TestUnitLocation_selectors separates UUID/slug references from human names,
// including catalogs whose names and slugs collide across different rows.
func TestUnitLocation_selectors(t *testing.T) {
	cases := []struct{ name, config, wantID, wantError string }{
		{"slug_ignores_other_name", `name = "london"`, "loc-a", ""},
		{"explicit_name_ignores_other_slug", `lookup_name = "london"`, "loc-b", ""},
		{"uuid_ignores_other_name", `name = "loc-a"`, "loc-a", ""},
		{"legacy_display_name", `name = "London City"`, "loc-a", ""},
		{"no_implicit_slug", `lookup_name = "lon-slug"`, "", "no location matching"},
		{"duplicate_slug", `name = "duplicate"`, "", "multiple .* match"},
		{"duplicate_id", `name = "loc-duplicate"`, "", "multiple .* match"},
		{"ambiguous_explicit_name", `lookup_name = "shared"`, "", "multiple .* match"},
		{"both_selectors", "name = \"london\"\nlookup_name = \"london\"", "", "Set exactly one"},
		{"neither_selector", "", "", "Set exactly one"},
		{"empty_selector", `name = ""`, "", "Set exactly one"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ensureTFBinary(t)
			srv := acctest.NewMockServer(t)
			srv.Handle("GET", "/cloud-service/locations", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusOK, map[string]any{"data": []any{
					map[string]any{"id": "loc-a", "slug": "london", "name": "a", "display_name": "London City"},
					map[string]any{"id": "loc-b", "slug": "lon-slug", "name": "london", "display_name": "London Borough"},
					map[string]any{"id": "loc-internal", "name": "loc-a", "display_name": "Other Place"},
					map[string]any{"id": "loc-c", "slug": "duplicate", "name": "shared"},
					map[string]any{"id": "loc-d", "slug": "duplicate", "display_name": "shared"},
					map[string]any{"id": "loc-duplicate", "slug": "unique-one"},
					map[string]any{"id": "loc-duplicate", "slug": "unique-two"},
				}})
			})
			step := resource.TestStep{Config: acctest.ProviderConfig(srv.Endpoint()) + "\ndata \"iaas_location\" \"t\" {\n" + tc.config + "\n}\n"}
			if tc.wantError != "" {
				step.ExpectError = regexp.MustCompile(tc.wantError)
			} else {
				step.Check = resource.TestCheckResourceAttr("data.iaas_location.t", "id", tc.wantID)
			}
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: acctest.Factories, Steps: []resource.TestStep{step}})
		})
	}
}

// TestUnitLocation_noMatch - a name matching nothing errors clearly.
func TestUnitLocation_noMatch(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.Handle("GET", "/cloud-service/locations", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"data": []any{
				map[string]any{"id": "loc-nyc", "name": "nyc", "display_name": "New York", "country": "US"},
			},
		})
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_location" "t" {
  name = "nowhere"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`no location matching`),
			},
		},
	})
}
