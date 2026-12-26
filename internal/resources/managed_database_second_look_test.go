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
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/resources"
)

const pid = "35500000-1111-0000-0000-000000000001"
const pgA = "35500000-1111-0000-0000-0000000000aa"

type pm struct {
	sync.Mutex
	srv      *acctest.MockServer
	db       map[string]any
	gone     bool
	posted   bool
	onGet    func(m *pm)
	onUpg    func(m *pm, b map[string]any) (int, map[string]any)
	onPG     func(m *pm, b map[string]any) (int, map[string]any)
	pgBody   []map[string]any
	upBody   []map[string]any
	start    time.Time
	task     map[string]any
	taskCode int
}

func newPM(t *testing.T, engine, ver string) *pm {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	m := &pm{srv: acctest.NewMockServer(t)}
	m.db = map[string]any{"id": pid, "name": "p", "engine": engine, "engine_version": ver, "status": "active",
		"db_plan_id": "35500000-1111-0000-0000-000000000002", "vpc_id": "35500000-1111-0000-0000-000000000003", "vpc_subnet_id": "35500000-1111-0000-0000-000000000004",
		"hypervisor_group_id": "", "port": float64(3306), "admin_user": "dbadmin", "role": "primary", "last_error": nil, "error_acknowledged": true,
		"parameter_group_id": nil, "parameter_status": nil, "resize_pending": false}
	p := "/database/" + pid
	m.taskCode = 200
	m.srv.Handle("GET", "/task/t1", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		if m.onGet != nil {
			m.onGet(m)
		}
		if m.taskCode != 200 {
			writeJSON(w, m.taskCode, map[string]any{"message": "no"})
			return
		}
		tk := map[string]any{"id": "t1", "status": "started", "progress": 10, "message": "working"}
		for k, v := range m.task {
			tk[k] = v
		}
		writeJSON(w, 200, map[string]any{"success": true, "task": tk})
	})
	rd := func(r *http.Request) map[string]any {
		b := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&b)
		return b
	}
	m.srv.Handle("POST", "/databases", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		b := rd(r)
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
		m.gone = true
		m.Unlock()
		writeJSON(w, 200, map[string]any{"success": true})
	})
	m.srv.Handle("POST", p+"/upgrade", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		b := rd(r)
		m.upBody = append(m.upBody, b)
		m.posted = true
		m.start = time.Now()
		c, o := 200, map[string]any{"success": true, "task_id": "t1"}
		if m.onUpg != nil {
			c, o = m.onUpg(m, b)
		}
		writeJSON(w, c, o)
	})
	m.srv.Handle("PATCH", p+"/parameter-group", func(w http.ResponseWriter, r *http.Request) {
		m.Lock()
		defer m.Unlock()
		b := rd(r)
		m.pgBody = append(m.pgBody, b)
		c, o := 200, map[string]any{"success": true, "restart_pending": false}
		if m.onPG != nil {
			c, o = m.onPG(m, b)
		} else {
			m.db["parameter_group_id"] = b["parameter_group_id"]
		}
		writeJSON(w, c, o)
	})
	return m
}

func (m *pm) cfg(ver, extra string) string {
	return acctest.ProviderConfig(m.srv.Endpoint()) + fmt.Sprintf(`
resource "iaas_managed_database" "t" {
  name="p"
  engine=%q
  engine_version=%q
  db_plan_id="35500000-1111-0000-0000-000000000002"
  vpc_id="35500000-1111-0000-0000-000000000003"
  vpc_subnet_id="35500000-1111-0000-0000-000000000004"
  %s
}`, m.db["engine"], ver, extra)
}

func run(t *testing.T, steps ...resource.TestStep) {
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: acctest.Factories, Steps: steps})
}

const R = "iaas_managed_database.t"
const pgB = "35500000-1111-0000-0000-0000000000bb"
const disk = "[upgrade] There is not enough free disk space for a copy of the data."

func grp(id, r string) string {
	x := `parameter_group_id = "` + id + `"`
	if r != "" {
		x += "\n  parameter_group_restart = \"" + r + "\""
	}
	return x
}

func act(a plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(R, a)}}
}

func re(s string) *regexp.Regexp {
	return regexp.MustCompile("(?s)" + strings.ReplaceAll(s, " ", `[\s│]+`))
}

func TestR01_B2_SameFailureTwice(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.db["last_error"] = disk
	m.task = nil
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		m.task = map[string]any{"status": "failed", "message": disk}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{Config: m.cfg("8.4", `timeouts { update = "90s" }`), ExpectError: re(`not enough free disk`)},
	)
}

func TestR01b_B2_StuckTaskThenErrorThenLateSuccess(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["status"] = "error"
		m.db["last_error"] = "[upgrade] stuck"
		m.task = map[string]any{"status": "failed", "message": "[upgrade] stuck"}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{Config: m.cfg("8.4", ""), ExpectError: re(`stuck`)},
		resource.TestStep{PreConfig: func() {
			m.Lock()
			m.db["status"] = "active"
			m.db["engine_version"] = "8.4"
			m.db["last_error"] = nil
			m.Unlock()
		}, Config: m.cfg("8.4", "")},
	)
	if len(m.upBody) != 1 {
		t.Fatal(m.upBody)
	}
}

func TestR01c_TaskUnreadable(t *testing.T) {
	for _, code := range []int{403, 404} {
		m := newPM(t, "mysql", "8.0")
		m.taskCode = code
		n := 0
		m.onGet = func(m *pm) {
			if m.posted {
				n++
				if n > 8 {
					m.db["engine_version"] = "8.4"
				}
			}
		}
		run(t, resource.TestStep{Config: m.cfg("8.0", "")}, resource.TestStep{Config: m.cfg("8.4", "")})
	}
}

func TestR02_M2_Unrelated(t *testing.T) {
	m := newPM(t, "postgresql", "16")
	n := 0
	m.onGet = func(m *pm) {
		if m.posted {
			n++
			if n == 3 {
				m.db["last_error"] = "[wal-archiver] archiving fails"
			}
			if n > 30 {
				m.db["engine_version"] = "17"
				m.task = map[string]any{"status": "done"}
			}
		}
	}
	run(t, resource.TestStep{Config: m.cfg("16", "")}, resource.TestStep{Config: m.cfg("17", "")})
}

func TestR03_B3_Timeout(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{Config: m.cfg("8.4", `timeouts { update = "1s" }`), ExpectError: re(`continues running in the background`)},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["engine_version"] = "8.4"; m.Unlock() }, Config: m.cfg("8.4", "")},
	)
}

func TestR04_B5(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "now"))},
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "later"))},
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "now"))},
	)
	if len(m.pgBody) != 0 {
		t.Fatalf("PATCHes %v", m.pgBody)
	}
	m = newPM(t, "mysql", "8.0")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "later"))},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_status"] = "restart_pending"; m.Unlock() }, Config: m.cfg("8.0", grp(pgA, "now"))},
	)
	if len(m.pgBody) != 1 {
		t.Fatalf("PATCHes %v", m.pgBody)
	}
}

func failing(m *pm, prev any) {
	left := 0
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "applying"
		left = 3
		return 200, map[string]any{"success": true, "restarts": true}
	}
	m.onGet = func(m *pm) {
		if left > 0 {
			left--
			if left == 0 {
				m.db["parameter_status"] = "failed"
				m.db["parameter_group_id"] = prev
			}
		}
	}
}

func TestR05_H1_AsyncFail(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	failing(m, pgB)
	c := m.cfg("8.0", grp(pgA, "now"))
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgB, ""))},
		resource.TestStep{Config: c, ExpectError: re(`previous settings remain`)},
		resource.TestStep{Config: c, ExpectError: re(`previous settings remain`)},
		resource.TestStep{PreConfig: func() {
			m.Lock()
			m.onGet = nil
			m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
				m.db["parameter_status"] = "in_sync"
				m.db["parameter_group_id"] = b["parameter_group_id"]
				return 200, map[string]any{"success": true}
			}
			m.Unlock()
		}, Config: c},
	)
	if len(m.pgBody) != 3 {
		t.Fatalf("PATCHes %d", len(m.pgBody))
	}
}

// N4: later -> now failure keeps prior parameter_group_restart so the next plan
// shows the retry instead of returning green with failed settings.
func TestR05b_LaterToNowFails_RetryIsPossible(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	c := m.cfg("8.0", grp(pgA, "now"))
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "later"))},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_status"] = "restart_pending"; failing(m, pgA); m.Unlock() }, Config: c, ExpectError: re(`previous settings remain`)},
		resource.TestStep{Config: c, PlanOnly: true, ExpectNonEmptyPlan: true},
	)
}

func TestR06_B1_GroupAway(t *testing.T) {
	m := newPM(t, "valkey", "8")
	c := m.cfg("8", `persistence_mode = "rdb"`)
	run(t,
		resource.TestStep{Config: c},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_group_id"] = pgA; m.db["persistence_mode"] = "none"; m.Unlock() }, Config: c, PlanOnly: true},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_group_id"] = nil; m.Unlock() }, Config: c, PlanOnly: true},
		resource.TestStep{Config: m.cfg("8", `persistence_mode = "rdb+aof"`), PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: resource.ConfigPlanChecks{
			PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectResourceAction(R, plancheck.ResourceActionReplace)},
		}},
	)
}

// N2 + N7: unset at create, later written matching server, then server shifts
// with no group attached: refuses automatic replace and points to tofu taint.
func TestR06b_B1_UnsetThenSetThenGroupAway(t *testing.T) {
	m := newPM(t, "valkey", "8")
	m.db["persistence_mode"] = "rdb"
	c := m.cfg("8", `persistence_mode = "rdb"`)
	run(t,
		resource.TestStep{Config: m.cfg("8", "")},
		resource.TestStep{Config: c},
		resource.TestStep{
			PreConfig:   func() { m.Lock(); m.db["persistence_mode"] = "none"; m.Unlock() },
			Config:      c,
			PlanOnly:    true,
			ExpectError: re(`tofu taint`),
		},
	)
}

// N2: when persistence_mode is set alongside another edit so Update runs,
// Update records the configured origin so a later server shift never replaces.
func TestR06c_B1_SetWithOtherEditThenGroupAway(t *testing.T) {
	m := newPM(t, "valkey", "8")
	m.db["persistence_mode"] = "rdb"
	c := m.cfg("8", "persistence_mode = \"rdb\"\n  reset_password = \"1\"")
	m.srv.Handle("POST", "/database/"+pid+"/reset-password", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "password": "x"})
	})
	run(t,
		resource.TestStep{Config: m.cfg("8", "")},
		resource.TestStep{Config: c},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["persistence_mode"] = "none"; m.Unlock() }, Config: c, PlanOnly: true},
	)
}

func TestR07_H2_Remove(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		if b["restart"] == nil {
			return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"}
		}
		m.db["parameter_group_id"] = b["parameter_group_id"]
		return 200, map[string]any{"success": true}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: m.cfg("8.0", ""), ExpectError: re(`restart`)},
		resource.TestStep{Config: m.cfg("8.0", `parameter_group_restart = "now"`), ConfigPlanChecks: act(plancheck.ResourceActionUpdate), Check: resource.TestCheckNoResourceAttr(R, "parameter_group_id")},
		resource.TestStep{Config: m.cfg("8.0", `parameter_group_restart = "now"`), PlanOnly: true},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_group_id"] = pgB; m.Unlock() }, Config: m.cfg("8.0", `parameter_group_restart = "now"`), PlanOnly: true},
	)
}

// N6: an upgraded/adopted state with parameter_group_id already configured plans
// "No changes" (no update just for the private mark); the mark is written when
// another update runs anyway.
func TestR07b_H2_AdoptedThenRemoved(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_group_id"] = pgA; m.Unlock() }, Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "")), PlanOnly: true},
		resource.TestStep{Config: m.cfg("8.0", ""), PlanOnly: true},
	)
	if len(m.pgBody) != 0 {
		t.Fatalf("expected no PATCH, got %v", m.pgBody)
	}
}

func upOK(m *pm) {
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["engine_version"] = "8.4"
		m.task = map[string]any{"status": "done"}
		if g := b["parameter_group_id"]; g != nil {
			m.db["parameter_group_id"] = g
			m.db["parameter_status"] = "changes_waiting"
		}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
}

func TestR08_B4_Both(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	upOK(m)
	run(t, resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))}, resource.TestStep{Config: m.cfg("8.4", grp(pgB, "now"))})
	if len(m.pgBody) != 1 || m.upBody[0]["parameter_group_id"] != pgB {
		t.Fatalf("up=%v pg=%v", m.upBody, m.pgBody)
	}
}

// N3: version + group upgrade where PATCH refuses for lack of consent keeps the
// apply open in private state so adding consent actually sends PATCH.
func TestR08b_B4_NoConsentThenConsent(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	upOK(m)
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		if b["restart"] == nil {
			return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"}
		}
		m.db["parameter_status"] = "in_sync"
		return 200, map[string]any{"success": true}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: m.cfg("8.4", grp(pgB, "")), ExpectError: re(`parameter_group_restart = "now"`)},
		resource.TestStep{Config: m.cfg("8.4", grp(pgB, "now"))},
		resource.TestStep{Config: m.cfg("8.4", grp(pgB, "now")), PlanOnly: true},
	)
	if m.db["parameter_status"] != "in_sync" {
		t.Fatal("group attached, never applied; following the error text sent nothing")
	}
}

// N3 + N8: task_running timeout after upgrade surfaces the wrapper message and
// leaves the apply open so the next apply sends PATCH.
func TestR08c_B4_BusyAfterUpgradeThenApplyAgain(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	upOK(m)
	busy := true
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		if busy {
			return 409, map[string]any{"success": false, "reason": "task_running", "message": "Another operation is running"}
		}
		m.db["parameter_status"] = "in_sync"
		return 200, map[string]any{"success": true}
	}
	c := m.cfg("8.4", grp(pgB, "now")+"\n  timeouts { update = \"2s\" }")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: c, ExpectError: re(`another operation stayed running`)},
		resource.TestStep{PreConfig: func() { m.Lock(); busy = false; m.Unlock() }, Config: c},
		resource.TestStep{Config: c, PlanOnly: true},
	)
	if m.db["parameter_status"] != "in_sync" {
		t.Fatal("second apply sent nothing: group attached, never applied")
	}
}

func TestR09_M4_BusyThenFree(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	upOK(m)
	n := 0
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		n++
		if n < 4 {
			return 409, map[string]any{"success": false, "reason": "task_running", "message": "x"}
		}
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "in_sync"
		return 200, map[string]any{"success": true}
	}
	run(t, resource.TestStep{Config: m.cfg("8.0", "")}, resource.TestStep{Config: m.cfg("8.4", grp(pgA, "now"))})
}

func TestR10_M3_SecondApplyWaits(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	n := 0
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		if len(m.upBody) > 1 {
			n = 1
			return 409, map[string]any{"success": false, "reason": "upgrade_in_progress", "message": "wait"}
		}
		m.db["status"] = "upgrading"
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	m.onGet = func(m *pm) {
		if n > 0 {
			n++
			if n > 10 {
				m.db["status"] = "active"
				m.db["engine_version"] = "8.4"
			}
		}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{Config: m.cfg("8.4", `timeouts { update = "1s" }`), ExpectError: re(`continues running`)},
		resource.TestStep{Config: m.cfg("8.4", "")},
	)
}

func TestU1_UpgradeSuccessAfterSomePolls(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	polls := 0
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["status"] = "upgrading"
		m.task = map[string]any{"status": "started", "progress": 10, "message": "upgrading"}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	m.onGet = func(m *pm) {
		if !m.posted {
			return
		}
		polls++
		if polls >= 4 {
			m.db["status"] = "active"
			m.db["engine_version"] = "8.4"
			m.db["last_error"] = nil
			m.task = map[string]any{"status": "done", "progress": 100, "message": "done"}
		}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{
			Config: m.cfg("8.4", ""),
			Check:  resource.TestCheckResourceAttr("iaas_managed_database.t", "engine_version", "8.4"),
		},
	)
	if polls < 4 {
		t.Fatalf("expected at least 4 polls before success, got %d", polls)
	}
}

func TestU2_UpgradeWentBackWithLastError(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	polls := 0
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["status"] = "upgrading"
		m.task = map[string]any{"status": "started", "progress": 20, "message": "upgrading"}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	m.onGet = func(m *pm) {
		if !m.posted {
			return
		}
		polls++
		if polls >= 3 {
			m.db["status"] = "active"
			m.db["engine_version"] = "8.0"
			m.db["last_error"] = "rolled back after precheck failure"
			m.task = map[string]any{"status": "done", "progress": 100, "message": "finished"}
		}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{Config: m.cfg("8.4", `timeouts { update = "30s" }`), ExpectError: re(`version upgrade ended at version .*rolled back after precheck failure`)},
	)
}

func TestU3_UpgradeUnsupportedPath(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		return 422, map[string]any{"success": false, "reason": "unsupported_upgrade_path", "message": "Cannot upgrade 8.0 to 9.9."}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{Config: m.cfg("9.9", ""), ExpectError: re(`Cannot upgrade 8\.0 to 9\.9`)},
	)
	if len(m.upBody) != 1 {
		t.Fatalf("expected 1 upgrade attempt for 422 refusal, got %d", len(m.upBody))
	}
}

// N7: import mismatch message directs to tofu taint (not -replace).
func TestR13_B1_Import(t *testing.T) {
	m := newPM(t, "valkey", "8")
	m.db["parameter_group_id"] = pgA
	m.db["persistence_mode"] = "none"
	c := m.cfg("8", `persistence_mode = "rdb"`)
	run(t,
		resource.TestStep{Config: c, ResourceName: R, ImportState: true, ImportStateId: pid, ImportStatePersist: true},
		resource.TestStep{Config: c, PlanOnly: true, ExpectError: re(`Imported cache persistence_mode differs.*tofu taint`)},
		resource.TestStep{Config: m.cfg("8", "")},
	)
}

func TestR15_GroupClearedInPanel(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_group_id"] = nil; m.Unlock() }, Config: m.cfg("8.0", grp(pgA, ""))},
	)
	if len(m.pgBody) != 1 {
		t.Fatal(m.pgBody)
	}
}

func TestR12_PolicyKnownID(t *testing.T)   { policy(t, `"`+pid+`"`) }
func TestR12_PolicyReference(t *testing.T) { policy(t, "iaas_managed_database.t.id") }

func policy(t *testing.T, ref string) {
	m := newPM(t, "mysql", "8.0")
	m.db["engine"] = "mysql"
	const id = "35500000-2222-0000-0000-000000000001"
	attached, gone, dels, creates, atts, dets, refuse := false, false, 0, 0, 0, 0, true
	pol := func() map[string]any {
		dbs := []any{}
		if attached {
			dbs = append(dbs, map[string]any{"id": pid})
		}
		return map[string]any{"id": id, "name": "b", "s3_endpoint": "https://s3.example.com", "s3_bucket": "b", "s3_region": "r", "full_backup_frequency": "daily", "full_backup_time": "02:00",
			"incremental_frequency": "none", "pitr_enabled": true, "retention_full_count": float64(7), "retention_incremental_days": float64(7), "retention_pitr_hours": float64(24), "encryption_enabled": false, "status": "active", "managed_databases": dbs}
	}
	base := "/networking/db-backup-policy/" + id
	srv := m.srv
	srv.Handle("POST", "/networking/db-backup-policies", func(w http.ResponseWriter, r *http.Request) {
		creates++
		gone = false
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("GET", base, func(w http.ResponseWriter, r *http.Request) {
		if gone {
			writeJSON(w, 404, map[string]any{"error": "x"})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("PATCH", base, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "policy": pol()})
	})
	srv.Handle("POST", base+"/attach", func(w http.ResponseWriter, r *http.Request) {
		atts++
		if refuse {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "backup_setup_running", "message": "busy"})
			return
		}
		attached = true
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("POST", base+"/detach", func(w http.ResponseWriter, r *http.Request) {
		dets++
		attached = false
		writeJSON(w, 200, map[string]any{"success": true})
	})
	srv.Handle("DELETE", base, func(w http.ResponseWriter, r *http.Request) {
		dels++
		if attached {
			writeJSON(w, 409, map[string]any{"success": false, "reason": "policy_in_use", "message": "in use"})
			return
		}
		gone = true
		writeJSON(w, 200, map[string]any{"success": true})
	})
	cfg := func(x string) string {
		return m.cfg("8.0", "") + `
resource "iaas_db_backup_policy" "t" {
 name="b"
 s3_endpoint="https://s3.example.com"
 s3_bucket="b"
 s3_region="r"
 s3_access_key="a"
 s3_secret_key="s"
 full_backup_frequency="daily"
 full_backup_time="02:00"
 incremental_frequency="none"
 pitr_enabled=true
 retention_full_count=7
 retention_incremental_days=7
 retention_pitr_hours=24
 database_ids=[` + ref + `]
 ` + x + `
}`
	}
	st := func(s string) func() {
		return func() { t.Logf("%s: creates=%d deletes=%d attaches=%d detaches=%d", s, creates, dels, atts, dets) }
	}
	yes := "confirm_restart = true"
	run(t,
		resource.TestStep{Config: cfg(""), ExpectError: re(`confirm_restart = true`)},
		resource.TestStep{PreConfig: st("after no consent"), Config: cfg(yes), ExpectError: re(`failed to attach`)},
		resource.TestStep{PreConfig: func() { st("after refused attach")(); refuse = false }, Config: cfg(yes), Check: func(*terraform.State) error { st("after plain second apply")(); return nil }},
		resource.TestStep{Config: cfg(yes), Destroy: true},
		resource.TestStep{PreConfig: func() { st("after destroy")(); m.Lock(); m.gone = false; m.Unlock() }, Config: cfg(yes)},
	)
}

// N9: MariaDB accepts innodb_redo_log_capacity out of the suffix validator list
// (only MySQL carries innodb_redo_log_capacity; MariaDB uses innodb_log_file_size).
func TestN9_MariaDB_DoesNotListRedoLogCapacity(t *testing.T) {
	r := resources.NewDBParameterGroupResource().(fwresource.ResourceWithConfigValidators)
	var sResp fwresource.SchemaResponse
	r.(fwresource.Resource).Schema(context.Background(), fwresource.SchemaRequest{}, &sResp)
	desc := sResp.Schema.Attributes["parameters"].GetDescription()
	if strings.Contains(desc, "MySQL/MariaDB") {
		t.Fatalf("expected MySQL and MariaDB separated in schema description, got: %s", desc)
	}
	cfgVal := tftypes.NewValue(sResp.Schema.Type().TerraformType(context.Background()), map[string]tftypes.Value{
		"id":     tftypes.NewValue(tftypes.String, nil),
		"name":   tftypes.NewValue(tftypes.String, "maria"),
		"engine": tftypes.NewValue(tftypes.String, "mariadb"),
		"parameters": tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{
			"innodb_redo_log_capacity": tftypes.NewValue(tftypes.String, "1"),
		}),
	})
	var vResp fwresource.ValidateConfigResponse
	for _, v := range r.ConfigValidators(context.Background()) {
		v.ValidateResource(context.Background(), fwresource.ValidateConfigRequest{
			Config: tfsdk.Config{Schema: sResp.Schema, Raw: cfgVal},
		}, &vResp)
	}
	if vResp.Diagnostics.HasError() {
		t.Fatalf("expected MariaDB not to list innodb_redo_log_capacity as suffix-bearing, got: %v", vResp.Diagnostics)
	}
}

// --- Third-look probes (T1-T4) ---

func strictPG(m *pm) {
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		if g, ok := b["parameter_group_id"].(string); ok && g == "" {
			return 422, map[string]any{"message": "send null"}
		}
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "in_sync"
		return 200, map[string]any{"success": true}
	}
}

func TestS1_ClearRefusedThenClearedInPanel(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"}
	}
	c := m.cfg("8.0", "")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: c, ExpectError: re(`restart`)},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_group_id"] = nil; strictPG(m); m.pgBody = nil; m.Unlock() }, Config: c},
		resource.TestStep{Config: c, PlanOnly: true},
	)
	if len(m.pgBody) != 0 {
		t.Fatalf("the finished detach was sent again: %v", m.pgBody)
	}
}

func TestS2_ClearTimesOutThenFinishes(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["parameter_status"] = "applying"
		return 200, map[string]any{"success": true}
	}
	c := m.cfg("8.0", "parameter_group_restart = \"now\"\n  timeouts { update = \"1s\" }")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: c, ExpectError: re(`Timed out`)},
		resource.TestStep{PreConfig: func() {
			m.Lock()
			m.db["parameter_group_id"] = nil
			m.db["parameter_status"] = nil
			strictPG(m)
			m.pgBody = nil
			m.Unlock()
		}, Config: c},
		resource.TestStep{Config: c, PlanOnly: true},
	)
	if len(m.pgBody) != 0 {
		t.Fatalf("the finished detach was sent again: %v", m.pgBody)
	}
}

func TestS3_ReadRefusedDuringUpgradeKeepsMark(t *testing.T) {
	for _, code := range []int{401, 403, 429} {
		m := newPM(t, "mysql", "8.0")
		upOK(m)
		up := m.onUpg
		bad := false
		m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
			c, o := up(m, b)
			m.db["engine_version"] = "8.0"
			m.task = nil
			bad = true
			return c, o
		}
		strictPG(m)
		m.srv.Handle("GET", "/database/"+pid, func(w http.ResponseWriter, r *http.Request) {
			m.Lock()
			defer m.Unlock()
			if m.gone {
				writeJSON(w, 404, map[string]any{})
				return
			}
			if bad {
				writeJSON(w, code, map[string]any{"message": "refused"})
				return
			}
			writeJSON(w, 200, map[string]any{"success": true, "managed_database": m.db})
		})
		c := m.cfg("8.4", grp(pgB, "now"))
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			run(t,
				resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
				resource.TestStep{Config: c, ExpectError: re(`.`)},
				resource.TestStep{PreConfig: func() { m.Lock(); bad = false; m.db["engine_version"] = "8.4"; m.Unlock() }, Config: c},
				resource.TestStep{Config: c, PlanOnly: true},
			)
			if len(m.pgBody) != 1 {
				t.Errorf("change lost: expected 1 PATCH, got %v", m.pgBody)
			}
		})
	}
}

func TestS4_GiveUpAndRevert(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		return 422, map[string]any{"success": false, "reason": "parameters_exceed_memory", "message": "m"}
	}
	a := m.cfg("8.0", grp(pgA, ""))
	run(t,
		resource.TestStep{Config: a},
		resource.TestStep{Config: m.cfg("8.0", grp(pgB, "")), ExpectError: re(`.`)},
		resource.TestStep{Config: a},
		resource.TestStep{Config: a, PlanOnly: true},
		resource.TestStep{Config: m.cfg("8.0", ""), ExpectError: re(`.`)},
		resource.TestStep{Config: a},
		resource.TestStep{Config: a, PlanOnly: true},
	)
}

func TestS5_PanelAppliedItMeanwhile(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	upOK(m)
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"}
	}
	c := m.cfg("8.4", grp(pgB, ""))
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: c, ExpectError: re(`.`)},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_status"] = "in_sync"; strictPG(m); m.pgBody = nil; m.Unlock() }, Config: c},
		resource.TestStep{Config: c, PlanOnly: true},
	)
	if len(m.pgBody) != 1 {
		t.Fatalf("PATCHes after the panel applied it = %v; want the one repeat", m.pgBody)
	}
}

func TestS6_UpgradeTimesOut(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	strictPG(m)
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["parameter_group_id"] = pgB
		m.db["parameter_status"] = "changes_waiting"
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: m.cfg("8.4", grp(pgB, "now")+"\n  timeouts { update = \"1s\" }"), ExpectError: re(`continues running`)},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["engine_version"] = "8.4"; m.Unlock() }, Config: m.cfg("8.4", grp(pgB, "now"))},
		resource.TestStep{Config: m.cfg("8.4", grp(pgB, "now")), PlanOnly: true},
	)
	if len(m.pgBody) != 1 {
		t.Fatal(m.pgBody)
	}
}

func TestS7_ClearPendingWithOtherEdit(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	upOK(m)
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "m"}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{Config: m.cfg("8.0", ""), ExpectError: re(`restart`)},
		resource.TestStep{PreConfig: func() { m.Lock(); m.db["parameter_group_id"] = nil; strictPG(m); m.pgBody = nil; m.Unlock() }, Config: m.cfg("8.4", "")},
	)
	if len(m.pgBody) != 0 {
		t.Fatalf("the finished detach was sent again: %v", m.pgBody)
	}
}

func setMode(m *pm, v string) func() {
	return func() { m.Lock(); m.db["persistence_mode"] = v; m.Unlock() }
}

func TestS8_AlignToEffective(t *testing.T) {
	m := newPM(t, "valkey", "8")
	run(t,
		resource.TestStep{Config: m.cfg("8", `persistence_mode = "rdb"`)},
		// Refresh picks up effective_persistence_mode = "none" from the server,
		// then setting persistence_mode = "none" updates in place (never replaces).
		resource.TestStep{PreConfig: setMode(m, "none"), RefreshState: true},
		resource.TestStep{
			Config:           m.cfg("8", `persistence_mode = "none"`),
			ConfigPlanChecks: act(plancheck.ResourceActionUpdate),
		},
		resource.TestStep{Config: m.cfg("8", `persistence_mode = "none"`), PlanOnly: true},
	)
}

func TestS9_RefusalAdviceWorks(t *testing.T) {
	m := newPM(t, "valkey", "8")
	m.db["persistence_mode"] = "rdb"
	rdb := m.cfg("8", `persistence_mode = "rdb"`)
	run(t,
		resource.TestStep{Config: m.cfg("8", "")},
		resource.TestStep{PreConfig: setMode(m, "none"), RefreshState: true},
		resource.TestStep{Config: rdb, PlanOnly: true, ExpectError: re(`Automatic replacement is refused`)},
		resource.TestStep{Config: m.cfg("8", `persistence_mode = "none"`), PlanOnly: true},
		resource.TestStep{Config: m.cfg("8", ""), PlanOnly: true},
	)
}

// T4: missing private-state origin (released 97d00c9 state) behaves as unset at
// create: refuses automatic replacement with a readable message instead of replacing.
func TestT4_MissingOrigin_RefusesInsteadOfReplace(t *testing.T) {
	r := resources.NewManagedDatabaseResource().(fwresource.ResourceWithModifyPlan)
	var sResp fwresource.SchemaResponse
	r.(fwresource.Resource).Schema(context.Background(), fwresource.SchemaRequest{}, &sResp)
	objType := sResp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	mk := func(pmode, eff string) tftypes.Value {
		vals := map[string]tftypes.Value{}
		for name, ty := range objType.AttributeTypes {
			vals[name] = tftypes.NewValue(ty, nil)
		}
		vals["id"] = tftypes.NewValue(tftypes.String, pid)
		vals["name"] = tftypes.NewValue(tftypes.String, "p")
		vals["engine"] = tftypes.NewValue(tftypes.String, "valkey")
		vals["engine_version"] = tftypes.NewValue(tftypes.String, "8")
		vals["db_plan_id"] = tftypes.NewValue(tftypes.String, "35500000-1111-0000-0000-000000000002")
		vals["vpc_id"] = tftypes.NewValue(tftypes.String, "35500000-1111-0000-0000-000000000003")
		vals["vpc_subnet_id"] = tftypes.NewValue(tftypes.String, "35500000-1111-0000-0000-000000000004")
		vals["persistence_mode"] = tftypes.NewValue(tftypes.String, pmode)
		vals["effective_persistence_mode"] = tftypes.NewValue(tftypes.String, eff)
		return tftypes.NewValue(objType, vals)
	}
	var mpResp fwresource.ModifyPlanResponse
	mpResp.Plan = tfsdk.Plan{Schema: sResp.Schema, Raw: mk("rdb", "none")}
	r.ModifyPlan(context.Background(), fwresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sResp.Schema, Raw: mk("rdb", "none")},
		State:  tfsdk.State{Schema: sResp.Schema, Raw: mk("none", "none")},
		Plan:   tfsdk.Plan{Schema: sResp.Schema, Raw: mk("rdb", "none")},
	}, &mpResp)
	if len(mpResp.RequiresReplace) != 0 {
		t.Fatalf("expected no RequiresReplace for missing origin, got %v", mpResp.RequiresReplace)
	}
	if !mpResp.Diagnostics.HasError() || !strings.Contains(mpResp.Diagnostics.Errors()[0].Summary(), "persistence_mode differs") {
		t.Fatalf("expected refusal diagnostic for missing origin, got %v", mpResp.Diagnostics)
	}
}

func TestS10_RemoveAttributeThenPanelChangeThenBack(t *testing.T) {
	m := newPM(t, "valkey", "8")
	rdb := m.cfg("8", `persistence_mode = "rdb"`)
	run(t,
		resource.TestStep{Config: rdb},
		resource.TestStep{Config: m.cfg("8", "")},
		resource.TestStep{PreConfig: setMode(m, "none"), Config: m.cfg("8", ""), PlanOnly: true},
		resource.TestStep{Config: rdb, PlanOnly: true},
	)
}

// A failed group apply stops before the rotation and the resync: their tokens
// must not be saved as done, and the password on file must stay.
func TestR05c_H1_FailedGroupApplyKeepsTokensAndPassword(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	rotations, resyncs := 0, 0
	m.srv.Handle("POST", "/database/"+pid+"/reset-password", func(w http.ResponseWriter, r *http.Request) {
		rotations++
		writeJSON(w, 200, map[string]any{"success": true, "password": fmt.Sprintf("pw-%d", rotations)})
	})
	m.srv.Handle("POST", "/database/"+pid+"/resync-replicas", func(w http.ResponseWriter, r *http.Request) {
		resyncs++
		writeJSON(w, 200, map[string]any{"success": true})
	})
	first := m.cfg("8.0", grp(pgA, "now")+"\n  reset_password = \"1\"")
	second := m.cfg("8.0", grp(pgB, "now")+"\n  reset_password = \"2\"\n  resync_replicas = \"1\"")
	run(t,
		resource.TestStep{Config: first, Check: resource.TestCheckResourceAttr(R, "password", "pw-1")},
		resource.TestStep{PreConfig: func() { m.Lock(); failing(m, pgA); m.Unlock() }, Config: second, ExpectError: re(`previous settings remain`)},
		resource.TestStep{RefreshState: true, ExpectNonEmptyPlan: true, Check: resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(R, "password", "pw-1"),
			resource.TestCheckResourceAttr(R, "reset_password", "1"),
			resource.TestCheckNoResourceAttr(R, "resync_replicas"),
		)},
		resource.TestStep{PreConfig: func() { m.Lock(); m.onGet = nil; strictPG(m); m.Unlock() }, Config: second, Check: resource.TestCheckResourceAttr(R, "password", "pw-2")},
	)
	if rotations != 2 || resyncs != 1 {
		t.Fatalf("rotations = %d, resyncs = %d; want 2 and 1", rotations, resyncs)
	}
}

// Detaching with parameter_group_restart = "later" sets parameter_group_id null
// and parameter_status "restart_pending". Moving parameter_group_restart to
// "now" must send PATCH {"parameter_group_id": null, "restart": "now"}.
func TestR04b_DeferredDetachLaterToNow(t *testing.T) {
	for _, tc := range []struct {
		engine string
		ver    string
	}{
		{engine: "mysql", ver: "8.0"},
		{engine: "valkey", ver: "8"},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			m := newPM(t, tc.engine, tc.ver)
			m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
				m.db["parameter_group_id"] = b["parameter_group_id"]
				if b["restart"] == "later" {
					m.db["parameter_status"] = "restart_pending"
					return 200, map[string]any{"success": true, "restart_pending": true}
				}
				m.db["parameter_status"] = nil
				return 200, map[string]any{"success": true, "restart_pending": false}
			}
			run(t,
				resource.TestStep{Config: m.cfg(tc.ver, grp(pgA, ""))},
				resource.TestStep{
					Config: m.cfg(tc.ver, `parameter_group_restart = "later"`),
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckNoResourceAttr(R, "parameter_group_id"),
						resource.TestCheckResourceAttr(R, "parameter_status", "restart_pending"),
					),
				},
				resource.TestStep{
					Config: m.cfg(tc.ver, `parameter_group_restart = "now"`),
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckNoResourceAttr(R, "parameter_group_id"),
						resource.TestCheckNoResourceAttr(R, "parameter_status"),
					),
				},
				resource.TestStep{Config: m.cfg(tc.ver, `parameter_group_restart = "now"`), PlanOnly: true},
			)
			if len(m.pgBody) != 2 {
				t.Fatalf("PATCHes = %v; want 2 (later detach, then now restart)", m.pgBody)
			}
			if m.pgBody[1]["parameter_group_id"] != nil || m.pgBody[1]["restart"] != "now" {
				t.Fatalf("second PATCH = %v; want parameter_group_id=null restart=now", m.pgBody[1])
			}
		})
	}
}

// An accepted detach reports parameter_group_id = null while parameter_status is
// still "applying". While "applying" after a timeout, neither a re-plan nor an
// unrelated update may treat the detach as done or drop pending/managed marks.
func TestS2b_ClearTimesOutWhileApplyingKeepsPendingAndManaged(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		if m.db["parameter_status"] == "applying" {
			return 409, map[string]any{"success": false, "reason": "task_running", "message": "Another operation is running."}
		}
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "applying"
		return 200, map[string]any{"success": true}
	}
	c := m.cfg("8.0", "parameter_group_restart = \"now\"\n  timeouts { update = \"1s\" }")
	cWithBackupFlag := m.cfg("8.0", "parameter_group_restart = \"now\"\n  delete_backups = true\n  timeouts { update = \"1s\" }")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "now")+"\n  timeouts { update = \"1s\" }")},
		resource.TestStep{Config: c, ExpectError: re(`Timed out`)},
		// Still applying with null group: identical re-plan must NOT say no changes.
		resource.TestStep{Config: c, PlanOnly: true, ExpectNonEmptyPlan: true},
		// Unrelated edit while still applying must still wait on the pending detach (not clear markers).
		resource.TestStep{Config: cWithBackupFlag, ExpectError: re(`another operation stayed running`)},
		// Detach later fails on the server and restores pgA: next apply must retry detach and finish.
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				m.db["parameter_group_id"] = pgA
				m.db["parameter_status"] = "failed"
				m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
					m.db["parameter_group_id"] = b["parameter_group_id"]
					m.db["parameter_status"] = nil
					return 200, map[string]any{"success": true}
				}
				m.pgBody = nil
				m.Unlock()
			},
			Config: cWithBackupFlag,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckNoResourceAttr(R, "parameter_group_id"),
				resource.TestCheckNoResourceAttr(R, "parameter_status"),
				resource.TestCheckResourceAttr(R, "delete_backups", "true"),
			),
		},
		resource.TestStep{Config: cWithBackupFlag, PlanOnly: true},
	)
	if len(m.pgBody) != 1 || m.pgBody[0]["parameter_group_id"] != nil {
		t.Fatalf("retry PATCHes after failure = %v; want 1 detach PATCH", m.pgBody)
	}
}

// An unrelated update (such as reset_password) when parameter_group_id is omitted
// must never claim ownership of an externally attached or imported group.
func TestR07c_UnrelatedUpdateDoesNotClaimUnmanagedGroup(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.srv.Handle("POST", "/database/"+pid+"/reset-password", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "password": "rotated-pw"})
	})
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				m.db["parameter_group_id"] = pgA
				m.Unlock()
			},
			Config: m.cfg("8.0", `reset_password = "rotate-1"`),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(R, "parameter_group_id", pgA),
				resource.TestCheckResourceAttr(R, "password", "rotated-pw"),
			),
		},
		// Next plan with the exact same config must be empty and keep pgA attached.
		resource.TestStep{
			Config:   m.cfg("8.0", `reset_password = "rotate-1"`),
			PlanOnly: true,
		},
		// Explicit adoption alongside an unrelated update DOES claim ownership so later removal detaches.
		resource.TestStep{
			Config: m.cfg("8.0", grp(pgA, "")+"\n  reset_password = \"rotate-2\""),
			Check:  resource.TestCheckResourceAttr(R, "parameter_group_id", pgA),
		},
		resource.TestStep{
			Config: m.cfg("8.0", "parameter_group_restart = \"now\"\n  reset_password = \"rotate-2\""),
			Check:  resource.TestCheckNoResourceAttr(R, "parameter_group_id"),
		},
	)
	if len(m.pgBody) != 1 || m.pgBody[0]["parameter_group_id"] != nil {
		t.Fatalf("PATCHes = %v; want only the single detach after explicit adoption", m.pgBody)
	}
}

// An imported database with a server-attached group must also stay unmanaged
// after an unrelated update when parameter_group_id is omitted from config.
func TestR07d_ImportedDatabaseUnrelatedUpdateDoesNotClaimGroup(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.db["parameter_group_id"] = pgA
	m.srv.Handle("POST", "/database/"+pid+"/reset-password", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "password": "imported-rotated-pw"})
	})
	run(t,
		resource.TestStep{
			Config:             m.cfg("8.0", ""),
			ImportState:        true,
			ImportStateId:      pid,
			ImportStatePersist: true,
			ResourceName:       R,
		},
		resource.TestStep{
			Config: m.cfg("8.0", `reset_password = "rotate-1"`),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(R, "parameter_group_id", pgA),
				resource.TestCheckResourceAttr(R, "password", "imported-rotated-pw"),
			),
		},
		resource.TestStep{
			Config:   m.cfg("8.0", `reset_password = "rotate-1"`),
			PlanOnly: true,
		},
	)
	if len(m.pgBody) != 0 {
		t.Fatalf("PATCHes = %v; want 0 PATCH calls for imported database with unconfigured parameter group", m.pgBody)
	}
}

// Moving parameter_group_restart from "later" to "now" while an unconfigured
// server group is in restart_pending must not claim ownership of that group.
func TestR07e_RestartLaterToNowDoesNotClaimUnmanagedGroup(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "in_sync"
		return 200, map[string]any{"success": true}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", `parameter_group_restart = "later"`)},
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				m.db["parameter_group_id"] = pgA
				m.db["parameter_status"] = "restart_pending"
				m.Unlock()
			},
			Config: m.cfg("8.0", `parameter_group_restart = "now"`),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(R, "parameter_group_id", pgA),
				resource.TestCheckResourceAttr(R, "parameter_status", "in_sync"),
			),
		},
		resource.TestStep{
			Config:   m.cfg("8.0", `parameter_group_restart = "now"`),
			PlanOnly: true,
		},
	)
	if len(m.pgBody) != 1 || m.pgBody[0]["parameter_group_id"] != pgA {
		t.Fatalf("PATCHes = %v; want 1 PATCH naming %s", m.pgBody, pgA)
	}
}

func TestR07f_UnmanagedRestartTimeoutRetryDoesNotClaimGroup(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["parameter_status"] = "applying"
		return 200, map[string]any{"success": true}
	}
	c := m.cfg("8.0", "parameter_group_restart = \"now\"\n  timeouts { update = \"1s\" }")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", `parameter_group_restart = "later"`)},
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				defer m.Unlock()
				m.db["parameter_group_id"] = pgA
				m.db["parameter_status"] = "restart_pending"
			},
			Config:      c,
			ExpectError: re(`Timed out`),
		},
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				defer m.Unlock()
				m.db["parameter_status"] = "in_sync"
				m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
					m.db["parameter_group_id"] = b["parameter_group_id"]
					return 200, map[string]any{"success": true}
				}
			},
			Config: c,
			Check:  resource.TestCheckResourceAttr(R, "parameter_group_id", pgA),
		},
		resource.TestStep{Config: c, PlanOnly: true},
	)
	m.Lock()
	defer m.Unlock()
	if len(m.pgBody) != 2 || m.pgBody[0]["parameter_group_id"] != pgA || m.pgBody[1]["parameter_group_id"] != pgA {
		t.Fatalf("PATCHes = %v; want restart and retry without detaching the unmanaged group", m.pgBody)
	}
}

func TestR07g_ConfiguredGroupTimeoutThenRemovalDetaches(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["parameter_group_id"] = b["parameter_group_id"]
		m.db["parameter_status"] = "applying"
		return 200, map[string]any{"success": true}
	}
	without := m.cfg("8.0", "parameter_group_restart = \"now\"\n  timeouts { update = \"1s\" }")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{
			Config:      m.cfg("8.0", grp(pgA, "now")+"\n  timeouts { update = \"1s\" }"),
			ExpectError: re(`Timed out`),
		},
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				defer m.Unlock()
				m.db["parameter_status"] = "in_sync"
				m.onPG = func(m *pm, b map[string]any) (int, map[string]any) {
					m.db["parameter_group_id"] = b["parameter_group_id"]
					return 200, map[string]any{"success": true}
				}
			},
			Config: without,
			Check:  resource.TestCheckNoResourceAttr(R, "parameter_group_id"),
		},
		resource.TestStep{Config: without, PlanOnly: true},
	)
	m.Lock()
	defer m.Unlock()
	if len(m.pgBody) != 2 || m.pgBody[0]["parameter_group_id"] != pgA || m.pgBody[1]["parameter_group_id"] != nil {
		t.Fatalf("PATCHes = %v; want attach followed by detach after removing the configured group", m.pgBody)
	}
}

// pgRefused answers a parameter group change that needs a restart nobody allowed.
func pgRefused(m *pm, b map[string]any) (int, map[string]any) {
	return 409, map[string]any{"success": false, "reason": "restart_confirmation_required", "message": "This change needs a restart."}
}

// panelSets changes the server record and the PATCH answer between two steps.
func panelSets(m *pm, group any, onPG func(m *pm, b map[string]any) (int, map[string]any)) func() {
	return func() {
		m.Lock()
		defer m.Unlock()
		m.db["parameter_group_id"] = group
		m.onPG = onPG
	}
}

func TestR07h_RefusedGroupThenRemovalKeepsPanelGroup(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	c := m.cfg("8.0", "")
	run(t,
		resource.TestStep{Config: c},
		resource.TestStep{PreConfig: panelSets(m, pgB, pgRefused), Config: m.cfg("8.0", grp(pgA, "")), ExpectError: re(`restart`)},
		resource.TestStep{Config: c, PlanOnly: true},
		resource.TestStep{PreConfig: panelSets(m, pgB, nil), Config: c, Check: resource.TestCheckResourceAttr(R, "parameter_group_id", pgB)},
	)
	m.Lock()
	defer m.Unlock()
	if m.db["parameter_group_id"] != pgB || len(m.pgBody) != 1 {
		t.Fatalf("group = %v, PATCHes = %v; want the panel group kept and only the refused PATCH", m.db["parameter_group_id"], m.pgBody)
	}
}

func TestR07i_RefusedFirstGroupThenPanelAttachIsKept(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onPG = pgRefused
	c := m.cfg("8.0", "")
	run(t,
		resource.TestStep{Config: c},
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, "")), ExpectError: re(`restart`)},
		resource.TestStep{Config: c, PlanOnly: true},
		resource.TestStep{PreConfig: panelSets(m, pgB, nil), Config: c, PlanOnly: true},
	)
}

func TestR07j_FailedGroupRevertedThenRemovalKeepsPanelGroup(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	failing(m, pgB)
	c := m.cfg("8.0", "")
	run(t,
		resource.TestStep{Config: c},
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				defer m.Unlock()
				m.db["parameter_group_id"] = pgB
			},
			Config:      m.cfg("8.0", grp(pgA, "now")),
			ExpectError: re(`previous settings remain`),
		},
		resource.TestStep{Config: c, PlanOnly: true},
	)
}

func TestR07k_UpgradeTimeoutThenRemovalDetaches(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		m.db["parameter_group_id"] = b["parameter_group_id"]
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	without := m.cfg("8.4", `parameter_group_restart = "now"`)
	run(t,
		resource.TestStep{Config: m.cfg("8.0", "")},
		resource.TestStep{
			Config:      m.cfg("8.4", grp(pgA, "now")+"\n  timeouts { update = \"1s\" }"),
			ExpectError: re(`continues running`),
		},
		resource.TestStep{
			PreConfig: func() {
				m.Lock()
				defer m.Unlock()
				m.db["engine_version"] = "8.4"
			},
			Config: without,
			Check:  resource.TestCheckNoResourceAttr(R, "parameter_group_id"),
		},
		resource.TestStep{Config: without, PlanOnly: true},
	)
	m.Lock()
	defer m.Unlock()
	if len(m.pgBody) != 1 || m.pgBody[0]["parameter_group_id"] != nil {
		t.Fatalf("PATCHes = %v; want the one detach of the group set by the upgrade", m.pgBody)
	}
}

func TestR07l_RefusedChangeOfOwnedGroupThenRemovalDetaches(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgB, "now"))},
		resource.TestStep{PreConfig: panelSets(m, pgB, pgRefused), Config: m.cfg("8.0", grp(pgA, "")), ExpectError: re(`restart`)},
		resource.TestStep{PreConfig: panelSets(m, pgB, nil), Config: m.cfg("8.0", ""), Check: resource.TestCheckNoResourceAttr(R, "parameter_group_id")},
	)
}

// Removing a version-pinned parameter_group_id and upgrading engine_version in
// the same apply must detach the old group before posting /upgrade.
func TestR08d_RemoveGroupAndUpgradeDetachesFirst(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	strictPG(m)
	m.onUpg = func(m *pm, b map[string]any) (int, map[string]any) {
		if m.db["parameter_group_id"] != nil {
			return 422, map[string]any{
				"success": false,
				"reason":  "parameter_group_version_mismatch",
				"message": "The parameter group is not for version 8.4.",
			}
		}
		m.db["engine_version"] = "8.4"
		m.task = map[string]any{"status": "done"}
		return 200, map[string]any{"success": true, "task_id": "t1"}
	}
	run(t,
		resource.TestStep{Config: m.cfg("8.0", grp(pgA, ""))},
		resource.TestStep{
			Config: m.cfg("8.4", `parameter_group_restart = "now"`),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(R, "engine_version", "8.4"),
				resource.TestCheckNoResourceAttr(R, "parameter_group_id"),
			),
		},
	)
	if len(m.pgBody) != 1 || m.pgBody[0]["parameter_group_id"] != nil {
		t.Fatalf("PATCHes = %v; want 1 detach before upgrade", m.pgBody)
	}
	if len(m.upBody) != 1 || m.upBody[0]["target_version"] != "8.4" {
		t.Fatalf("upgrades = %v; want 1 upgrade to 8.4", m.upBody)
	}
}

// ValidateConfig must defer unknown cache arguments on SQL engines until known.
func TestValidateConfig_DefersUnknownCacheArgsOnSQL(t *testing.T) {
	r := resources.NewManagedDatabaseResource().(fwresource.ResourceWithValidateConfig)
	var sResp fwresource.SchemaResponse
	r.(fwresource.Resource).Schema(context.Background(), fwresource.SchemaRequest{}, &sResp)
	objType := sResp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	mk := func(cacheVal any) tftypes.Value {
		vals := map[string]tftypes.Value{}
		for name, ty := range objType.AttributeTypes {
			vals[name] = tftypes.NewValue(ty, nil)
		}
		vals["name"] = tftypes.NewValue(tftypes.String, "sql-db")
		vals["engine"] = tftypes.NewValue(tftypes.String, "mysql")
		vals["engine_version"] = tftypes.NewValue(tftypes.String, "8.0")
		vals["db_plan_id"] = tftypes.NewValue(tftypes.String, "35500000-1111-0000-0000-000000000002")
		vals["vpc_id"] = tftypes.NewValue(tftypes.String, "35500000-1111-0000-0000-000000000003")
		vals["vpc_subnet_id"] = tftypes.NewValue(tftypes.String, "35500000-1111-0000-0000-000000000004")
		vals["cache_topology"] = tftypes.NewValue(tftypes.String, cacheVal)
		vals["persistence_mode"] = tftypes.NewValue(tftypes.String, cacheVal)
		vals["tls_mode"] = tftypes.NewValue(tftypes.String, cacheVal)
		return tftypes.NewValue(objType, vals)
	}
	var unknownResp fwresource.ValidateConfigResponse
	r.ValidateConfig(context.Background(), fwresource.ValidateConfigRequest{
		Config: tfsdk.Config{Schema: sResp.Schema, Raw: mk(tftypes.UnknownValue)},
	}, &unknownResp)
	if unknownResp.Diagnostics.HasError() {
		t.Fatalf("expected unknown cache args on mysql to be deferred, got diagnostics: %v", unknownResp.Diagnostics)
	}
	var knownResp fwresource.ValidateConfigResponse
	r.ValidateConfig(context.Background(), fwresource.ValidateConfigRequest{
		Config: tfsdk.Config{Schema: sResp.Schema, Raw: mk("required")},
	}, &knownResp)
	if len(knownResp.Diagnostics.Errors()) != 3 {
		t.Fatalf("expected 3 errors for known cache args on mysql, got: %v", knownResp.Diagnostics)
	}
}

// SQL database with null variable cache args applies cleanly, while a late-known
// cache value from terraform_data is still refused before any POST /databases.
func TestValidateConfig_SQLNullVarAppliesAndLateValueRefused(t *testing.T) {
	m := newPM(t, "mysql", "8.0")
	nullVarCfg := `
variable "v" {
  type    = string
  default = null
}
` + m.cfg("8.0", `
  cache_topology   = var.v
  persistence_mode = var.v
  tls_mode         = var.v
`)
	run(t, resource.TestStep{Config: nullVarCfg})

	m2 := newPM(t, "mysql", "8.0")
	lateValCfg := `
resource "terraform_data" "x" {
  input = "required"
}
` + m2.cfg("8.0", `
  tls_mode = terraform_data.x.output
`)
	run(t, resource.TestStep{
		Config:      lateValCfg,
		ExpectError: re(`Argument only for caches`),
	})
	if got := len(m2.srv.Requests("POST", "/databases")); got != 0 {
		t.Fatalf("POST /databases calls = %d; want 0 when late-known cache arg is refused", got)
	}
}
