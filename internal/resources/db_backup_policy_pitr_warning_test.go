package resources_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sync"
	"testing"
	"time"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/resources"
)

const pitrWarnText = "Incremental backups are off: a MySQL or MariaDB database can be restored only up to its last full backup."

const pitrWarnPolicyID = "88888888-8888-8888-8888-888888888888"

// pitrWarnMock serves one policy. reports=false is a panel that does not send
// pitr_warning at all.
type pitrWarnMock struct {
	sync.Mutex
	reports     bool
	incremental string
}

func (m *pitrWarnMock) policy() map[string]any {
	obj := map[string]any{
		"id": pitrWarnPolicyID, "name": "warn", "s3_endpoint": "s3.example.com", "s3_bucket": "b",
		"s3_region": "us-east-1", "s3_path_prefix": nil, "full_backup_frequency": "daily",
		"full_backup_time": "01:00", "full_backup_day": nil, "incremental_frequency": m.incremental,
		"pitr_enabled": true, "retention_full_count": 7, "retention_incremental_days": 14,
		"retention_pitr_hours": 72, "encryption_enabled": false, "status": "active",
		"managed_databases": []any{},
	}
	if m.reports {
		obj["pitr_warning"] = nil
		if m.incremental == "none" {
			obj["pitr_warning"] = pitrWarnText
		}
	}
	return obj
}

func newPitrWarnServer(t *testing.T, m *pitrWarnMock) *acctest.MockServer {
	srv := acctest.NewMockServer(t)
	write := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.Lock()
		defer m.Unlock()
		if v, ok := body["incremental_frequency"].(string); ok {
			m.incremental = v
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "policy": m.policy()})
	}
	srv.Handle("POST", "/networking/db-backup-policies", write)
	srv.Handle("PATCH", "/networking/db-backup-policy/"+pitrWarnPolicyID, write)
	srv.Handle("GET", "/networking/db-backup-policy/"+pitrWarnPolicyID, func(w http.ResponseWriter, _ *http.Request) {
		m.Lock()
		defer m.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"policy": m.policy()})
	})
	srv.HandleJSON("DELETE", "/networking/db-backup-policy/"+pitrWarnPolicyID, http.StatusOK, `{"success":true}`)
	return srv
}

// The attribute follows the panel, through an older panel, a panel update (no
// diff) and a settings change that clears the note.
func TestUnitDBBackupPolicy_pitrWarning(t *testing.T) {
	ensureTFBinary(t)
	m := &pitrWarnMock{}
	srv := newPitrWarnServer(t, m)
	config := func(incremental string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_db_backup_policy" "w" {
  name                       = "warn"
  s3_endpoint                = "s3.example.com"
  s3_bucket                  = "b"
  s3_region                  = "us-east-1"
  s3_access_key              = "ak"
  s3_secret_key              = "sk"
  full_backup_frequency      = "daily"
  full_backup_time           = "01:00"
  incremental_frequency      = "` + incremental + `"
  pitr_enabled               = true
  retention_full_count       = 7
  retention_incremental_days = 14
  retention_pitr_hours       = 72
}
`
	}
	const res = "iaas_db_backup_policy.w"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: config("none"), Check: resource.TestCheckNoResourceAttr(res, "pitr_warning")},
			{
				PreConfig: func() { m.Lock(); m.reports = true; m.Unlock() },
				Config:    config("none"),
				PlanOnly:  true, // no diff once the panel starts to report it
			},
			{Config: config("none"), Check: resource.TestCheckResourceAttr(res, "pitr_warning", pitrWarnText)},
			{Config: config("6h"), Check: resource.TestCheckNoResourceAttr(res, "pitr_warning")},
			{Config: config("none"), Check: resource.TestCheckResourceAttr(res, "pitr_warning", pitrWarnText)},
		},
	})
}

// State written by a provider without the attribute is upgraded, refreshed and
// planned with the same configuration: nothing changes and nothing is replaced.
func TestUnitDBBackupPolicy_pitrWarningExistingState(t *testing.T) {
	ctx := context.Background()
	for _, reports := range []bool{true, false} {
		m := &pitrWarnMock{reports: reports, incremental: "none"}
		srv := newPitrWarnServer(t, m)

		p, err := acctest.Factories["iaas"]()
		if err != nil {
			t.Fatal(err)
		}
		schemas, err := p.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
		if err != nil {
			t.Fatal(err)
		}
		// object builds a value of typ with every attribute null except set.
		object := func(typ tftypes.Type, set map[string]any) *tfprotov6.DynamicValue {
			attrs := typ.(tftypes.Object).AttributeTypes
			vals := map[string]tftypes.Value{}
			for name, at := range attrs {
				vals[name] = tftypes.NewValue(at, set[name])
			}
			dv, err := tfprotov6.NewDynamicValue(typ, tftypes.NewValue(typ, vals))
			if err != nil {
				t.Fatal(err)
			}
			return &dv
		}
		conf, err := p.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{
			Config: object(schemas.Provider.ValueType(), map[string]any{"endpoint": srv.Endpoint(), "token": "t"}),
		})
		if err != nil || len(conf.Diagnostics) > 0 {
			t.Fatalf("configure: %v %v", err, conf.Diagnostics)
		}

		const typeName = "iaas_db_backup_policy"
		typ := schemas.ResourceSchemas[typeName].ValueType()
		configured := map[string]any{
			"name": "warn", "s3_endpoint": "s3.example.com", "s3_bucket": "b", "s3_region": "us-east-1",
			"s3_access_key": "ak", "s3_secret_key": "sk", "full_backup_frequency": "daily",
			"full_backup_time": "01:00", "incremental_frequency": "none", "pitr_enabled": true,
			"retention_full_count": 7, "retention_incremental_days": 14, "retention_pitr_hours": 72,
		}
		old := map[string]any{"id": pitrWarnPolicyID, "status": "active", "encryption_enabled": false,
			"full_backup_day": nil, "s3_path_prefix": nil, "database_ids": nil, "confirm_restart": nil}
		for k, v := range configured {
			old[k] = v
		}
		raw, _ := json.Marshal(old) // no pitr_warning key at all

		up, err := p.UpgradeResourceState(ctx, &tfprotov6.UpgradeResourceStateRequest{
			TypeName: typeName, RawState: &tfprotov6.RawState{JSON: raw},
		})
		if err != nil || len(up.Diagnostics) > 0 {
			t.Fatalf("upgrade: %v %v", err, up.Diagnostics)
		}
		read, err := p.ReadResource(ctx, &tfprotov6.ReadResourceRequest{TypeName: typeName, CurrentState: up.UpgradedState})
		if err != nil || len(read.Diagnostics) > 0 {
			t.Fatalf("read: %v %v", err, read.Diagnostics)
		}
		plan, err := p.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
			TypeName: typeName, PriorState: read.NewState, ProposedNewState: read.NewState,
			Config: object(typ, configured),
		})
		if err != nil || len(plan.Diagnostics) > 0 {
			t.Fatalf("plan: %v %v", err, plan.Diagnostics)
		}
		prior, err := read.NewState.Unmarshal(typ)
		if err != nil {
			t.Fatal(err)
		}
		planned, err := plan.PlannedState.Unmarshal(typ)
		if err != nil {
			t.Fatal(err)
		}
		if diffs, err := prior.Diff(planned); err != nil || len(diffs) > 0 || len(plan.RequiresReplace) > 0 {
			t.Fatalf("reports=%v: plan is not empty: %v %v replace=%v", reports, err, diffs, plan.RequiresReplace)
		}

		var attrs map[string]tftypes.Value
		if err := prior.As(&attrs); err != nil {
			t.Fatal(err)
		}
		if got := attrs["pitr_warning"]; got.IsNull() == reports {
			t.Fatalf("reports=%v: pitr_warning after refresh = %s", reports, got)
		}
	}
}

// A create whose read-back fails still tracks the policy, so the next apply
// replaces it instead of leaving it behind and making a second one.
func TestUnitDBBackupPolicy_failedReadBackKeepsThePolicy(t *testing.T) {
	ensureTFBinary(t)
	const dbID = "88888888-8888-8888-8888-000000000001"
	var mu sync.Mutex
	existing := map[string]bool{}
	attached := map[string]bool{}
	creates, failReads := 0, true
	srv := acctest.NewMockServer(t)
	policy := func(id string) map[string]any {
		dbs := []any{}
		if attached[id] {
			dbs = append(dbs, map[string]any{"id": dbID})
		}
		return map[string]any{"id": id, "name": "b", "s3_endpoint": "s3.example.com", "s3_bucket": "b",
			"s3_region": "r", "full_backup_frequency": "daily", "full_backup_time": "02:00",
			"incremental_frequency": "none", "pitr_enabled": false, "retention_full_count": 7,
			"retention_incremental_days": 7, "retention_pitr_hours": 24, "encryption_enabled": false,
			"status": "active", "managed_databases": dbs}
	}
	srv.Handle("POST", "/networking/db-backup-policies", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		creates++
		id := fmt.Sprintf("88888888-8888-8888-8888-00000000010%d", creates)
		existing[id] = true
		base := "/networking/db-backup-policy/" + id
		srv.Handle("GET", base, func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case !existing[id]:
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "x"})
			case failReads:
				writeJSON(w, http.StatusForbidden, map[string]any{"message": "read refused"})
			default:
				writeJSON(w, http.StatusOK, map[string]any{"policy": policy(id)})
			}
		})
		srv.Handle("POST", base+"/attach", func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			attached[id] = true
			writeJSON(w, http.StatusOK, map[string]any{"success": true})
		})
		srv.Handle("POST", base+"/detach", func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			attached[id] = false
			writeJSON(w, http.StatusOK, map[string]any{"success": true})
		})
		srv.Handle("DELETE", base, func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			delete(existing, id)
			writeJSON(w, http.StatusOK, map[string]any{"success": true})
		})
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "policy": policy(id)})
	})
	config := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_db_backup_policy" "w" {
  name                       = "b"
  s3_endpoint                = "s3.example.com"
  s3_bucket                  = "b"
  s3_region                  = "r"
  s3_access_key              = "ak"
  s3_secret_key              = "sk"
  full_backup_frequency      = "daily"
  full_backup_time           = "02:00"
  incremental_frequency      = "none"
  retention_full_count       = 7
  retention_incremental_days = 7
  retention_pitr_hours       = 24
  database_ids               = ["` + dbID + `"]
  confirm_restart            = true
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: config, ExpectError: regexp.MustCompile(`(?s)read\s+refused`)},
			{
				PreConfig: func() { mu.Lock(); failReads = false; mu.Unlock() },
				Config:    config,
				Check:     resource.TestCheckResourceAttr("iaas_db_backup_policy.w", "database_ids.#", "1"),
			},
		},
	})
	mu.Lock()
	defer mu.Unlock()
	if len(existing) != 0 {
		t.Fatalf("policies left on the panel after destroy: %v", existing)
	}
}

// The state kept after a failed read-back is complete: an unknown value in it
// would be a second error from OpenTofu.
func TestUnitDBBackupPolicy_failedReadBackStateIsKnown(t *testing.T) {
	ctx := context.Background()
	srv := acctest.NewMockServer(t)
	const id = "88888888-8888-8888-8888-000000000200"
	srv.HandleJSON("POST", "/networking/db-backup-policies", http.StatusOK, `{"success":true,"policy":{"id":"`+id+`"}}`)
	srv.HandleJSON("GET", "/networking/db-backup-policy/"+id, http.StatusForbidden, `{"message":"read refused"}`)

	r := resources.NewDBBackupPolicyResource().(fwresource.ResourceWithConfigure)
	r.Configure(ctx, fwresource.ConfigureRequest{ProviderData: client.New(srv.Endpoint(), "t", 5*time.Second, false)}, &fwresource.ConfigureResponse{})
	var schema fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &schema)
	typ := schema.Schema.Type().TerraformType(ctx).(tftypes.Object)
	values := map[string]tftypes.Value{}
	for name, attrType := range typ.AttributeTypes {
		values[name] = tftypes.NewValue(attrType, nil)
	}
	// What OpenTofu leaves to the provider at create.
	for _, name := range []string{"id", "status", "pitr_enabled", "encryption_enabled", "pitr_warning"} {
		values[name] = tftypes.NewValue(typ.AttributeTypes[name], tftypes.UnknownValue)
	}
	plan := tftypes.NewValue(typ, values)

	resp := fwresource.CreateResponse{State: tfsdk.State{Schema: schema.Schema, Raw: tftypes.NewValue(typ, nil)}}
	r.Create(ctx, fwresource.CreateRequest{
		Plan:   tfsdk.Plan{Schema: schema.Schema, Raw: plan},
		Config: tfsdk.Config{Schema: schema.Schema, Raw: plan},
	}, &resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("expected the read-back error")
	}
	if resp.State.Raw.IsNull() || !resp.State.Raw.IsFullyKnown() {
		t.Fatalf("state = %v; want the policy with every value known", resp.State.Raw)
	}
}
