package resources_test

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

// ---------------------------------------------------------------------------
// security_group_ids on iaas_instance (Beta, task 356).
//
// The field is create-only (a change forces replacement), WRITE-ONLY (SHOW does
// not return it, so state is preserved verbatim like ssh_keys), and sent as an
// array of UUIDs in the phase-1 create body. The platform refusals are typed:
// 422 security_group_not_attachable (a group does not exist, is global, or
// belongs to another account) and 422 max_security_groups_exceeded (more than
// 10 groups); nothing is created in either case.
// ---------------------------------------------------------------------------

// sgInstanceHandlers wires the minimal two-phase create mock: phase-1 create
// (recording the body), deploy, task poll (completed on the first poll), SHOW
// (bare model, no security_group_ids - the API never returns them) and DELETE.
// A create resets the deleted flag so a replacement (destroy + create of the
// same canned id) converges.
func sgInstanceHandlers(t *testing.T, srv *acctest.MockServer, instanceID, locationID, planID, imageID string, createStatus int, createErrBody string) *atomic.Bool {
	t.Helper()
	var deleted atomic.Bool

	srv.Handle("POST", "/cloud-service/instances", func(w http.ResponseWriter, r *http.Request) {
		if createStatus != http.StatusOK {
			w.WriteHeader(createStatus)
			_, _ = w.Write([]byte(createErrBody))
			return
		}
		deleted.Store(false)
		writeJSON(w, http.StatusOK, map[string]any{
			"success":  true,
			"message":  "Instance record created",
			"instance": map[string]any{"id": instanceID, "display_name": "sg-test"},
		})
	})
	srv.Handle("POST", "/instance/"+instanceID+"/deploy", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Deploy queued", "task_id": "t-sg"})
	})
	srv.Handle("GET", "/instance/"+instanceID+"/task/t-sg", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"logs": []any{},
			"task": map[string]any{"id": "t-sg", "status": "completed", "progress": 100},
		})
	})
	srv.Handle("GET", "/instance/"+instanceID, func(w http.ResponseWriter, r *http.Request) {
		if deleted.Load() {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not found."})
			return
		}
		// BARE model. No security_group_ids key: SHOW does not return the
		// create-time attachments, so the resource must preserve them verbatim.
		writeJSON(w, http.StatusOK, map[string]any{
			"id":              instanceID,
			"location_id":     locationID,
			"plan_id":         planID,
			"image_id":        imageID,
			"hostname":        "sg-test",
			"display_name":    "sg-test",
			"tags":            "",
			"cpu_cores":       2,
			"ram":             2048,
			"pending_restart": false,
			"status":          1,
			"deployed":        1,
			"vnc_password":    "sg-vnc-secret",
			"task_running":    false,
			"rescue_mode":     0,
			"rescue":          map[string]any{"active": false, "since": nil, "username": "root", "password": nil},
		})
	})
	srv.Handle("DELETE", "/cloud-service/instances/"+instanceID, func(w http.ResponseWriter, r *http.Request) {
		deleted.Store(true)
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Instance deletion queued"})
	})
	return &deleted
}

// TestUnitInstance_securityGroupIDs proves the create body carries the UUIDs,
// the value survives reads (WRITE-ONLY preservation), and a change forces a
// replacement (create-only per the contract).
func TestUnitInstance_securityGroupIDs(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	const (
		instanceID = "11111111-1111-1111-1111-111111111111"
		locationID = "22222222-2222-2222-2222-222222222222"
		planID     = "33333333-3333-3333-3333-333333333333"
		imageID    = "44444444-4444-4444-4444-444444444444"
		sgA        = "aaaaaaaa-0000-0000-0000-000000000001"
		sgB        = "aaaaaaaa-0000-0000-0000-000000000002"
		sgC        = "aaaaaaaa-0000-0000-0000-000000000003"
	)
	sgInstanceHandlers(t, srv, instanceID, locationID, planID, imageID, http.StatusOK, "")

	providerCfg := acctest.ProviderConfig(srv.Endpoint())
	createCfg := providerCfg + `
resource "iaas_instance" "test" {
  location_id        = "` + locationID + `"
  plan_id            = "` + planID + `"
  image_id           = "` + imageID + `"
  security_group_ids = ["` + sgA + `", "` + sgB + `"]
}
`
	replaceCfg := providerCfg + `
resource "iaas_instance" "test" {
  location_id        = "` + locationID + `"
  plan_id            = "` + planID + `"
  image_id           = "` + imageID + `"
  security_group_ids = ["` + sgC + `"]
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: createCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_instance.test", "id", instanceID),
					resource.TestCheckResourceAttr("iaas_instance.test", "security_group_ids.#", "2"),
					resource.TestCheckTypeSetElemAttr("iaas_instance.test", "security_group_ids.*", sgA),
					resource.TestCheckTypeSetElemAttr("iaas_instance.test", "security_group_ids.*", sgB),
				),
			},
			{
				// A change is create-only: the instance is replaced.
				Config: replaceCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_instance.test", "security_group_ids.#", "1"),
					resource.TestCheckTypeSetElemAttr("iaas_instance.test", "security_group_ids.*", sgC),
				),
			},
		},
	})

	// The phase-1 create bodies carry security_group_ids as an array of UUIDs.
	creates := srv.Requests("POST", "/cloud-service/instances")
	if len(creates) != 2 {
		t.Fatalf("expected 2 create POSTs (initial + replacement), got %d", len(creates))
	}
	var body1 map[string]any
	if err := json.Unmarshal(creates[0].Body, &body1); err != nil {
		t.Fatalf("create body 1 is not JSON: %v", err)
	}
	sgs, ok := body1["security_group_ids"].([]any)
	if !ok || len(sgs) != 2 {
		t.Fatalf("create body 1 security_group_ids = %#v; want both UUIDs", body1["security_group_ids"])
	}
	joined := ""
	for _, v := range sgs {
		s, _ := v.(string)
		joined += s + ","
	}
	if !strings.Contains(joined, sgA) || !strings.Contains(joined, sgB) {
		t.Errorf("create body 1 security_group_ids = %s; want %s and %s", joined, sgA, sgB)
	}
	var body2 map[string]any
	if err := json.Unmarshal(creates[1].Body, &body2); err != nil {
		t.Fatalf("create body 2 is not JSON: %v", err)
	}
	if sgs2, ok := body2["security_group_ids"].([]any); !ok || len(sgs2) != 1 || sgs2[0] != sgC {
		t.Errorf("create body 2 security_group_ids = %#v; want [%s]", body2["security_group_ids"], sgC)
	}
	// The replacement destroyed the old instance, and the test teardown
	// destroyed the replacement: 2 DELETEs total.
	if dels := srv.Requests("DELETE", "/cloud-service/instances/"+instanceID); len(dels) != 2 {
		t.Errorf("expected 2 DELETEs (replacement + teardown), got %d", len(dels))
	}
	// SHOW never returned the groups, yet the state kept them: the reads between
	// the steps preserved the WRITE-ONLY value verbatim (checked above via the
	// attribute checks after each apply).
}

// TestUnitInstance_securityGroupIDs_refusals proves the typed create refusals
// surface with their reason and that nothing is created.
func TestUnitInstance_securityGroupIDs_refusals(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")

	const (
		instanceID = "11111111-1111-1111-1111-111111111111"
		locationID = "22222222-2222-2222-2222-222222222222"
		planID     = "33333333-3333-3333-3333-333333333333"
		imageID    = "44444444-4444-4444-4444-444444444444"
	)

	cases := []struct {
		name       string
		status     int
		body       string
		expectRe   string
		configSgID string
	}{
		{
			name:       "max exceeded",
			status:     http.StatusUnprocessableEntity,
			body:       `{"message":"A server can attach at most 10 security groups.","reason":"max_security_groups_exceeded"}`,
			expectRe:   "max_security_groups_exceeded",
			configSgID: "aaaaaaaa-0000-0000-0000-000000000001",
		},
		{
			name:       "not attachable",
			status:     http.StatusUnprocessableEntity,
			body:       `{"message":"One of the security groups does not exist, is global, or belongs to another account.","reason":"security_group_not_attachable"}`,
			expectRe:   "security_group_not_attachable",
			configSgID: "aaaaaaaa-0000-0000-0000-000000000009",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := acctest.NewMockServer(t)
			sgInstanceHandlers(t, srv, instanceID, locationID, planID, imageID, tc.status, tc.body)

			cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_instance" "test" {
  location_id        = "` + locationID + `"
  plan_id            = "` + planID + `"
  image_id           = "` + imageID + `"
  security_group_ids = ["` + tc.configSgID + `"]
}
`
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories,
				Steps: []resource.TestStep{
					{
						Config:      cfg,
						ExpectError: regexp.MustCompile(tc.expectRe),
					},
				},
			})
			// Nothing was created: no deploy was ever queued.
			if deploys := srv.Requests("POST", "/instance/"+instanceID+"/deploy"); len(deploys) != 0 {
				t.Errorf("expected no deploy after the refusal, got %d", len(deploys))
			}
		})
	}
}
