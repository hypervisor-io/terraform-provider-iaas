package resources_test

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

// A cache server mock: the server fills the cache fields like the panel does.
type cacheMock struct {
	mu         sync.Mutex
	subnetType string
	plan       string
	taskStatus string // "failed" takes the resize back
	old        bool   // an older panel: no resize_pending
	pendingFor int    // reads that still show the resize as pending
	left       int
	resized    bool
	deleted    bool
	group      string
	createBody map[string]any
}

func (m *cacheMock) handle(srv *acctest.MockServer) {
	row := func() map[string]any {
		mode, _ := m.createBody["tls_mode"].(string)
		if m.subnetType == "public" {
			mode = "required"
		} else if mode == "" {
			mode = "optional"
		}
		persistence, _ := m.createBody["persistence_mode"].(string)
		if persistence == "" {
			persistence = "rdb"
		}
		if m.group != "" {
			persistence = "none"
		}
		var group any
		if m.group != "" {
			group = m.group
		}
		db := map[string]any{
			"id": "db-1", "name": "c1", "engine": "valkey", "engine_version": "8.1", "db_plan_id": m.plan,
			"vpc_id": "vpc-1", "vpc_subnet_id": "sub-1", "status": "active", "port": 6379, "instance_id": "vm-1",
			"cache_topology": "standalone", "persistence_mode": persistence, "tls_mode": mode, "parameter_group_id": group,
			"hypervisor_group_id": "loc-1", "location_id": "loc-1", "last_error": nil, "error_acknowledged": 1, "admin_user": "dbadmin",
			"instance": map[string]any{"pending_restart": m.resized, "task_running": false},
		}
		if !m.old {
			db["resize_pending"] = m.left > 0
		}
		return db
	}
	on := func(method, path string, h func(r *http.Request) (int, any)) {
		srv.Handle(method, path, func(w http.ResponseWriter, r *http.Request) {
			m.mu.Lock()
			defer m.mu.Unlock()
			status, body := h(r)
			writeJSON(w, status, body)
		})
	}
	on("GET", "/vpc/vpc-1/subnet/sub-1", func(*http.Request) (int, any) {
		return 200, map[string]any{"success": true, "subnet": map[string]any{"id": "sub-1", "type": m.subnetType}}
	})
	on("POST", "/databases", func(r *http.Request) (int, any) {
		m.createBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&m.createBody)
		m.plan, m.deleted = "plan-1", false
		return 200, map[string]any{"success": true, "managed_database": map[string]any{"id": "db-1", "status": "deploying"}}
	})
	on("GET", "/database/db-1", func(*http.Request) (int, any) {
		if m.deleted {
			return 404, map[string]any{"message": "Managed Database not found"}
		}
		db := row()
		if m.left > 0 {
			if m.left--; m.left == 0 && m.taskStatus == "failed" {
				m.plan = "plan-1"
			}
		}
		return 200, map[string]any{"success": true, "managed_database": db}
	})
	on("PATCH", "/database/db-1/resize", func(*http.Request) (int, any) {
		m.resized, m.left, m.plan = true, m.pendingFor, "plan-2"
		return 200, map[string]any{"success": true, "restart_required": true, "message": "Resize started."}
	})
	on("GET", "/tasks", func(*http.Request) (int, any) {
		tasks := []any{}
		if m.resized {
			tasks = append(tasks, map[string]any{"id": "t-1", "name": "Resizing managed database", "message": "The server refused the new size."})
		}
		return 200, map[string]any{"data": tasks}
	})
	on("PATCH", "/database/db-1/parameter-group", func(*http.Request) (int, any) {
		m.group = "pg-1"
		return 200, map[string]any{"success": true}
	})
	on("POST", "/database/primary-1/replica", func(*http.Request) (int, any) {
		m.createBody = map[string]any{}
		m.plan, m.deleted = "plan-1", false
		return 200, map[string]any{"success": true, "replica": map[string]any{"id": "db-1", "status": "deploying"}}
	})
	on("DELETE", "/database/db-1", func(*http.Request) (int, any) {
		m.deleted = true
		return 200, map[string]any{"success": true, "message": "deleted"}
	})
}

func cacheConfig(endpoint, plan, extra string) string {
	return acctest.ProviderConfig(endpoint) + `
resource "iaas_managed_database" "test" {
  name           = "c1"
  engine         = "valkey"
  engine_version = "8.1"
  db_plan_id     = "` + plan + `"
  vpc_id         = "vpc-1"
  vpc_subnet_id  = "sub-1"
` + extra + `
}
`
}

func TestUnitManagedDatabase_cacheFieldsAndResize(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	srv := acctest.NewMockServer(t)
	m := &cacheMock{subnetType: "private", pendingFor: 3}
	m.handle(srv)
	const name = "iaas_managed_database.test"
	fields := `
  persistence_mode = "rdb+aof"
  tls_mode         = "required"`

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: cacheConfig(srv.Endpoint(), "plan-1", fields),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "cache_topology", "standalone"),
					resource.TestCheckResourceAttr(name, "persistence_mode", "rdb+aof"),
					resource.TestCheckResourceAttr(name, "tls_mode", "required"),
					resource.TestCheckResourceAttr(name, "port", "6380"),
					resource.TestCheckResourceAttr(name, "restart_required", "false"),
				),
			},
			{
				Config: cacheConfig(srv.Endpoint(), "plan-2", fields),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "db_plan_id", "plan-2"),
					resource.TestCheckResourceAttr(name, "restart_required", "true"),
				),
			},
			// A parameter group changes the persistence mode on the server: no replacement.
			{
				Config: cacheConfig(srv.Endpoint(), "plan-2", fields+`
  parameter_group_id = "pg-1"`),
				Check: resource.TestCheckResourceAttr(name, "persistence_mode", "rdb+aof"),
			},
		},
	})
}

func TestUnitManagedDatabase_failedResizeKeepsThePlan(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	srv := acctest.NewMockServer(t)
	m := &cacheMock{subnetType: "public", taskStatus: "failed", pendingFor: 3}
	m.handle(srv)
	const name = "iaas_managed_database.test"

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: cacheConfig(srv.Endpoint(), "plan-1", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "tls_mode", "required"),
					resource.TestCheckResourceAttr(name, "port", "6380"),
				),
			},
			{
				Config:      cacheConfig(srv.Endpoint(), "plan-2", ""),
				ExpectError: regexp.MustCompile(`previous\s+plan\s+and\s+price\s+are\s+back`),
			},
			{
				Config: cacheConfig(srv.Endpoint(), "plan-1", ""),
				Check:  resource.TestCheckResourceAttr(name, "db_plan_id", "plan-1"),
			},
			// Refused while planning, so the existing database is never destroyed.
			{
				Config:      cacheConfig(srv.Endpoint(), "plan-1", `  tls_mode = "optional"`),
				ExpectError: regexp.MustCompile(`A public subnet requires TLS`),
			},
		},
	})
	if got := len(srv.Requests("DELETE", "/database/db-1")); got != 1 {
		t.Fatalf("deletes = %d, want only the final teardown", got)
	}
}

func TestUnitManagedDatabase_subnetChangeToPublicRefusesOptionalTLSBeforeDestroy(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	srv := acctest.NewMockServer(t)
	m := &cacheMock{subnetType: "private"}
	m.handle(srv)
	srv.Handle("GET", "/vpc/vpc-1/subnet/sub-pub", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "subnet": map[string]any{"id": "sub-pub", "type": "public"}})
	})
	cfgForSubnet := func(subnet string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_managed_database" "test" {
  name           = "c1"
  engine         = "valkey"
  engine_version = "8.1"
  db_plan_id     = "plan-1"
  vpc_id         = "vpc-1"
  vpc_subnet_id  = "` + subnet + `"
  tls_mode       = "optional"
}
`
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cfgForSubnet("sub-1")},
			{
				Config:      cfgForSubnet("sub-pub"),
				ExpectError: regexp.MustCompile(`A public subnet requires TLS`),
			},
			{
				PreConfig: func() {
					if n := len(srv.Requests("DELETE", "/database/db-1")); n != 0 {
						t.Fatalf("deletes = %d before teardown, want 0", n)
					}
				},
				Config:   cfgForSubnet("sub-1"),
				PlanOnly: true,
			},
		},
	})
	if got := len(srv.Requests("DELETE", "/database/db-1")); got != 1 {
		t.Fatalf("deletes = %d, want only the final teardown (no destroy before public-subnet TLS check)", got)
	}
}

func TestUnitManagedDatabase_cacheArgumentsRefused(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	sql := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_managed_database" "test" {
  name           = "d1"
  engine         = "mysql"
  engine_version = "8.0"
  db_plan_id     = "plan-1"
  vpc_id         = "vpc-1"
  vpc_subnet_id  = "sub-1"
  tls_mode       = "required"
}
`
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: sql, PlanOnly: true, ExpectError: regexp.MustCompile(`Argument only for caches`)},
			{Config: cacheConfig(srv.Endpoint(), "plan-1", `  persistence_mode = "aof"`), PlanOnly: true,
				ExpectError: regexp.MustCompile(`value must be one of`)},
			{Config: cacheConfig(srv.Endpoint(), "plan-1", `  cache_topology = "cluster"`), PlanOnly: true,
				ExpectError: regexp.MustCompile(`value must be one of`)},
			{
				Config: acctest.ProviderConfig(srv.Endpoint()) + `
variable "cache_topology" {
  type    = string
  default = null
}
variable "persistence_mode" {
  type    = string
  default = null
}
variable "tls_mode" {
  type    = string
  default = null
}
resource "iaas_managed_database" "test" {
  name             = "d1"
  engine           = "mysql"
  engine_version   = "8.0"
  db_plan_id       = "plan-1"
  vpc_id           = "vpc-1"
  vpc_subnet_id    = "sub-1"
  cache_topology   = var.cache_topology
  persistence_mode = var.persistence_mode
  tls_mode         = var.tls_mode
}
`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestUnitManagedDatabase_resizeOnOlderPanel(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	srv := acctest.NewMockServer(t)
	m := &cacheMock{subnetType: "private", old: true}
	m.handle(srv)

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cacheConfig(srv.Endpoint(), "plan-1", "")},
			{
				Config: cacheConfig(srv.Endpoint(), "plan-2", ""),
				Check:  resource.TestCheckResourceAttr("iaas_managed_database.test", "db_plan_id", "plan-2"),
			},
		},
	})
}

// A refresh never stores a plan that is not proven.
func TestUnitManagedDatabase_refreshKeepsThePlanWhilePending(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	m := &cacheMock{subnetType: "private"}
	m.handle(srv)
	const name = "iaas_managed_database.test"

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cacheConfig(srv.Endpoint(), "plan-1", "")},
			// Another actor's resize is pending: state keeps plan-1, so nothing to change.
			{
				PreConfig: func() {
					m.mu.Lock()
					defer m.mu.Unlock()
					m.plan, m.left = "plan-2", 1000
				},
				Config: cacheConfig(srv.Endpoint(), "plan-1", ""),
				Check:  resource.TestCheckResourceAttr(name, "db_plan_id", "plan-1"),
			},
			{
				PreConfig: func() {
					m.mu.Lock()
					defer m.mu.Unlock()
					m.left = 0
				},
				Config: cacheConfig(srv.Endpoint(), "plan-2", ""),
				Check:  resource.TestCheckResourceAttr(name, "db_plan_id", "plan-2"),
			},
		},
	})
}

func TestUnitDBReplica_failedResizeKeepsThePlan(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "1ms")
	srv := acctest.NewMockServer(t)
	m := &cacheMock{subnetType: "private", taskStatus: "failed", pendingFor: 3}
	m.handle(srv)
	config := func(plan string) string {
		return acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_db_replica" "test" {
  primary_id    = "primary-1"
  db_plan_id    = "` + plan + `"
  vpc_subnet_id = "sub-1"
}
`
	}

	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: config("plan-1")},
			{Config: config("plan-2"), ExpectError: regexp.MustCompile(`previous\s+plan\s+and\s+price\s+are\s+back`)},
			{Config: config("plan-1"), Check: resource.TestCheckResourceAttr("iaas_db_replica.test", "db_plan_id", "plan-1")},
		},
	})
}
