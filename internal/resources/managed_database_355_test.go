package resources_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

func TestUnitManagedDatabase_parameterGroupRestartConsentAndLaterNoDrift(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	const (
		dbID     = "35500000-0000-0000-0000-000000000001"
		planID   = "35500000-0000-0000-0000-000000000002"
		vpcID    = "35500000-0000-0000-0000-000000000003"
		subnetID = "35500000-0000-0000-0000-000000000004"
		pg1      = "35500000-0000-0000-0000-000000000011"
		pg2      = "35500000-0000-0000-0000-000000000012"
	)
	itemPath := "/database/" + dbID

	var mu sync.Mutex
	curPG := ""
	paramStatus := ""
	deleted := false
	failNodeUpgrade := false

	showDB := func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		var pgVal, psVal any
		if curPG != "" {
			pgVal = curPG
		}
		if paramStatus != "" {
			psVal = paramStatus
		}
		return map[string]any{
			"id":                  dbID,
			"name":                "pg-consent-db",
			"engine":              "postgresql",
			"engine_version":      "17",
			"status":              "active",
			"db_plan_id":          planID,
			"vpc_id":              vpcID,
			"vpc_subnet_id":       subnetID,
			"hypervisor_group_id": "",
			"port":                float64(5432),
			"admin_user":          "dbadmin",
			"role":                "primary",
			"parameter_group_id":  pgVal,
			"parameter_status":    psVal,
			"last_error":          nil,
			"error_acknowledged":  true,
		}
	}

	srv.Handle("POST", "/databases", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"managed_database": map[string]any{
				"id": dbID, "status": "deploying", "engine": "postgresql", "engine_version": "17", "db_plan_id": planID,
			},
		})
	})
	srv.Handle("PATCH", itemPath+"/parameter-group", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		if failNodeUpgrade {
			writeJSON(w, http.StatusConflict, map[string]any{
				"success": false, "reason": "node_upgrade_required", "message": "Host needs update.",
			})
			return
		}
		restart, _ := body["restart"].(string)
		if restart == "" {
			writeJSON(w, http.StatusConflict, map[string]any{
				"success": false, "reason": "restart_confirmation_required", "message": "This change restarts the database.",
			})
			return
		}
		curPG, _ = body["parameter_group_id"].(string)
		if restart == "later" {
			paramStatus = "restart_pending"
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "restart_pending": true, "message": "Saved for next restart."})
			return
		}
		paramStatus = "in_sync"
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "restart_pending": false, "message": "Applied and restarted."})
	})
	srv.Handle("GET", itemPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gone := deleted
		mu.Unlock()
		if gone {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "managed_database": showDB()})
	})
	srv.Handle("DELETE", itemPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		deleted = true
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "deleted"})
	})

	cfg := func(extra string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + fmt.Sprintf(`
resource "iaas_managed_database" "test" {
  name           = "pg-consent-db"
  engine         = "postgresql"
  engine_version = "17"
  db_plan_id     = %q
  vpc_id         = %q
  vpc_subnet_id  = %q
  %s
}
`, planID, vpcID, subnetID, extra)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cfg("")},
			{
				Config:      cfg(fmt.Sprintf(`parameter_group_id = %q`, pg1)),
				ExpectError: regexp.MustCompile(`(?s)parameter_group_restart = "now".*"later"`),
			},
			{
				Config: cfg(fmt.Sprintf("parameter_group_id = %q\n  parameter_group_restart = \"later\"", pg1)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_managed_database.test", "parameter_group_id", pg1),
					resource.TestCheckResourceAttr("iaas_managed_database.test", "parameter_status", "restart_pending"),
				),
			},
			// Re-planning with restart="later" must show zero diff.
			{
				Config:   cfg(fmt.Sprintf("parameter_group_id = %q\n  parameter_group_restart = \"later\"", pg1)),
				PlanOnly: true,
			},
			{
				Config: cfg(fmt.Sprintf("parameter_group_id = %q\n  parameter_group_restart = \"now\"", pg1)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_managed_database.test", "parameter_status", "in_sync"),
				),
			},
			{
				PreConfig: func() {
					mu.Lock()
					failNodeUpgrade = true
					mu.Unlock()
				},
				Config:      cfg(fmt.Sprintf("parameter_group_id = %q\n  parameter_group_restart = \"now\"", pg2)),
				ExpectError: regexp.MustCompile(`(?s)Host update required.*Host needs update`),
			},
		},
	})
}

func TestUnitManagedDatabase_asyncUpgradeWaitsAndReportsFailure(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")

	for _, tc := range []struct {
		name        string
		polls       []map[string]any
		upgradeCode int
		upgradeBody map[string]any
		timeout     string
		wantErr     *regexp.Regexp
	}{
		{
			name: "waits_until_engine_version_changes",
			polls: []map[string]any{
				{"status": "active", "engine_version": "8.0"},
				{"status": "upgrading", "engine_version": "8.0"},
				{"status": "upgrading", "engine_version": "8.0"},
				{"status": "active", "engine_version": "8.4"},
			},
			upgradeCode: 200,
			upgradeBody: map[string]any{"success": true, "task_id": "task-1", "message": "queued"},
		},
		{
			name: "fails_with_last_error_when_rolled_back",
			polls: []map[string]any{
				{"status": "upgrading", "engine_version": "8.0"},
				{"status": "active", "engine_version": "8.0", "last_error": "[upgrade] Upgrade failed; previous version restored."},
			},
			upgradeCode: 200,
			upgradeBody: map[string]any{"success": true, "task_id": "task-2", "message": "queued"},
			wantErr:     regexp.MustCompile(`(?s)Upgrade failed;\s+previous version restored`),
		},
		{
			name:        "upgrade_in_progress_409",
			upgradeCode: 409,
			upgradeBody: map[string]any{"success": false, "reason": "upgrade_in_progress", "message": "Wait."},
			timeout:     "30ms",
			wantErr:     regexp.MustCompile(`(?s)stopped waiting.*background`),
		},
		{
			name: "timeout_names_task_id",
			polls: []map[string]any{
				{"status": "upgrading", "engine_version": "8.0"},
			},
			upgradeCode: 200,
			upgradeBody: map[string]any{"success": true, "task_id": "task-slow", "message": "queued"},
			timeout:     "30ms",
			wantErr:     regexp.MustCompile(`(?s)stopped waiting.*task-slow.*background`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := acctest.NewMockServer(t)
			const (
				dbID     = "35500000-1111-0000-0000-000000000001"
				planID   = "35500000-1111-0000-0000-000000000002"
				vpcID    = "35500000-1111-0000-0000-000000000003"
				subnetID = "35500000-1111-0000-0000-000000000004"
			)
			itemPath := "/database/" + dbID
			var mu sync.Mutex
			started := false
			idx := 0
			deleted := false
			curVer := "8.0"

			srv.Handle("POST", "/databases", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 200, map[string]any{"success": true, "managed_database": map[string]any{
					"id": dbID, "status": "deploying", "engine": "mysql", "engine_version": "8.0", "db_plan_id": planID,
				}})
			})
			srv.Handle("POST", itemPath+"/upgrade", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				started = true
				mu.Unlock()
				writeJSON(w, tc.upgradeCode, tc.upgradeBody)
			})
			srv.Handle("GET", "/task/task-2", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				curIdx := idx
				mu.Unlock()
				if curIdx >= 2 {
					writeJSON(w, 200, map[string]any{"success": true, "task": map[string]any{"id": "task-2", "status": "failed", "message": "Upgrade failed; previous version restored."}})
					return
				}
				writeJSON(w, 200, map[string]any{"success": true, "task": map[string]any{"id": "task-2", "status": "running", "message": "Upgrading."}})
			})
			srv.Handle("GET", "/task/task-1", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				v := curVer
				mu.Unlock()
				if v == "8.4" {
					writeJSON(w, 200, map[string]any{"success": true, "task": map[string]any{"id": "task-1", "status": "done", "message": "Upgrade completed."}})
					return
				}
				writeJSON(w, 200, map[string]any{"success": true, "task": map[string]any{"id": "task-1", "status": "running", "message": "Upgrading."}})
			})
			srv.Handle("GET", "/task/task-slow", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 200, map[string]any{"success": true, "task": map[string]any{"id": "task-slow", "status": "running", "message": "Upgrading."}})
			})
			srv.Handle("GET", itemPath, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if deleted {
					writeJSON(w, 404, map[string]any{"error": "gone"})
					return
				}
				status := "active"
				ver := curVer
				var lastErr any
				if started && len(tc.polls) > 0 {
					step := tc.polls[min(idx, len(tc.polls)-1)]
					idx++
					if s, ok := step["status"].(string); ok {
						status = s
					}
					if v, ok := step["engine_version"].(string); ok {
						ver = v
						curVer = v
					}
					if e, ok := step["last_error"]; ok {
						lastErr = e
					}
				}
				writeJSON(w, 200, map[string]any{"success": true, "managed_database": map[string]any{
					"id": dbID, "name": "upg-db", "engine": "mysql", "engine_version": ver, "status": status,
					"db_plan_id": planID, "vpc_id": vpcID, "vpc_subnet_id": subnetID,
					"hypervisor_group_id": "",
					"port":                float64(3306), "admin_user": "dbadmin", "role": "primary",
					"last_error": lastErr, "error_acknowledged": lastErr == nil,
				}})
			})
			srv.Handle("DELETE", itemPath, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				deleted = true
				mu.Unlock()
				writeJSON(w, 200, map[string]any{"success": true, "message": "deleted"})
			})

			timeoutsBlock := ""
			if tc.timeout != "" {
				timeoutsBlock = fmt.Sprintf("timeouts { update = %q }", tc.timeout)
			}
			cfg := func(ver string) string {
				return acctest.ProviderConfig(srv.Endpoint()) + fmt.Sprintf(`
resource "iaas_managed_database" "test" {
  name           = "upg-db"
  engine         = "mysql"
  engine_version = %q
  db_plan_id     = %q
  vpc_id         = %q
  vpc_subnet_id  = %q
  %s
}
`, ver, planID, vpcID, subnetID, timeoutsBlock)
			}

			step2 := resource.TestStep{
				Config: cfg("8.4"),
				Check:  resource.TestCheckResourceAttr("iaas_managed_database.test", "engine_version", "8.4"),
			}
			if tc.wantErr != nil {
				step2.Check = nil
				step2.ExpectError = tc.wantErr
			}

			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories,
				Steps: []resource.TestStep{
					{Config: cfg("8.0")},
					step2,
				},
			})
			if got := len(srv.Requests("POST", itemPath+"/upgrade")); got != 1 {
				t.Fatalf("upgrade POST count = %d; want 1", got)
			}
		})
	}
}

func TestUnitDBBackupPolicy_confirmRestartAndPolicyInUse(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	const (
		policyID = "35500000-2222-0000-0000-000000000001"
		dbID     = "35500000-2222-0000-0000-000000000002"
	)

	var mu sync.Mutex
	attached := map[string]bool{}
	blockDelete := false

	policyObj := func() map[string]any {
		dbs := make([]any, 0, len(attached))
		for id := range attached {
			dbs = append(dbs, map[string]any{"id": id})
		}
		return map[string]any{
			"id": policyID, "name": "pitr-pol", "s3_endpoint": "s3.example.com", "s3_bucket": "b",
			"s3_region": "us-east-1", "full_backup_frequency": "daily", "full_backup_time": "01:00",
			"incremental_frequency": "6h", "pitr_enabled": true, "retention_full_count": 7,
			"retention_incremental_days": 14, "retention_pitr_hours": 72, "encryption_enabled": false,
			"status": "active", "managed_databases": dbs,
		}
	}

	srv.Handle("POST", "/networking/db-backup-policies", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "policy": policyObj()})
	})
	srv.Handle("GET", "/networking/db-backup-policy/"+policyID, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"policy": policyObj()})
	})
	srv.Handle("PATCH", "/networking/db-backup-policy/"+policyID, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": policyObj()})
	})
	srv.Handle("POST", "/networking/db-backup-policy/"+policyID+"/attach", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["confirm_restart"] != true {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "PITR restarts the database."})
			return
		}
		mu.Lock()
		attached[dbID] = true
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "message": "attached"})
	})
	srv.Handle("POST", "/networking/db-backup-policy/"+policyID+"/detach", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["confirm_restart"] != true {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "Detaching turns off PITR."})
			return
		}
		mu.Lock()
		delete(attached, dbID)
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "message": "detached"})
	})
	srv.Handle("DELETE", "/networking/db-backup-policy/"+policyID, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		blocked := blockDelete
		blockDelete = false
		mu.Unlock()
		if blocked {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "policy_in_use", "message": "Detach databases with PITR first."})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "message": "deleted"})
	})

	cfg := func(extra string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + fmt.Sprintf(`
resource "iaas_db_backup_policy" "test" {
  name                       = "pitr-pol"
  s3_endpoint                = "s3.example.com"
  s3_bucket                  = "b"
  s3_region                  = "us-east-1"
  s3_access_key              = "ak"
  s3_secret_key              = "sk"
  full_backup_frequency      = "daily"
  full_backup_time           = "01:00"
  incremental_frequency      = "6h"
  pitr_enabled               = true
  retention_full_count       = 7
  retention_incremental_days = 14
  retention_pitr_hours       = 72
  %s
}
`, extra)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cfg("")},
			{
				Config:      cfg(fmt.Sprintf(`database_ids = [%q]`, dbID)),
				ExpectError: regexp.MustCompile(`confirm_restart = true`),
			},
			{
				Config: cfg(fmt.Sprintf("database_ids = [%q]\n  confirm_restart = true", dbID)),
				Check:  resource.TestCheckResourceAttr("iaas_db_backup_policy.test", "database_ids.#", "1"),
			},
			{
				Config: cfg("database_ids = []\n  confirm_restart = true"),
				Check:  resource.TestCheckResourceAttr("iaas_db_backup_policy.test", "database_ids.#", "0"),
			},
			{
				PreConfig: func() {
					mu.Lock()
					blockDelete = true
					mu.Unlock()
				},
				Config:      cfg("database_ids = []\n  confirm_restart = true"),
				Destroy:     true,
				ExpectError: regexp.MustCompile(`(?si)Backup policy is still in use.*detach them first`),
			},
		},
	})
}
