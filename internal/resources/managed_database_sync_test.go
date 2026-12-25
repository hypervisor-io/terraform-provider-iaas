package resources_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/resources"
)

const (
	syncDBID     = "35500000-1111-0000-0000-000000000001"
	syncPlanID   = "35500000-1111-0000-0000-000000000002"
	syncVPCID    = "35500000-1111-0000-0000-000000000003"
	syncSubnetID = "35500000-1111-0000-0000-000000000004"
	syncPGA      = "35500000-1111-0000-0000-0000000000aa"
	syncPGB      = "35500000-1111-0000-0000-0000000000bb"
)

type syncMock struct {
	sync.Mutex
	srv      *acctest.MockServer
	db       map[string]any
	tasks    map[string]map[string]any
	taskCode int
	gone     bool
	posted   bool
	onGet    func(m *syncMock)
	onTask   func(m *syncMock, id string) (int, map[string]any)
	onUpg    func(m *syncMock, b map[string]any) (int, map[string]any)
	onPG     func(m *syncMock, raw map[string]json.RawMessage, b map[string]any) (int, map[string]any)
	onPW     func(m *syncMock) (int, map[string]any)
	pgRaw    []map[string]json.RawMessage
	pgBody   []map[string]any
	upBody   []map[string]any
	creates  int
	deletes  int
}

func newSyncMock(t *testing.T, engine, ver string) *syncMock {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	m := &syncMock{
		srv:   acctest.NewMockServer(t),
		tasks: map[string]map[string]any{},
	}
	m.db = map[string]any{
		"id":                  syncDBID,
		"name":                "p",
		"engine":              engine,
		"engine_version":      ver,
		"status":              "active",
		"db_plan_id":          syncPlanID,
		"vpc_id":              syncVPCID,
		"vpc_subnet_id":       syncSubnetID,
		"hypervisor_group_id": "",
		"port":                float64(3306),
		"admin_user":          "dbadmin",
		"role":                "primary",
		"last_error":          nil,
		"error_acknowledged":  true,
		"parameter_group_id":  nil,
		"parameter_status":    nil,
		"resize_pending":      false,
	}
	p := "/database/" + syncDBID
	readJSON := func(r *http.Request) (map[string]json.RawMessage, map[string]any) {
		raw := map[string]json.RawMessage{}
		_ = json.NewDecoder(r.Body).Decode(&raw)
		b := map[string]any{}
		for k, v := range raw {
			var val any
			_ = json.Unmarshal(v, &val)
			b[k] = val
		}
		return raw, b
	}
	m.srv.Handle("POST", "/databases", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		m.creates++
		m.gone = false
		_, b := readJSON(r)
		for _, k := range []string{"parameter_group_id", "persistence_mode", "tls_mode", "cache_topology"} {
			if v, ok := b[k]; ok {
				m.db[k] = v
			}
		}
		writeJSON(w, 200, map[string]any{"success": true, "managed_database": m.db})
	})
	m.srv.Handle("GET", p, func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		if m.gone {
			writeJSON(w, 404, map[string]any{"error": "x"})
			return
		}
		if m.onGet != nil {
			m.onGet(m)
		}
		writeJSON(w, 200, map[string]any{"success": true, "managed_database": m.db})
	})
	m.srv.Handle("DELETE", p, func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		m.deletes++
		m.gone = true
		m.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	m.srv.Handle("POST", p+"/upgrade", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		_, b := readJSON(r)
		m.upBody = append(m.upBody, b)
		m.posted = true
		c, o := 200, map[string]any{"success": true, "task_id": "t1"}
		if m.onUpg != nil {
			c, o = m.onUpg(m, b)
		}
		writeJSON(w, c, o)
	})
	m.srv.Handle("GET", "/task/t1", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		if m.onTask != nil {
			c, o := m.onTask(m, "t1")
			writeJSON(w, c, o)
			return
		}
		if m.taskCode != 0 {
			writeJSON(w, m.taskCode, map[string]any{"message": "denied"})
			return
		}
		task := m.tasks["t1"]
		if task == nil {
			task = map[string]any{"id": "t1", "status": "started", "progress": 5, "message": "Checking."}
		}
		writeJSON(w, 200, map[string]any{"success": true, "task": task})
	})
	m.srv.Handle("PATCH", p+"/parameter-group", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		raw, b := readJSON(r)
		m.pgRaw = append(m.pgRaw, raw)
		m.pgBody = append(m.pgBody, b)
		c, o := 200, map[string]any{"success": true, "restart_pending": false}
		if m.onPG != nil {
			c, o = m.onPG(m, raw, b)
		} else {
			m.db["parameter_group_id"] = b["parameter_group_id"]
			m.db["parameter_status"] = "in_sync"
		}
		writeJSON(w, c, o)
	})
	m.srv.Handle("POST", p+"/reset-password", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		c, o := 200, map[string]any{"success": true, "password": "pw-new"}
		if m.onPW != nil {
			c, o = m.onPW(m)
		}
		writeJSON(w, c, o)
	})
	return m
}

func (m *syncMock) cfg(ver, extra string) string {
	return acctest.ProviderConfig(m.srv.Endpoint()) + fmt.Sprintf(`
resource "iaas_managed_database" "t" {
  name           = "p"
  engine         = %q
  engine_version = %q
  db_plan_id     = %q
  vpc_id         = %q
  vpc_subnet_id  = %q
  %s
}`, m.db["engine"], ver, syncPlanID, syncVPCID, syncSubnetID, extra)
}

func TestUnitManagedDatabase_persistenceModeNoReplaceOnGroupClear(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	c := m.cfg("8", `persistence_mode = "rdb"`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: c,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_managed_database.t", "persistence_mode", "rdb"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "effective_persistence_mode", "rdb"),
				),
			},
			{
				PreConfig: func() {
					m.Lock()
					m.db["parameter_group_id"] = syncPGA
					m.db["persistence_mode"] = "none"
					m.Unlock()
				},
				Config: c,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_managed_database.t", "persistence_mode", "rdb"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "effective_persistence_mode", "none"),
				),
			},
			// Returning to platform settings leaves persistence_mode="none" in the panel row;
			// neither refresh nor plan may replace the cache.
			{
				PreConfig: func() {
					m.Lock()
					m.db["parameter_group_id"] = nil
					m.Unlock()
				},
				Config:   c,
				PlanOnly: true,
			},
		},
	})
	if m.creates != 1 || m.deletes != 1 {
		t.Fatalf("creates=%d deletes=%d; want 1/1 (no replace)", m.creates, m.deletes)
	}
}

func TestUnitManagedDatabase_persistenceModeImportedNoReplace(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	m.db["parameter_group_id"] = syncPGA
	m.db["persistence_mode"] = "none"
	c := m.cfg("8", `persistence_mode = "rdb"`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: c, ResourceName: "iaas_managed_database.t", ImportState: true, ImportStateId: syncDBID, ImportStatePersist: true},
			{
				Config:      c,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Imported cache persistence_mode differs.*effective_persistence_mode.*-replace`),
			},
			{
				Config:   m.cfg("8", ""),
				PlanOnly: true,
			},
		},
	})
}

func TestUnitManagedDatabase_persistenceModeUnsetFollowsPanel(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	m.db["persistence_mode"] = "rdb"
	c := m.cfg("8", "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: c,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_managed_database.t", "persistence_mode", "rdb"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "effective_persistence_mode", "rdb"),
				),
			},
			{
				PreConfig: func() {
					m.Lock()
					m.db["persistence_mode"] = "none"
					m.Unlock()
				},
				Config: c,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_managed_database.t", "persistence_mode", "none"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "effective_persistence_mode", "none"),
				),
			},
		},
	})
}

func TestUnitManagedDatabase_persistenceModeExplicitChangeReplaces(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8", `persistence_mode = "rdb"`)},
			{
				Config:             m.cfg("8", `persistence_mode = "rdb+aof"`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("iaas_managed_database.t", plancheck.ResourceActionReplace),
					},
				},
			},
		},
	})
}

func TestUnitManagedDatabase_upgradeSameFailureTwiceViaTask(t *testing.T) {
	const diskErr = "[upgrade] There is not enough free disk space for a copy of the data."
	m := newSyncMock(t, "mysql", "8.0")
	m.db["last_error"] = diskErr
	m.onUpg = func(m *syncMock, b map[string]any) (int, map[string]any) {
		m.tasks["t1"] = map[string]any{"id": "t1", "status": "failed", "message": diskErr}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", "")},
			{
				Config:      m.cfg("8.4", `timeouts { update = "10s" }`),
				ExpectError: regexp.MustCompile(`(?s)version upgrade failed \(task t1\).*free disk space`),
			},
		},
	})
}

func TestUnitManagedDatabase_upgradeIgnoresUnrelatedLastError(t *testing.T) {
	m := newSyncMock(t, "postgresql", "16")
	polls := 0
	m.onGet = func(m *syncMock) {
		if !m.posted {
			return
		}
		polls++
		if polls == 2 {
			m.db["last_error"] = "[wal-archiver] archiving fails"
		}
		if polls >= 5 {
			m.db["engine_version"] = "17"
			m.db["last_error"] = nil
			m.tasks["t1"] = map[string]any{"id": "t1", "status": "done", "progress": 100, "message": "Upgrade completed."}
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("16", "")},
			{
				Config: m.cfg("17", ""),
				Check:  resource.TestCheckResourceAttr("iaas_managed_database.t", "engine_version", "17"),
			},
		},
	})
}

func TestUnitManagedDatabase_upgradeFallbackIgnoresUnrelatedLastError(t *testing.T) {
	m := newSyncMock(t, "postgresql", "16")
	m.taskCode = 403
	polls := 0
	m.onGet = func(m *syncMock) {
		if !m.posted {
			return
		}
		polls++
		if polls == 2 {
			m.db["last_error"] = "[wal-archiver] archiving fails"
		}
		if polls >= 5 {
			m.db["engine_version"] = "17"
			m.db["last_error"] = nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("16", "")},
			{
				Config: m.cfg("17", ""),
				Check:  resource.TestCheckResourceAttr("iaas_managed_database.t", "engine_version", "17"),
			},
		},
	})
}

func TestUnitManagedDatabase_upgradeErrorContainingTimeoutNotMisreported(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	m.taskCode = 404
	m.onGet = func(m *syncMock) {
		if m.posted {
			m.db["status"] = "error"
			m.db["last_error"] = "Initialization timed out: x"
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", "")},
			{
				Config:      m.cfg("8.4", ""),
				ExpectError: regexp.MustCompile(`(?s)version upgrade failed: Initialization\s+timed out: x`),
			},
		},
	})
}

func TestUnitManagedDatabase_firstNowDoesNotRestart(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", `parameter_group_id = "`+syncPGA+`"`)},
			{Config: m.cfg("8.0", "parameter_group_id = \""+syncPGA+"\"\n  parameter_group_restart = \"now\"")},
		},
	})
	if len(m.pgBody) != 0 {
		t.Fatalf("expected 0 PATCH calls when only adding parameter_group_restart=now, got %v", m.pgBody)
	}
}

func TestUnitManagedDatabase_parameterGroupAsyncFailNotSaved(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	m.onPG = func(m *syncMock, _ map[string]json.RawMessage, _ map[string]any) (int, map[string]any) {
		m.db["parameter_status"] = "failed"
		m.db["parameter_group_id"] = nil
		return 200, map[string]any{"success": true}
	}
	c := m.cfg("8.0", "parameter_group_id = \""+syncPGA+"\"\n  parameter_group_restart = \"now\"")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", "")},
			{
				Config:      c,
				ExpectError: regexp.MustCompile(`parameter_status is "failed"`),
			},
		},
	})
}

func TestUnitManagedDatabase_parameterGroupFailWithPreviousGroup(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	polls := 0
	m.onPG = func(m *syncMock, _ map[string]json.RawMessage, b map[string]any) (int, map[string]any) {
		if b["parameter_group_id"] == syncPGB {
			m.db["parameter_group_id"] = syncPGB
			m.db["parameter_status"] = "in_sync"
			return 200, map[string]any{"success": true}
		}
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "applying"
		polls = 0
		return 200, map[string]any{"success": true, "restarts": true}
	}
	m.onGet = func(m *syncMock) {
		if m.db["parameter_status"] == "applying" {
			polls++
			if polls >= 2 {
				m.db["parameter_group_id"] = syncPGB
				m.db["parameter_status"] = "failed"
			}
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", `parameter_group_id = "`+syncPGB+`"`)},
			{
				Config:      m.cfg("8.0", "parameter_group_id = \""+syncPGA+"\"\n  parameter_group_restart = \"now\""),
				ExpectError: regexp.MustCompile(`parameter_status is "failed"`),
			},
		},
	})
}

func TestUnitManagedDatabase_parameterGroupNullOnReadClearsState(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	x := `parameter_group_id = "` + syncPGA + `"`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", x)},
			{
				PreConfig: func() {
					m.Lock()
					m.db["parameter_group_id"] = nil
					m.Unlock()
				},
				Config: m.cfg("8.0", x),
				Check:  resource.TestCheckResourceAttr("iaas_managed_database.t", "parameter_group_id", syncPGA),
			},
		},
	})
	if len(m.pgBody) != 1 {
		t.Fatalf("expected 1 re-apply PATCH after panel cleared group to null, got %d", len(m.pgBody))
	}
}

func TestUnitManagedDatabase_removeManagedParameterGroupDetaches(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	m.onPG = func(m *syncMock, raw map[string]json.RawMessage, b map[string]any) (int, map[string]any) {
		if string(raw["parameter_group_id"]) == "null" {
			if b["restart"] != "now" {
				return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "Needs restart."}
			}
			m.db["parameter_group_id"] = nil
			m.db["parameter_status"] = nil
			return 200, map[string]any{"success": true}
		}
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "in_sync"
		return 200, map[string]any{"success": true}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", `parameter_group_id = "`+syncPGA+`"`)},
			{
				Config:      m.cfg("8.0", `parameter_group_id = ""`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`cannot be an empty string`),
			},
			{
				Config:             m.cfg("8.0", ""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config:      m.cfg("8.0", ""),
				ExpectError: regexp.MustCompile(`restart_confirmation_required|restart confirmation required`),
			},
			{
				Config: m.cfg("8.0", `parameter_group_restart = "now"`),
				Check:  resource.TestCheckNoResourceAttr("iaas_managed_database.t", "parameter_group_id"),
			},
		},
	})
	last := m.pgRaw[len(m.pgRaw)-1]
	if string(last["parameter_group_id"]) != "null" {
		t.Fatalf("expected literal JSON null parameter_group_id on detach, got %s", string(last["parameter_group_id"]))
	}
}

func TestUnitManagedDatabase_neverConfiguredGroupLeftAlone(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", "")},
			{
				PreConfig: func() {
					m.Lock()
					m.db["parameter_group_id"] = syncPGA
					m.Unlock()
				},
				Config: m.cfg("8.0", ""),
				Check:  resource.TestCheckResourceAttr("iaas_managed_database.t", "parameter_group_id", syncPGA),
			},
			{
				Config:   m.cfg("8.0", ""),
				PlanOnly: true,
			},
		},
	})
	if len(m.pgBody) != 0 {
		t.Fatalf("expected 0 PATCH calls for database that never had a group in config, got %v", m.pgBody)
	}
}

func TestUnitManagedDatabase_upgradeWithBoundParameterGroupAndTaskRunning(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	pgBusy := 2
	pwBusy := 1
	m.onUpg = func(m *syncMock, b map[string]any) (int, map[string]any) {
		if b["parameter_group_id"] == nil {
			return 422, map[string]any{"success": false, "reason": "parameter_group_version_mismatch", "message": "The parameter group is for version 8.0."}
		}
		m.db["engine_version"] = "8.4"
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "changes_waiting"
		m.tasks["t1"] = map[string]any{"id": "t1", "status": "done", "progress": 100, "message": "Upgrade completed."}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	m.onPG = func(m *syncMock, _ map[string]json.RawMessage, b map[string]any) (int, map[string]any) {
		if pgBusy > 0 {
			pgBusy--
			return 409, map[string]any{"success": false, "reason": "task_running", "message": "Another operation is running."}
		}
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "in_sync"
		return 200, map[string]any{"success": true}
	}
	m.onPW = func(m *syncMock) (int, map[string]any) {
		if pwBusy > 0 {
			pwBusy--
			return 409, map[string]any{"success": false, "reason": "task_running", "message": "Another operation is running."}
		}
		return 200, map[string]any{"success": true, "password": "rotated-after-upgrade"}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", `parameter_group_id = "`+syncPGA+`"`)},
			{
				Config: m.cfg("8.4", "parameter_group_id = \""+syncPGB+"\"\n  parameter_group_restart = \"now\"\n  reset_password = \"r1\""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_managed_database.t", "engine_version", "8.4"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "parameter_group_id", syncPGB),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "parameter_status", "in_sync"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "password", "rotated-after-upgrade"),
				),
			},
		},
	})
	if m.upBody[0]["parameter_group_id"] != syncPGB {
		t.Fatalf("upgrade body = %v, want parameter_group_id=%s", m.upBody[0], syncPGB)
	}
	if len(m.pgBody) != 3 {
		t.Fatalf("expected 3 PATCH attempts (2x 409 task_running + 1 success), got %d", len(m.pgBody))
	}
}

func TestUnitManagedDatabase_upgradeAttachesToInProgress(t *testing.T) {
	t.Run("same_version_succeeds", func(t *testing.T) {
		m := newSyncMock(t, "mysql", "8.0")
		polls := 0
		m.onUpg = func(m *syncMock, _ map[string]any) (int, map[string]any) {
			m.db["status"] = "upgrading"
			return 409, map[string]any{"success": false, "reason": "upgrade_in_progress", "message": "This database is being upgraded."}
		}
		m.onGet = func(m *syncMock) {
			if m.posted {
				polls++
				if polls >= 3 {
					m.db["status"] = "active"
					m.db["engine_version"] = "8.4"
				}
			}
		}
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: acctest.Factories,
			Steps: []resource.TestStep{
				{Config: m.cfg("8.0", "")},
				{
					Config: m.cfg("8.4", ""),
					Check:  resource.TestCheckResourceAttr("iaas_managed_database.t", "engine_version", "8.4"),
				},
			},
		})
	})

	t.Run("different_version_errors_clearly", func(t *testing.T) {
		m := newSyncMock(t, "mysql", "8.0")
		polls := 0
		m.onUpg = func(m *syncMock, _ map[string]any) (int, map[string]any) {
			m.db["status"] = "upgrading"
			return 409, map[string]any{"success": false, "reason": "upgrade_in_progress", "message": "This database is being upgraded."}
		}
		m.onGet = func(m *syncMock) {
			if m.posted {
				polls++
				if polls >= 3 {
					m.db["status"] = "active"
					m.db["engine_version"] = "8.2"
				}
			}
		}
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: acctest.Factories,
			Steps: []resource.TestStep{
				{Config: m.cfg("8.0", "")},
				{
					Config:      m.cfg("8.4", ""),
					ExpectError: regexp.MustCompile(`(?s)finished at version "8\.2"\s+instead of requested "8\.4"`),
				},
			},
		})
	})
}

func TestUnitManagedDatabase_groupEditChangesWaitingNoPatch(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	c := m.cfg("8.0", "parameter_group_id = \""+syncPGA+"\"\n  parameter_group_restart = \"now\"")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: c},
			{
				PreConfig: func() {
					m.Lock()
					m.db["parameter_status"] = "changes_waiting"
					m.Unlock()
				},
				Config: c,
			},
			{Config: c, PlanOnly: true},
		},
	})
	if len(m.pgBody) != 0 {
		t.Fatalf("expected 0 PATCH calls for changes_waiting without group id change, got %d", len(m.pgBody))
	}
}

func TestUnitDBBackupPolicy_consentBeforeCreateAndDestroyDetaches(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	const id = "35500000-2222-0000-0000-000000000001"
	var mu sync.Mutex
	attached, gone, creates, deletes, detaches := false, false, 0, 0, 0
	pol := func() map[string]any {
		dbs := []any{}
		if attached {
			dbs = append(dbs, map[string]any{"id": syncDBID})
		}
		return map[string]any{
			"id": id, "name": "b", "s3_endpoint": "https://s3.example.com", "s3_bucket": "b", "s3_region": "r",
			"full_backup_frequency": "daily", "full_backup_time": "02:00", "incremental_frequency": "none",
			"pitr_enabled": true, "retention_full_count": float64(7), "retention_incremental_days": float64(7),
			"retention_pitr_hours": float64(24), "encryption_enabled": false, "status": "active",
			"managed_databases": dbs,
		}
	}
	base := "/networking/db-backup-policy/" + id
	srv.Handle("POST", "/networking/db-backup-policies", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		creates++
		gone = false
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("GET", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if gone {
			writeJSON(w, 404, map[string]any{"error": "x"})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("PATCH", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("POST", base+"/attach", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["confirm_restart"] != true {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"})
			return
		}
		mu.Lock()
		attached = true
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("POST", base+"/detach", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["confirm_restart"] != true {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"})
			return
		}
		mu.Lock()
		detaches++
		attached = false
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("DELETE", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		deletes++
		if attached {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "policy_in_use", "message": "Detach these databases first"})
			return
		}
		gone = true
		writeJSON(w, 200, map[string]any{"success": true})
	})
	cfg := func(x string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_db_backup_policy" "t" {
  name                       = "b"
  s3_endpoint                = "https://s3.example.com"
  s3_bucket                  = "b"
  s3_region                  = "r"
  s3_access_key              = "a"
  s3_secret_key              = "s"
  full_backup_frequency      = "daily"
  full_backup_time           = "02:00"
  incremental_frequency      = "none"
  pitr_enabled               = true
  retention_full_count       = 7
  retention_incremental_days = 7
  retention_pitr_hours       = 24
  database_ids               = ["` + syncDBID + `"]
  ` + x + `
}`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg(""),
				ExpectError: regexp.MustCompile(`confirm_restart = true`),
			},
			{
				PreConfig: func() {
					mu.Lock()
					defer mu.Unlock()
					if creates != 0 {
						t.Fatalf("policy POST ran before consent check: creates=%d", creates)
					}
				},
				Config: cfg("confirm_restart = true"),
			},
			{
				Config:  cfg("confirm_restart = true"),
				Destroy: true,
			},
		},
	})
	mu.Lock()
	defer mu.Unlock()
	if creates != 1 || detaches != 1 || deletes != 1 {
		t.Fatalf("creates=%d detaches=%d deletes=%d; want 1/1/1", creates, detaches, deletes)
	}
}

func TestUnitDBBackupPolicy_destroyWithoutConsentRefusesBeforeDelete(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	const id = "35500000-2222-0000-0000-000000000002"
	var mu sync.Mutex
	attached, deletes := false, 0
	pol := func() map[string]any {
		dbs := []any{}
		if attached {
			dbs = append(dbs, map[string]any{"id": syncDBID})
		}
		return map[string]any{
			"id": id, "name": "b", "s3_endpoint": "https://s3.example.com", "s3_bucket": "b", "s3_region": "r",
			"full_backup_frequency": "daily", "full_backup_time": "02:00", "incremental_frequency": "none",
			"pitr_enabled": true, "retention_full_count": float64(7), "retention_incremental_days": float64(7),
			"retention_pitr_hours": float64(24), "encryption_enabled": false, "status": "active",
			"managed_databases": dbs,
		}
	}
	base := "/networking/db-backup-policy/" + id
	srv.Handle("POST", "/networking/db-backup-policies", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("GET", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("PATCH", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("POST", base+"/attach", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attached = true
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("POST", base+"/detach", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attached = false
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("DELETE", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		deletes++
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	cfg := func(x string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_db_backup_policy" "t" {
  name                       = "b"
  s3_endpoint                = "https://s3.example.com"
  s3_bucket                  = "b"
  s3_region                  = "r"
  s3_access_key              = "a"
  s3_secret_key              = "s"
  full_backup_frequency      = "daily"
  full_backup_time           = "02:00"
  incremental_frequency      = "none"
  pitr_enabled               = true
  retention_full_count       = 7
  retention_incremental_days = 7
  retention_pitr_hours       = 24
  database_ids               = ["` + syncDBID + `"]
  ` + x + `
}`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cfg("confirm_restart = true")},
			{Config: cfg("confirm_restart = false")},
			{
				Config:      cfg("confirm_restart = false"),
				Destroy:     true,
				ExpectError: regexp.MustCompile(`(?s)Backup policy is still in use.*confirm_restart = true`),
			},
			{
				PreConfig: func() {
					mu.Lock()
					defer mu.Unlock()
					if deletes != 0 {
						t.Fatalf("expected 0 DELETE calls without confirm_restart, got %d", deletes)
					}
				},
				Config: cfg("confirm_restart = true"),
			},
		},
	})
}

func TestUnitDBBackupPolicy_partialAttachSavesStateAndAdvisesUntaint(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	const id = "35500000-2222-0000-0000-000000000003"
	var mu sync.Mutex
	attached := map[string]bool{}
	creates, deletes := 0, 0
	failOnce := true
	pol := func() map[string]any {
		dbs := []any{}
		for k := range attached {
			dbs = append(dbs, map[string]any{"id": k})
		}
		return map[string]any{
			"id": id, "name": "b", "s3_endpoint": "https://s3.example.com", "s3_bucket": "b", "s3_region": "r",
			"full_backup_frequency": "daily", "full_backup_time": "02:00", "incremental_frequency": "none",
			"pitr_enabled": true, "retention_full_count": float64(7), "retention_incremental_days": float64(7),
			"retention_pitr_hours": float64(24), "encryption_enabled": false, "status": "active",
			"managed_databases": dbs,
		}
	}
	base := "/networking/db-backup-policy/" + id
	srv.Handle("POST", "/networking/db-backup-policies", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		creates++
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("GET", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("PATCH", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("POST", base+"/attach", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		defer mu.Unlock()
		dbID, _ := b["managed_database_id"].(string)
		if failOnce {
			failOnce = false
			writeJSON(w, 500, map[string]any{"success": false, "message": "temporary node error"})
			return
		}
		attached[dbID] = true
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("POST", base+"/detach", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		delete(attached, b["managed_database_id"].(string))
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("DELETE", base, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		deletes++
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_db_backup_policy" "t" {
  name                       = "b"
  s3_endpoint                = "https://s3.example.com"
  s3_bucket                  = "b"
  s3_region                  = "r"
  s3_access_key              = "a"
  s3_secret_key              = "s"
  full_backup_frequency      = "daily"
  full_backup_time           = "02:00"
  incremental_frequency      = "none"
  pitr_enabled               = true
  retention_full_count       = 7
  retention_incremental_days = 7
  retention_pitr_hours       = 24
  database_ids               = ["` + syncDBID + `"]
  confirm_restart            = true
}`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)Backup policy created, but some databases failed to attach.*untaint`),
			},
			{
				Config: cfg,
				Check:  resource.TestCheckResourceAttr("iaas_db_backup_policy.t", "database_ids.#", "1"),
			},
		},
	})
	mu.Lock()
	defer mu.Unlock()
	// OpenTofu marks any Create that returns an error diagnostic as tainted, so
	// recovery without running untaint replaces the policy; consent failures are
	// caught in ModifyPlan before POST and never reach this path.
	if creates != 2 || deletes != 2 {
		t.Fatalf("creates=%d deletes=%d; want 2/2 (tainted on runtime attach error)", creates, deletes)
	}
}

// resourceValue builds a value of the schema of r with every attribute null
// except set, for calling a method of the resource directly.
func resourceValue(t *testing.T, r fwresource.Resource, set map[string]any) (rschema.Schema, tftypes.Value) {
	t.Helper()
	var resp fwresource.SchemaResponse
	r.Schema(context.Background(), fwresource.SchemaRequest{}, &resp)
	typ := resp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	values := map[string]tftypes.Value{}
	for name, attrType := range typ.AttributeTypes {
		values[name] = tftypes.NewValue(attrType, set[name])
	}
	return resp.Schema, tftypes.NewValue(typ, values)
}

// Without a timeouts block an upgrade waits six hours. The deadline of the call
// ends the wait at once, and the message names the timeout that was in force.
func TestUnitManagedDatabase_upgradeWithoutTimeoutsBlockWaitsSixHours(t *testing.T) {
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	srv := acctest.NewMockServer(t)
	srv.HandleJSON("GET", "/database/"+syncDBID, http.StatusOK,
		`{"success":true,"managed_database":{"id":"`+syncDBID+`","engine_version":"8.0","status":"upgrading"}}`)
	srv.HandleJSON("POST", "/database/"+syncDBID+"/upgrade", http.StatusOK, `{"success":true,"task_id":"t1"}`)
	srv.HandleJSON("GET", "/task/t1", http.StatusOK, `{"success":true,"task":{"id":"t1","status":"started"}}`)

	r := resources.NewManagedDatabaseResource().(fwresource.ResourceWithConfigure)
	r.Configure(context.Background(), fwresource.ConfigureRequest{ProviderData: client.New(srv.Endpoint(), "t", 5*time.Second, false)}, &fwresource.ConfigureResponse{})
	at := func(version string) (rschema.Schema, tftypes.Value) {
		return resourceValue(t, r, map[string]any{"id": syncDBID, "engine": "mysql", "engine_version": version, "db_plan_id": syncPlanID})
	}
	schema, before := at("8.0")
	_, after := at("8.4")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp := fwresource.UpdateResponse{State: tfsdk.State{Schema: schema, Raw: before}}
	r.Update(ctx, fwresource.UpdateRequest{
		State:  tfsdk.State{Schema: schema, Raw: before},
		Plan:   tfsdk.Plan{Schema: schema, Raw: after},
		Config: tfsdk.Config{Schema: schema, Raw: after},
	}, &resp)

	if errs := resp.Diagnostics.Errors(); len(errs) != 1 || !strings.Contains(errs[0].Detail(), "stopped waiting after 6h0m0s") {
		t.Fatalf("diagnostics = %v; want a wait of 6h0m0s", resp.Diagnostics)
	}
}

func TestUnitManagedDatabase_upgradeShortTimeoutSaysItContinues(t *testing.T) {
	m := newSyncMock(t, "mysql", "8.0")
	m.onUpg = func(m *syncMock, _ map[string]any) (int, map[string]any) {
		m.db["status"] = "upgrading"
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8.0", "")},
			{
				Config:      m.cfg("8.4", `timeouts { update = "40ms" }`),
				ExpectError: regexp.MustCompile(`(?s)stopped waiting after 40ms.*t1.*continues running in the background.*refresh.*apply`),
			},
		},
	})
}

func TestUnitDBParameterGroup_updateWarnsNoAutoApply(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	const pgID = "35500000-3333-0000-0000-000000000001"
	var mu sync.Mutex
	params := map[string]any{"max_connections": "100"}
	patches := 0
	pg := func() map[string]any {
		return map[string]any{"id": pgID, "name": "g1", "engine": "mysql", "parameters": params}
	}
	srv.Handle("POST", "/db/parameter-groups", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "parameter_group": pg()})
	})
	srv.Handle("GET", "/db/parameter-groups", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "parameter_groups": []any{pg()}})
	})
	srv.Handle("PATCH", "/db/parameter-group/"+pgID, func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		patches++
		if p, ok := b["parameters"].(map[string]any); ok {
			params = p
		}
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "parameter_group": pg(), "databases_waiting": 2})
	})
	srv.Handle("DELETE", "/db/parameter-group/"+pgID, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true})
	})
	cfg := func(mc string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + fmt.Sprintf(`
resource "iaas_db_parameter_group" "g" {
  name       = "g1"
  engine     = "mysql"
  parameters = { max_connections = %q }
}`, mc)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cfg("100")},
			{
				Config: cfg("200"),
				Check:  resource.TestCheckResourceAttr("iaas_db_parameter_group.g", "parameters.max_connections", "200"),
			},
		},
	})
	if patches != 1 {
		t.Fatalf("patches = %d; want 1", patches)
	}

	// The step runner does not show warnings, so the same change goes to Update.
	r := resources.NewDBParameterGroupResource().(fwresource.ResourceWithConfigure)
	r.Configure(context.Background(), fwresource.ConfigureRequest{ProviderData: client.New(srv.Endpoint(), "t", 5*time.Second, false)}, &fwresource.ConfigureResponse{})
	group := func(maxConnections string) (rschema.Schema, tftypes.Value) {
		return resourceValue(t, r, map[string]any{"id": pgID, "name": "g1", "engine": "mysql",
			"parameters": map[string]tftypes.Value{"max_connections": tftypes.NewValue(tftypes.String, maxConnections)}})
	}
	schema, before := group("100")
	_, after := group("200")
	resp := fwresource.UpdateResponse{State: tfsdk.State{Schema: schema, Raw: before}}
	r.Update(context.Background(), fwresource.UpdateRequest{
		State: tfsdk.State{Schema: schema, Raw: before},
		Plan:  tfsdk.Plan{Schema: schema, Raw: after},
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if warnings := resp.Diagnostics.Warnings(); len(warnings) != 1 || !strings.Contains(warnings[0].Detail(), "2 database(s)") {
		t.Fatalf("warnings = %v; want one that names 2 database(s)", warnings)
	}
}

// detachChangesEverything is a detach (or a repeated apply) after which the panel
// reports another value for every attribute it can change on its own.
func detachChangesEverything(group any, status any) func(*syncMock, map[string]json.RawMessage, map[string]any) (int, map[string]any) {
	return func(m *syncMock, _ map[string]json.RawMessage, _ map[string]any) (int, map[string]any) {
		m.db["parameter_group_id"] = group
		m.db["parameter_status"] = status
		m.db["persistence_mode"] = "rdb"
		m.db["last_error"] = nil
		m.db["error_acknowledged"] = true
		m.db["status"] = "active"
		m.db["role"] = "primary"
		m.db["instance"] = map[string]any{"pending_restart": true}
		return 200, map[string]any{"success": true}
	}
}

// unsettle gives the server other values than the ones a detach ends with.
func unsettle(m *syncMock) {
	m.db["parameter_status"] = "in_sync"
	m.db["persistence_mode"] = "none"
	m.db["last_error"] = "an older failure"
	m.db["error_acknowledged"] = false
	m.db["status"] = "error"
	m.db["role"] = "standalone"
	m.db["instance"] = map[string]any{"pending_restart": false}
}

// Removing only the parameter_group_id line changes nothing else in the
// configuration, so the plan must still leave room for what the detach changes.
func TestUnitManagedDatabase_removeOnlyTheParameterGroupLine(t *testing.T) {
	for _, tc := range []struct {
		name, restart string
		after         any
	}{
		{"detached", "", nil},
		{"saved for the next restart", `parameter_group_restart = "later"`, "restart_pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newSyncMock(t, "mysql", "8.0")
			with := m.cfg("8.0", fmt.Sprintf("parameter_group_id = %q\n  %s", syncPGA, tc.restart))
			without := m.cfg("8.0", tc.restart)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories,
				Steps: []resource.TestStep{
					{PreConfig: func() { m.Lock(); m.db["parameter_status"] = "in_sync"; m.Unlock() }, Config: with},
					{
						PreConfig: func() {
							m.Lock()
							m.onPG = func(m *syncMock, _ map[string]json.RawMessage, _ map[string]any) (int, map[string]any) {
								m.db["parameter_group_id"] = nil
								m.db["parameter_status"] = tc.after
								return 200, map[string]any{"success": true}
							}
							m.Unlock()
						},
						Config: without,
						Check:  resource.TestCheckNoResourceAttr("iaas_managed_database.t", "parameter_group_id"),
					},
					{Config: without, PlanOnly: true},
				},
			})
			if len(m.pgBody) != 1 {
				t.Fatalf("PATCHes = %v; want one detach", m.pgBody)
			}
		})
	}
}

// The same for a cache, with every attribute the panel can change on its own.
func TestUnitManagedDatabase_removeOnlyTheParameterGroupOfACache(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	with := m.cfg("8", fmt.Sprintf("persistence_mode = \"rdb\"\n  parameter_group_id = %q", syncPGA))
	without := m.cfg("8", `persistence_mode = "rdb"`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{PreConfig: func() { m.Lock(); unsettle(m); m.db["status"] = "active"; m.Unlock() }, Config: with},
			{
				PreConfig: func() {
					m.Lock()
					unsettle(m)
					m.onPG = detachChangesEverything(nil, nil)
					m.Unlock()
				},
				Config: without,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("iaas_managed_database.t", "parameter_status"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "effective_persistence_mode", "rdb"),
					resource.TestCheckResourceAttr("iaas_managed_database.t", "restart_required", "true"),
				),
			},
			{Config: without, PlanOnly: true},
		},
	})
}

// A group apply that is only repeated (the configuration and the refreshed state
// already agree) can change the same attributes.
func TestUnitManagedDatabase_repeatedParameterGroupApplyCanChangeServerValues(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	a := m.cfg("8", fmt.Sprintf("persistence_mode = \"rdb\"\n  parameter_group_id = %q", syncPGA))
	b := m.cfg("8", fmt.Sprintf("persistence_mode = \"rdb\"\n  parameter_group_id = %q", syncPGB))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: a},
			{
				PreConfig: func() {
					m.Lock()
					m.onPG = func(*syncMock, map[string]json.RawMessage, map[string]any) (int, map[string]any) {
						return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"}
					}
					m.Unlock()
				},
				Config:      b,
				ExpectError: regexp.MustCompile(`restart`),
			},
			{
				PreConfig: func() {
					m.Lock()
					unsettle(m)
					m.db["parameter_group_id"] = syncPGB
					m.db["parameter_status"] = "changes_waiting"
					m.onPG = detachChangesEverything(syncPGB, "in_sync")
					m.Unlock()
				},
				Config: b,
				Check:  resource.TestCheckResourceAttr("iaas_managed_database.t", "parameter_status", "in_sync"),
			},
			{Config: b, PlanOnly: true},
		},
	})
}

// groupWritesMode is a panel that writes the persistence mode a parameter group
// carries into the cache's own persistence_mode when it applies that group.
func groupWritesMode(mode string) func(*syncMock, map[string]json.RawMessage, map[string]any) (int, map[string]any) {
	return func(m *syncMock, _ map[string]json.RawMessage, b map[string]any) (int, map[string]any) {
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "in_sync"
		m.db["persistence_mode"] = mode
		return 200, map[string]any{"success": true, "restart_pending": false}
	}
}

// followsMode is a PlanOnly-checked state in which a cache left without
// persistence_mode in configuration shows the mode the panel now holds.
func followsMode(mode string) resource.TestCheckFunc {
	return resource.ComposeAggregateTestCheckFunc(
		resource.TestCheckResourceAttr("iaas_managed_database.t", "persistence_mode", mode),
		resource.TestCheckResourceAttr("iaas_managed_database.t", "effective_persistence_mode", mode),
	)
}

// A cache created without persistence_mode follows the panel, so attaching a
// group that carries another mode must not end in an inconsistent result.
func TestUnitManagedDatabase_attachedGroupChangesTheModeOfACache(t *testing.T) {
	for name, group := range map[string]string{
		"id in configuration":        fmt.Sprintf("parameter_group_id = %q", syncPGA),
		"id known only during apply": "parameter_group_id = terraform_data.g.output",
	} {
		t.Run(name, func(t *testing.T) {
			m := newSyncMock(t, "valkey", "8")
			m.db["persistence_mode"] = "rdb"
			m.onPG = groupWritesMode("rdb+aof")
			with := m.cfg("8", group)
			if name == "id known only during apply" {
				with += fmt.Sprintf("\nresource \"terraform_data\" \"g\" {\n  input = %q\n}", syncPGA)
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories,
				Steps: []resource.TestStep{
					{Config: m.cfg("8", ""), Check: followsMode("rdb")},
					{Config: with, Check: followsMode("rdb+aof")},
					{Config: with, PlanOnly: true},
				},
			})
		})
	}
}

// The same when an apply that was refused is only repeated.
func TestUnitManagedDatabase_repeatedGroupApplyChangesTheModeOfACache(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	m.db["persistence_mode"] = "rdb"
	a := m.cfg("8", fmt.Sprintf("parameter_group_id = %q", syncPGA))
	b := m.cfg("8", fmt.Sprintf("parameter_group_id = %q", syncPGB))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: a},
			{
				PreConfig: func() {
					m.Lock()
					m.onPG = func(*syncMock, map[string]json.RawMessage, map[string]any) (int, map[string]any) {
						return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"}
					}
					m.Unlock()
				},
				Config:      b,
				ExpectError: regexp.MustCompile(`restart`),
			},
			{
				PreConfig: func() {
					m.Lock()
					m.db["parameter_group_id"] = syncPGB
					m.onPG = groupWritesMode("rdb+aof")
					m.Unlock()
				},
				Config: b,
				Check:  followsMode("rdb+aof"),
			},
			{Config: b, PlanOnly: true},
		},
	})
}

// With "later" the panel keeps the mode until the restart, which the move to
// "now" sends.
func TestUnitManagedDatabase_laterThenNowChangesTheModeOfACache(t *testing.T) {
	m := newSyncMock(t, "valkey", "8")
	m.db["persistence_mode"] = "rdb"
	later := m.cfg("8", fmt.Sprintf("parameter_group_id = %q\n  parameter_group_restart = \"later\"", syncPGA))
	now := m.cfg("8", fmt.Sprintf("parameter_group_id = %q\n  parameter_group_restart = \"now\"", syncPGA))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: m.cfg("8", "")},
			{
				PreConfig: func() {
					m.Lock()
					m.onPG = func(m *syncMock, _ map[string]json.RawMessage, b map[string]any) (int, map[string]any) {
						m.db["parameter_group_id"] = b["parameter_group_id"]
						m.db["parameter_status"] = "restart_pending"
						return 200, map[string]any{"success": true, "restart_pending": true}
					}
					m.Unlock()
				},
				Config: later,
				Check:  followsMode("rdb"),
			},
			{
				PreConfig: func() { m.Lock(); m.onPG = groupWritesMode("rdb+aof"); m.Unlock() },
				Config:    now,
				Check:     followsMode("rdb+aof"),
			},
			{Config: now, PlanOnly: true},
		},
	})
}
