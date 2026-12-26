package datasources_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

// Desktop data sources (Beta, task 356) - MOCK-backed Read proofs in the style
// of the account and webhook data-source tests.

const desktopDSInstanceID = "11111111-1111-1111-1111-111111111111"

// desktopEnvelope is a ready managed desktop with an assigned user and a live
// session, matching the contract's GET /instance/{id}/desktop shape.
const desktopEnvelope = `{
  "success": true,
  "company_code": "abcde-fghij",
  "available": true,
  "can_manage": true,
  "account_left": null,
  "users": [{"id": "u1", "username": "anna", "display_name": "Anna"}],
  "desktop": {
    "state": "ready",
    "reachable": true,
    "notice": null,
    "busy": false,
    "mode": "managed",
    "windows_username": null,
    "windows_domain": "",
    "admin": true,
    "clipboard": "both",
    "needs_reset": false,
    "user": {"id": "u1", "username": "anna", "display_name": "Anna", "totp": false, "can_edit": true},
    "session": {"client": "app", "address": "203.0.113.9", "since": "2026-12-26T10:00:00+00:00"},
    "firewall": {"blocked": false, "port": 3389, "sources": [], "groups": []}
  }
}`

// TestUnitDesktopDataSource_oneServer reads one server's desktop: the envelope
// flags, the flattened desktop/user/session fields and the derived in_use.
func TestUnitDesktopDataSource_oneServer(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.HandleJSON("GET", "/instance/"+desktopDSInstanceID+"/desktop", http.StatusOK, desktopEnvelope)

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_desktop" "test" {
  instance_id = "` + desktopDSInstanceID + `"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "instance_id", desktopDSInstanceID),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "company_code", "abcde-fghij"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "available", "true"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "can_manage", "true"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "state", "ready"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "reachable", "true"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "busy", "false"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "mode", "managed"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "admin", "true"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "clipboard", "both"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "needs_reset", "false"),
					resource.TestCheckNoResourceAttr("data.iaas_desktop.test", "notice"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "user_id", "u1"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "user_username", "anna"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "user_display_name", "Anna"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "user_totp", "false"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "user_can_edit", "true"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "session_client", "app"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "session_address", "203.0.113.9"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "session_since", "2026-12-26T10:00:00+00:00"),
					resource.TestCheckResourceAttr("data.iaas_desktop.test", "in_use", "true"),
				),
			},
		},
	})
}

// TestUnitDesktopDataSource_noDesktopErrors proves a server with no desktop
// (desktop null) is a clear error, not a silent empty read.
func TestUnitDesktopDataSource_noDesktopErrors(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.HandleJSON("GET", "/instance/"+desktopDSInstanceID+"/desktop", http.StatusOK,
		`{"success":true,"company_code":null,"available":true,"can_manage":true,"account_left":null,"users":[],"desktop":null}`)

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_desktop" "test" {
  instance_id = "` + desktopDSInstanceID + `"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)has no Virtual Desktop enabled`),
			},
		},
	})
}

// TestUnitDesktopDataSource_featureOff404 proves the feature-off 404 surfaces
// as a plain not-found error (the platform gives no hint).
func TestUnitDesktopDataSource_featureOff404(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.HandleJSON("GET", "/instance/"+desktopDSInstanceID+"/desktop", http.StatusNotFound,
		`{"message":"Not found.","reason":"not_found"}`)

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_desktop" "test" {
  instance_id = "` + desktopDSInstanceID + `"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)Error reading the desktop`),
			},
		},
	})
}

// TestUnitDesktopsDataSource_filtersAndRows proves the list walks the
// paginator, carries the filters in the query string and maps every row field.
func TestUnitDesktopsDataSource_filtersAndRows(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	var gotQuery string
	srv.Handle("GET", "/desktops", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"d1","instance_id":"i1","name":"Office PC","hostname":"office-pc","state":"ready","reachable":true,"in_use":false,"user":"anna","last_connected_at":"2026-12-26T10:00:00+00:00"},
			{"id":"d2","instance_id":"i2","name":"Dev PC","hostname":"dev-pc","state":"preparing","reachable":false,"in_use":true,"user":null,"last_connected_at":null}
		],"meta":{"current_page":1,"last_page":1,"per_page":15,"total":2}}`))
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_desktops" "test" {
  state      = "ready"
  project_id = "unassigned"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.iaas_desktops.test", "desktops.#", "2"),
					resource.TestCheckResourceAttr("data.iaas_desktops.test", "desktops.0.id", "d1"),
					resource.TestCheckResourceAttr("data.iaas_desktops.test", "desktops.0.instance_id", "i1"),
					resource.TestCheckResourceAttr("data.iaas_desktops.test", "desktops.0.state", "ready"),
					resource.TestCheckResourceAttr("data.iaas_desktops.test", "desktops.0.user", "anna"),
					resource.TestCheckResourceAttr("data.iaas_desktops.test", "desktops.1.id", "d2"),
					resource.TestCheckResourceAttr("data.iaas_desktops.test", "desktops.1.in_use", "true"),
					resource.TestCheckNoResourceAttr("data.iaas_desktops.test", "desktops.1.user"),
				),
			},
		},
	})
	for _, want := range []string{"state=ready", "project_id=unassigned"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("list query = %q; want it to contain %q", gotQuery, want)
		}
	}
}

// TestUnitDesktopUsersDataSource_rows proves the desktop-user list maps every
// row field including the nullable ones.
func TestUnitDesktopUsersDataSource_rows(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.Handle("GET", "/desktop-users", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"u1","username":"anna","display_name":"Anna","desktops":1,"last_login_at":"2026-12-26T10:00:00+00:00","totp":true,"enabled":true,"can_manage":true},
			{"id":"u2","username":"bob","display_name":null,"desktops":0,"last_login_at":null,"totp":false,"enabled":false,"can_manage":false}
		],"meta":{"current_page":1,"last_page":1,"per_page":15,"total":2}}`))
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_desktop_users" "test" {
  status = "enabled"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.iaas_desktop_users.test", "desktop_users.#", "2"),
					resource.TestCheckResourceAttr("data.iaas_desktop_users.test", "desktop_users.0.username", "anna"),
					resource.TestCheckResourceAttr("data.iaas_desktop_users.test", "desktop_users.0.desktops", "1"),
					resource.TestCheckResourceAttr("data.iaas_desktop_users.test", "desktop_users.0.totp", "true"),
					resource.TestCheckResourceAttr("data.iaas_desktop_users.test", "desktop_users.0.enabled", "true"),
					resource.TestCheckResourceAttr("data.iaas_desktop_users.test", "desktop_users.1.username", "bob"),
					resource.TestCheckResourceAttr("data.iaas_desktop_users.test", "desktop_users.1.enabled", "false"),
					resource.TestCheckNoResourceAttr("data.iaas_desktop_users.test", "desktop_users.1.display_name"),
				),
			},
		},
	})
}
