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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"success":true,"managed_database":{"id":"db-1","db_plan_id":"p-old","resize_pending":false}}`))
					return
				}
				writes.Add(1)
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"message":"upstream failed"}`))
			}))
			defer srv.Close()

			c := New(srv.URL+"/api", "tok", 5*time.Second, false)
			err := tc.call(c)
			if err == nil {
				t.Fatalf("%s: expected error on 502, got nil", tc.name)
			}
			if got := writes.Load(); got != 1 {
				t.Fatalf("%s: write attempts = %d; want exactly 1", tc.name, got)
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
