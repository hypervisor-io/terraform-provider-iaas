package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRestoreInstanceBackupDeletionClaimContract(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/instance/inst-1/backup/backup-1/restore" {
					t.Errorf("unexpected restore request: %s %s", r.Method, r.URL.Path)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["target_disk_id"] != "disk-1" {
					t.Errorf("target disk changed: %v %#v", err, body)
				}
				w.WriteHeader(status)
				if status == http.StatusConflict {
					_, _ = w.Write([]byte(`{"success":false,"message":"This backup is being deleted and cannot be restored.","reason":"backup_being_deleted"}`))
				} else {
					_, _ = w.Write([]byte(`{"success":true,"message":"Backup restore queued successfully."}`))
				}
			}))
			defer srv.Close()
			err := New(srv.URL, "test", time.Second, false).RestoreInstanceBackup(context.Background(), "inst-1", "backup-1", map[string]any{"target_disk_id": "disk-1"})
			if calls.Load() != 1 {
				t.Fatalf("restore dispatch attempts = %d, want 1", calls.Load())
			}
			if status == http.StatusOK {
				if err != nil {
					t.Fatalf("queued restore rejected: %v", err)
				}
				return
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != status || apiErr.Reason != "backup_being_deleted" {
				t.Fatalf("lost deletion-claim refusal: %#v %v", apiErr, err)
			}
			if !strings.Contains(err.Error(), "cannot be restored") || !strings.Contains(err.Error(), "backup_being_deleted") {
				t.Fatalf("lost displayed refusal: %v", err)
			}
		})
	}
}
