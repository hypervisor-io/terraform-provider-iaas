package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type resizeStep struct {
	plan    string
	pending bool
}

type resizeScript struct {
	refusals   []string // 409 reasons answered before the PATCH is accepted
	restart    bool
	old        bool         // an older panel: no resize_pending
	already    bool         // the resize is pending before the call
	steps      []resizeStep // each GET after the PATCH (last one repeats)
	busy       int          // GETs after the PATCH that report a running task
	busyAt     int          // additional running task on this one-based GET after the PATCH
	noTasks    bool         // no task access
	onRead     func()       // runs after each GET that follows the PATCH
	patches    int
	reads      int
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
			step, busy := resizeStep{plan: "plan-old"}, false
			if s.wasPatched || (s.already && s.reads > 0) {
				step = s.steps[min(s.reads-btoi(s.already), len(s.steps)-1)]
				busy = s.reads < s.busy || s.reads+1 == s.busyAt
				s.reads++
				if s.onRead != nil {
					defer s.onRead()
				}
			} else if s.already {
				step = resizeStep{"plan-new", true}
				s.reads++
			}
			db := map[string]any{"id": "db-1", "instance_id": "vm-1", "db_plan_id": step.plan,
				"last_error": "[resize] The resize did not complete.", "instance": map[string]any{"task_running": busy}}
			if !s.old {
				db["resize_pending"] = step.pending
			}
			write(200, map[string]any{"success": true, "managed_database": db})
		case r.URL.Path == "/api/tasks":
			if s.noTasks {
				write(403, map[string]any{"message": "forbidden"})
				return
			}
			data := []any{map[string]any{"id": "old", "name": "Resizing managed database", "message": "an old failure"}}
			if s.wasPatched {
				data = append(data, map[string]any{"id": "new", "name": "Resizing managed database", "message": "The server refused the new size."})
			}
			write(200, map[string]any{"data": data})
		default:
			write(404, map[string]any{"message": "not found"})
		}
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/api", "tok", 10*time.Second, false)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *resizeScript) run(t *testing.T) (ManagedDatabaseResize, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.client(t).ResizeManagedDatabaseAndWait(ctx, "db-1", "plan-new", time.Millisecond)
}

var (
	pendingStep    = resizeStep{"plan-new", true}
	doneStep       = resizeStep{"plan-new", false}
	rolledBackStep = resizeStep{"plan-old", false}
)

func TestResizeManagedDatabaseAndWaitPendingThenDone(t *testing.T) {
	s := &resizeScript{restart: true, steps: []resizeStep{pendingStep, pendingStep, doneStep}}
	out, err := s.run(t)
	if err != nil {
		t.Fatal(err)
	}
	// One read before the PATCH is not counted: two pending, then done.
	if !out.RestartRequired || out.Database["db_plan_id"] != "plan-new" || out.Message != "Resize started." || s.reads != 3 {
		t.Fatalf("out = %+v, reads = %d", out, s.reads)
	}
}

func TestResizeManagedDatabaseAndWaitPendingThenRolledBack(t *testing.T) {
	for noTasks, want := range map[bool]string{false: "The server refused the new size.", true: "[resize] The resize did not complete."} {
		s := &resizeScript{steps: []resizeStep{pendingStep, rolledBackStep}, noTasks: noTasks}
		_, err := s.run(t)
		var failed *ResizeFailedError
		if !errors.As(err, &failed) || failed.Reason != want {
			t.Errorf("noTasks %v: err = %v, want reason %q", noTasks, err, want)
		}
	}
}

func TestResizeManagedDatabaseAndWaitOnAnOlderPanel(t *testing.T) {
	s := &resizeScript{old: true, steps: []resizeStep{doneStep}, busy: 3}
	if _, err := s.run(t); err != nil {
		t.Fatal(err)
	}
	if s.reads < 16 {
		t.Fatalf("reads = %d, want 3 busy and 13 quiet reads (12 complete idle intervals)", s.reads)
	}
	s = &resizeScript{old: true, steps: []resizeStep{doneStep}, busy: 0}
	if _, err := s.run(t); err != nil {
		t.Fatal(err)
	}
	if s.reads != 13 {
		t.Fatalf("busy=0 reads = %d, want 13 (12 complete idle intervals)", s.reads)
	}
	s = &resizeScript{old: true, steps: []resizeStep{doneStep, rolledBackStep}, busy: 1}
	_, err := s.run(t)
	var failed *ResizeFailedError
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v, want ResizeFailedError", err)
	}
}

func TestResizeManagedDatabaseAndWaitOnAnOlderPanelResetsIdleCount(t *testing.T) {
	s := &resizeScript{old: true, steps: []resizeStep{doneStep}, busyAt: 6}
	if _, err := s.run(t); err != nil {
		t.Fatal(err)
	}
	if s.reads != 19 {
		t.Fatalf("reads = %d, want 5 idle, 1 busy, then 13 consecutive idle reads", s.reads)
	}
}

func TestResizeManagedDatabaseAndWaitJoinsAPendingResize(t *testing.T) {
	s := &resizeScript{already: true, steps: []resizeStep{pendingStep, doneStep}}
	if _, err := s.run(t); err != nil {
		t.Fatal(err)
	}
	if s.patches != 0 {
		t.Fatalf("patches = %d, want none", s.patches)
	}
}

func TestResizeManagedDatabaseAndWaitRetriesPendingRefusals(t *testing.T) {
	s := &resizeScript{refusals: []string{"resize_pending", "restart_pending", "task_running"}, steps: []resizeStep{doneStep}}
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
	// The caller gives up once the resize is accepted and seen pending. A clock
	// cannot say when that is on a loaded machine, so the mock does.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := &resizeScript{steps: []resizeStep{pendingStep}, onRead: cancel}
	_, err := s.client(t).ResizeManagedDatabaseAndWait(ctx, "db-1", "plan-new", time.Millisecond)
	var unknown *ResizeUnconfirmedError
	if !errors.As(err, &unknown) || !errors.Is(unknown.Cause, context.Canceled) || s.patches != 1 {
		t.Fatalf("err = %v, patches = %d, want ResizeUnconfirmedError after one PATCH", err, s.patches)
	}
}

func TestResizeManagedDatabaseAndWaitPreservesCancellationDuringRetryWait(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cancel  bool
		wantErr error
	}{
		{name: "canceled", cancel: true, wantErr: context.Canceled},
		{name: "deadline_exceeded", cancel: false, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cancel context.CancelFunc
			var ctx context.Context
			if tc.cancel {
				ctx, cancel = context.WithCancel(context.Background())
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
			}
			defer cancel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.URL.Path == "/api/database/db-1" {
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": true,
						"managed_database": map[string]any{
							"id": "db-1", "instance_id": "vm-1", "db_plan_id": "plan-old", "resize_pending": false,
						},
					})
					return
				}
				if r.Method == "PATCH" && r.URL.Path == "/api/database/db-1/resize" {
					w.Header().Set("X-Request-Id", "req-resize-409")
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": false,
						"reason":  ReasonResizePending,
						"message": "The last resize is still being applied.",
					})
					if tc.cancel {
						go func() {
							time.Sleep(15 * time.Millisecond)
							cancel()
						}()
					}
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":[]}`))
			}))
			defer srv.Close()

			_, err := New(srv.URL+"/api", "tok", 10*time.Second, false).ResizeManagedDatabaseAndWait(ctx, "db-1", "plan-new", 500*time.Millisecond)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v; want errors.Is(%v)", err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), ReasonResizePending) || !strings.Contains(err.Error(), "The last resize is still being applied.") || !strings.Contains(err.Error(), "req-resize-409") {
				t.Fatalf("err = %q; want refusal reason, message, and request id preserved", err.Error())
			}
		})
	}
}

func TestResizeManagedDatabaseAndWaitRejectsMissingPlanID(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{
			name: "empty_db_plan_id_with_resize_pending_false",
			body: map[string]any{
				"success": true,
				"managed_database": map[string]any{
					"id": "db-1", "instance_id": "vm-1", "db_plan_id": "", "resize_pending": false,
				},
			},
		},
		{
			name: "missing_managed_database_envelope",
			body: map[string]any{"success": true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patched := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "PATCH" && r.URL.Path == "/api/database/db-1/resize":
					patched = true
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "message": "Resize started."})
				case r.Method == "GET" && r.URL.Path == "/api/database/db-1":
					w.WriteHeader(http.StatusOK)
					if !patched {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"success":          true,
							"managed_database": map[string]any{"id": "db-1", "instance_id": "vm-1", "db_plan_id": "plan-old", "resize_pending": false},
						})
						return
					}
					_ = json.NewEncoder(w).Encode(tc.body)
				default:
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"data":[]}`))
				}
			}))
			defer srv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := New(srv.URL+"/api", "tok", 10*time.Second, false).ResizeManagedDatabaseAndWait(ctx, "db-1", "plan-new", time.Millisecond)
			var unknown *ResizeUnconfirmedError
			if !errors.As(err, &unknown) {
				t.Fatalf("err = %v; want *ResizeUnconfirmedError when db_plan_id is missing/empty", err)
			}
		})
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
