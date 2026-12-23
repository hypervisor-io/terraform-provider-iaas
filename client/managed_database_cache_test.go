package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type resizeScript struct {
	refusals   []string // 409 reasons answered before the PATCH is accepted
	restart    bool
	plans      []string // db_plan_id of each GET after the PATCH (last one repeats)
	tasks      []string // status of the resize task per task read (last one repeats); nil = no task access
	busy       int      // GETs after the PATCH that report a running task
	patches    int
	reads      int
	taskReads  int
	wasPatched bool
}

func (s *resizeScript) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(status int, v any) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(v)
		}
		switch {
		case r.Method == "PATCH" && r.URL.Path == "/api/database/db-1/resize":
			s.patches++
			if len(s.refusals) > 0 {
				reason := s.refusals[0]
				s.refusals = s.refusals[1:]
				write(409, map[string]any{"success": false, "reason": reason, "message": "not now"})
				return
			}
			s.wasPatched = true
			write(200, map[string]any{"success": true, "restart_required": s.restart, "message": "Resize started."})
		case r.Method == "GET" && r.URL.Path == "/api/database/db-1":
			plan, busy := "plan-old", false
			if s.wasPatched {
				plan = s.plans[min(s.reads, len(s.plans)-1)]
				busy = s.reads < s.busy
				s.reads++
			}
			write(200, map[string]any{"success": true, "managed_database": map[string]any{
				"id": "db-1", "instance_id": "vm-1", "db_plan_id": plan, "instance": map[string]any{"task_running": busy},
			}})
		case r.URL.Path == "/api/tasks":
			if s.tasks == nil {
				write(403, map[string]any{"message": "forbidden"})
				return
			}
			data := []any{map[string]any{"id": "old", "name": "Resizing managed database", "status": "failed"}}
			if s.wasPatched {
				data = append(data, map[string]any{"id": "new", "name": "Resizing managed database",
					"status": s.tasks[min(s.taskReads, len(s.tasks)-1)]})
				s.taskReads++
			}
			write(200, map[string]any{"data": data})
		default:
			write(404, map[string]any{"message": "not found"})
		}
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/api", "tok", 10*time.Second, false)
}

func (s *resizeScript) run(t *testing.T) (ManagedDatabaseResize, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.client(t).ResizeManagedDatabaseAndWait(ctx, "db-1", "plan-new", time.Millisecond)
}

func TestResizeManagedDatabaseAndWaitSucceedsWhenTheTaskIsDone(t *testing.T) {
	s := &resizeScript{restart: true, plans: []string{"plan-new"}, tasks: []string{"pending", "started", "completed"}}
	out, err := s.run(t)
	if err != nil {
		t.Fatal(err)
	}
	if !out.RestartRequired || out.Database["db_plan_id"] != "plan-new" || out.Message != "Resize started." || s.taskReads != 3 {
		t.Fatalf("out = %+v, task reads = %d", out, s.taskReads)
	}
}

func TestResizeManagedDatabaseAndWaitReportsAFailedResize(t *testing.T) {
	for name, s := range map[string]*resizeScript{
		"failed task":                {plans: []string{"plan-new"}, tasks: []string{"pending", "failed"}},
		"plan put back":              {plans: []string{"plan-new", "plan-old"}, tasks: []string{"pending"}},
		"plan put back without task": {plans: []string{"plan-new", "plan-old"}, busy: 1},
	} {
		_, err := s.run(t)
		var failed *ResizeFailedError
		if !errors.As(err, &failed) {
			t.Errorf("%s: err = %v, want ResizeFailedError", name, err)
		}
	}
}

func TestResizeManagedDatabaseAndWaitWithoutTaskAccessNeedsAQuietDatabase(t *testing.T) {
	s := &resizeScript{plans: []string{"plan-new"}, busy: 3}
	if _, err := s.run(t); err != nil {
		t.Fatal(err)
	}
	if s.reads < 15 {
		t.Fatalf("reads = %d, want 3 busy and 12 quiet", s.reads)
	}
}

func TestResizeManagedDatabaseAndWaitRetriesPendingRefusals(t *testing.T) {
	s := &resizeScript{refusals: []string{"resize_pending", "restart_pending", "task_running"}, plans: []string{"plan-new"}, tasks: []string{"done"}}
	if _, err := s.run(t); err != nil {
		t.Fatal(err)
	}
	if s.patches != 4 {
		t.Fatalf("patches = %d, want 4", s.patches)
	}
}

func TestResizeManagedDatabaseAndWaitDoesNotRetryOtherRefusals(t *testing.T) {
	for _, reason := range []string{"restore_not_activated", "node_upgrade_required", "database_busy"} {
		s := &resizeScript{refusals: []string{reason}}
		_, err := s.run(t)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Reason != reason || s.patches != 1 {
			t.Errorf("%s: err = %v, patches = %d", reason, err, s.patches)
		}
	}
}

func TestResizeManagedDatabaseAndWaitReportsAnUnknownOutcome(t *testing.T) {
	s := &resizeScript{plans: []string{"plan-new"}, tasks: []string{"pending"}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := s.client(t).ResizeManagedDatabaseAndWait(ctx, "db-1", "plan-new", time.Millisecond)
	var unknown *ResizeUnconfirmedError
	if !errors.As(err, &unknown) {
		t.Fatalf("err = %v, want ResizeUnconfirmedError", err)
	}
}

func TestManagedDatabaseConnectionPortAndRestartRequired(t *testing.T) {
	for _, tc := range []struct {
		db   map[string]any
		want int
		ok   bool
	}{
		{map[string]any{"engine": "valkey", "tls_mode": "required", "port": float64(6379)}, 6380, true},
		{map[string]any{"engine": "redis", "tls_mode": "optional", "port": float64(6379)}, 6379, true},
		{map[string]any{"engine": "mysql", "port": float64(3306)}, 3306, true},
		{map[string]any{}, 0, false},
	} {
		if got, ok := ManagedDatabaseConnectionPort(tc.db); got != tc.want || ok != tc.ok {
			t.Errorf("%v: port = %d %v", tc.db, got, ok)
		}
	}
	for value, want := range map[any]bool{true: true, float64(1): true, false: false, float64(0): false} {
		if got := ManagedDatabaseRestartRequired(map[string]any{"instance": map[string]any{"pending_restart": value}}); got != want {
			t.Errorf("pending_restart %v: %v", value, got)
		}
	}
}

func TestRestartManagedDatabaseRefusalsKeepTheirReason(t *testing.T) {
	for _, reason := range []string{ReasonTaskRunning, ReasonDatabaseBusy, ReasonResizePending, ReasonRestartPending,
		ReasonDatabaseSuspended, ReasonInsufficientHostMemory, ReasonRestartRefused, ReasonStartRefused, ReasonNodeUpgradeRequired} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(409)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "reason": reason, "message": "refused"})
		}))
		_, err := New(srv.URL+"/api", "tok", 10*time.Second, false).RestartManagedDatabaseWithMessage(context.Background(), "db-1")
		srv.Close()
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Reason != reason || calls != 1 {
			t.Errorf("%s: err = %v, calls = %d", reason, err, calls)
		}
	}
}
