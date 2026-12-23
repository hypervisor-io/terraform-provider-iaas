package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNonIdempotentDatabaseCallsSentOnceOn5xx(t *testing.T) {
	cases := []struct {
		name string
		call func(c *Client) error
	}{
		{"CreateManagedDatabase", func(c *Client) error {
			_, err := c.CreateManagedDatabase(context.Background(), map[string]any{"name": "db"})
			return err
		}},
		{"CreateDatabaseReplica", func(c *Client) error {
			_, err := c.CreateDatabaseReplica(context.Background(), "db-1", map[string]any{"db_plan_id": "p"})
			return err
		}},
		{"UpgradeManagedDatabaseWithTask", func(c *Client) error {
			_, err := c.UpgradeManagedDatabaseWithTask(context.Background(), "db-1", "8.4")
			return err
		}},
		{"ResizeManagedDatabase", func(c *Client) error {
			_, err := c.ResizeManagedDatabase(context.Background(), "db-1", map[string]any{"db_plan_id": "p"})
			return err
		}},
		{"ResizeManagedDatabaseAndWait", func(c *Client) error {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := c.ResizeManagedDatabaseAndWait(ctx, "db-1", "p-new", time.Millisecond)
			return err
		}},
		{"BackupManagedDatabase", func(c *Client) error {
			_, err := c.BackupManagedDatabase(context.Background(), "db-1")
			return err
		}},
		{"CreateInstanceBackup", func(c *Client) error {
			return c.CreateInstanceBackup(context.Background(), "vm-1", map[string]any{})
		}},
		{"ApplyDatabaseParameterGroupWithResult", func(c *Client) error {
			_, err := c.ApplyDatabaseParameterGroupWithResult(context.Background(), "db-1", map[string]any{"parameter_group_id": "pg-1", "restart": "now"})
			return err
		}},
		{"RestoreManagedDatabase", func(c *Client) error {
			return c.RestoreManagedDatabase(context.Background(), "db-1", map[string]any{"backup_id": "b-1"})
		}},
		{"RestoreManagedDatabasePitr", func(c *Client) error {
			return c.RestoreManagedDatabasePitr(context.Background(), "db-1", map[string]any{"target_time": "2026-12-01T00:00:00Z"})
		}},
		{"RetryManagedDatabasePitrWithOptions", func(c *Client) error {
			return c.RetryManagedDatabasePitrWithOptions(context.Background(), "db-1", true)
		}},
		{"AttachDatabaseToBackupPolicyWithOptions", func(c *Client) error {
			return c.AttachDatabaseToBackupPolicyWithOptions(context.Background(), "pol-1", "db-1", true)
		}},
		{"DetachDatabaseFromBackupPolicyWithOptions", func(c *Client) error {
			return c.DetachDatabaseFromBackupPolicyWithOptions(context.Background(), "pol-1", "db-1", true)
		}},
		{"RestartManagedDatabase", func(c *Client) error {
			return c.RestartManagedDatabase(context.Background(), "db-1")
		}},
		{"RestartManagedDatabaseWithMessage", func(c *Client) error {
			_, err := c.RestartManagedDatabaseWithMessage(context.Background(), "db-1")
			return err
		}},
		{"RetryManagedDatabase", func(c *Client) error {
			return c.RetryManagedDatabase(context.Background(), "db-1")
		}},
		{"ResetManagedDatabasePassword", func(c *Client) error {
			_, err := c.ResetManagedDatabasePassword(context.Background(), "db-1")
			return err
		}},
		{"ResyncManagedDatabaseReplicas", func(c *Client) error {
			return c.ResyncManagedDatabaseReplicas(context.Background(), "db-1")
		}},
		{"PromoteManagedDatabase", func(c *Client) error {
			return c.PromoteManagedDatabase(context.Background(), "db-1")
		}},
		{"DeleteManagedDatabase", func(c *Client) error {
			return c.DeleteManagedDatabase(context.Background(), "db-1")
		}},
		{"DeleteManagedDatabaseWithBackups", func(c *Client) error {
			_, err := c.DeleteManagedDatabaseWithBackups(context.Background(), "db-1", true)
			return err
		}},
		{"CreateDBBackupPolicy", func(c *Client) error {
			_, err := c.CreateDBBackupPolicy(context.Background(), map[string]any{"name": "p"})
			return err
		}},
		{"DeleteDBBackupPolicy", func(c *Client) error {
			return c.DeleteDBBackupPolicy(context.Background(), "pol-1")
		}},
		{"CreateDBParameterGroup", func(c *Client) error {
			_, err := c.CreateDBParameterGroup(context.Background(), map[string]any{"name": "g"})
			return err
		}},
		{"DeleteDBParameterGroup", func(c *Client) error {
			return c.DeleteDBParameterGroup(context.Background(), "pg-1")
		}},
	}

	for _, tc := range cases {
		for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusTooManyRequests, 0} {
			name := tc.name
			if status == 0 {
				name += "/lost_connection"
			} else {
				name += "/" + http.StatusText(status)
			}
			t.Run(name, func(t *testing.T) {
				var writes atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"success":true,"managed_database":{"id":"db-1","db_plan_id":"p-old","resize_pending":false}}`))
						return
					}
					writes.Add(1)
					if status == 0 {
						h, _, err := w.(http.Hijacker).Hijack()
						if err == nil {
							_ = h.Close()
						}
						return
					}
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"message":"upstream failed"}`))
				}))
				defer srv.Close()

				c := New(srv.URL+"/api", "tok", 5*time.Second, false)
				c.retryBaseDelay = time.Millisecond
				err := tc.call(c)
				if err == nil {
					t.Fatalf("%s: expected error on status %d, got nil", name, status)
				}
				if got := writes.Load(); got != 1 {
					t.Fatalf("%s: write attempts = %d; want exactly 1", name, got)
				}
			})
		}
	}
}

func TestReadsKeepFourAttemptsOn500(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(c *Client) error
	}{
		{"GetManagedDatabase", func(c *Client) error { _, err := c.GetManagedDatabase(context.Background(), "db-1"); return err }},
		{"GetTask", func(c *Client) error { _, err := c.GetTask(context.Background(), "task-1"); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"boom"}`))
			}))
			defer srv.Close()

			c := New(srv.URL+"/api", "tok", 5*time.Second, false)
			c.retryBaseDelay = time.Millisecond
			if err := tc.call(c); err == nil {
				t.Fatalf("expected error")
			}
			if got := reads.Load(); got != 4 {
				t.Fatalf("read attempts = %d; want 4", got)
			}
		})
	}
}

func TestUpgradeManagedDatabaseWithOptions(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"Upgrade queued; offline during upgrade.","task_id":"task-upg-2"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 5*time.Second, false)
	res, err := c.UpgradeManagedDatabaseWithOptions(context.Background(), "db-1", "8.4", "pg-84")
	if err != nil {
		t.Fatal(err)
	}
	if res.TaskID != "task-upg-2" || !strings.Contains(res.Message, "offline") {
		t.Fatalf("result = %+v", res)
	}
	if bodies[0]["target_version"] != "8.4" || bodies[0]["parameter_group_id"] != "pg-84" {
		t.Fatalf("body = %v", bodies[0])
	}
	_, err = c.UpgradeManagedDatabaseWithOptions(context.Background(), "db-1", "8.4", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, present := bodies[1]["parameter_group_id"]; present {
		t.Fatalf("empty parameterGroupID must be omitted, got %v", bodies[1])
	}
}

func TestGetTaskAndUpdateDBParameterGroupWithResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		switch r.URL.Path {
		case "/api/task/t-1":
			_, _ = w.Write([]byte(`{"success":true,"task":{"id":"t-1","status":"failed","message":"[upgrade] Disk full."}}`))
		case "/api/db/parameter-group/pg-1":
			_, _ = w.Write([]byte(`{"success":true,"parameter_group":{"id":"pg-1"},"databases_waiting":2}`))
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 5*time.Second, false)
	task, err := c.GetTask(context.Background(), "t-1")
	if err != nil || task["status"] != "failed" {
		t.Fatalf("GetTask = %v err=%v", task, err)
	}
	res, err := c.UpdateDBParameterGroupWithResult(context.Background(), "pg-1", map[string]any{"parameters": map[string]any{"max_connections": 200}})
	if err != nil || res["databases_waiting"] != float64(2) {
		t.Fatalf("UpdateDBParameterGroupWithResult = %v err=%v", res, err)
	}
}

func TestUncertainWriteTransportErrorHint(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(c *Client) error
	}{
		{"create", func(c *Client) error {
			_, err := c.CreateManagedDatabase(context.Background(), map[string]any{})
			return err
		}},
		{"replica", func(c *Client) error {
			_, err := c.CreateDatabaseReplica(context.Background(), "db-1", nil)
			return err
		}},
		{"upgrade", func(c *Client) error {
			_, err := c.UpgradeManagedDatabaseWithOptions(context.Background(), "db-1", "8.4", "")
			return err
		}},
		{"restore", func(c *Client) error { return c.RestoreManagedDatabase(context.Background(), "db-1", nil) }},
		{"restore_pitr", func(c *Client) error { return c.RestoreManagedDatabasePitr(context.Background(), "db-1", nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h, _, _ := w.(http.Hijacker).Hijack()
				_ = h.Close()
			}))
			defer srv.Close()
			err := tc.call(New(srv.URL+"/api", "tok", 5*time.Second, false))
			if err == nil || !strings.Contains(err.Error(), "may have been created or started") || !strings.Contains(err.Error(), "check the panel") {
				t.Fatalf("%s: got err=%v, want uncertain-write hint", tc.name, err)
			}
		})
	}
}

func TestUpgradeManagedDatabaseWithTaskReturnsTaskID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["target_version"] != "8.4" {
			t.Errorf("target_version = %v; want 8.4", body["target_version"])
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"Upgrade queued.","task_id":"task-upg-1"}`))
	}))
	defer srv.Close()

	taskID, err := New(srv.URL+"/api", "tok", 5*time.Second, false).UpgradeManagedDatabaseWithTask(context.Background(), "db-1", "8.4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if taskID != "task-upg-1" {
		t.Fatalf("taskID = %q; want task-upg-1", taskID)
	}
}

func TestConfirmRestartBodyPresence(t *testing.T) {
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"ok","restart_pending":true}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 5*time.Second, false)

	if err := c.AttachDatabaseToBackupPolicyWithOptions(context.Background(), "p1", "d1", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := lastBody["confirm_restart"]; ok {
		t.Fatalf("attach(false) must omit confirm_restart, got %v", lastBody)
	}
	if err := c.AttachDatabaseToBackupPolicyWithOptions(context.Background(), "p1", "d1", true); err != nil {
		t.Fatal(err)
	}
	if lastBody["confirm_restart"] != true {
		t.Fatalf("attach(true) confirm_restart = %v; want true", lastBody["confirm_restart"])
	}

	if err := c.DetachDatabaseFromBackupPolicyWithOptions(context.Background(), "p1", "d1", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := lastBody["confirm_restart"]; ok {
		t.Fatalf("detach(false) must omit confirm_restart, got %v", lastBody)
	}
	if err := c.DetachDatabaseFromBackupPolicyWithOptions(context.Background(), "p1", "d1", true); err != nil {
		t.Fatal(err)
	}
	if lastBody["confirm_restart"] != true {
		t.Fatalf("detach(true) confirm_restart = %v; want true", lastBody["confirm_restart"])
	}

	if err := c.RetryManagedDatabasePitrWithOptions(context.Background(), "d1", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := lastBody["confirm_restart"]; ok {
		t.Fatalf("retry-pitr(false) must omit confirm_restart, got %v", lastBody)
	}
	if err := c.RetryManagedDatabasePitrWithOptions(context.Background(), "d1", true); err != nil {
		t.Fatal(err)
	}
	if lastBody["confirm_restart"] != true {
		t.Fatalf("retry-pitr(true) confirm_restart = %v; want true", lastBody["confirm_restart"])
	}

	res, err := c.ApplyDatabaseParameterGroupWithResult(context.Background(), "d1", map[string]any{"parameter_group_id": "pg-1", "restart": "later"})
	if err != nil {
		t.Fatal(err)
	}
	if res["restart_pending"] != true {
		t.Fatalf("restart_pending = %v; want true", res["restart_pending"])
	}
	if !strings.EqualFold(lastBody["restart"].(string), "later") {
		t.Fatalf("restart = %v; want later", lastBody["restart"])
	}
}
