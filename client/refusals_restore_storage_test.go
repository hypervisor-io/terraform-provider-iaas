package client_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

func TestUnitNeededByBackupsRefusal(t *testing.T) {
	const msg = "This bucket holds backups of deleted databases, so it was not deleted. Delete those backups first."
	srv := acctest.NewMockServer(t)
	body := `{"success":false,"reason":"needed_by_backups","message":"` + msg + `"}`
	srv.HandleJSON("DELETE", "/object-storage/bucket/b1", http.StatusConflict, body)
	srv.HandleJSON("DELETE", "/object-storage/access-key/k1", http.StatusConflict, body)
	c := client.New(srv.Endpoint(), "token", 10*time.Second, false)

	for name, err := range map[string]error{
		"bucket": c.DeleteS3Bucket(context.Background(), "b1"),
		"key":    c.DeleteS3AccessKey(context.Background(), "k1"),
	} {
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Reason != client.ReasonNeededByBackups {
			t.Fatalf("%s: unexpected error %v", name, err)
		}
		for _, want := range []string{msg, "nothing was deleted", "/deleted-database-backups/"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: error %q lacks %q", name, err, want)
			}
		}
	}
	if n := len(srv.Requests("DELETE", "/object-storage/bucket/b1")); n != 1 {
		t.Fatalf("the refusal must not be replayed, got %d requests", n)
	}
}

func TestUnitPitrTargetTimeRefusalKeepsNearestTimes(t *testing.T) {
	const msg = "The transaction logs stored for this database do not reach that time. Nearest times that can be restored: 2026-05-21T10:00:00+00:00 before it and 2026-05-21T16:00:00+00:00 after it."
	srv := acctest.NewMockServer(t)
	srv.HandleJSON("POST", "/database/d1/restore-pitr", http.StatusUnprocessableEntity,
		`{"success":false,"reason":"target_time_out_of_range","message":"`+msg+`"}`)
	c := client.New(srv.Endpoint(), "token", 10*time.Second, false)

	err := c.RestoreManagedDatabasePitr(context.Background(), "d1", map[string]any{"target_time": "2026-05-21T12:00:00Z"})
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != client.ReasonTargetTimeOutOfRange {
		t.Fatalf("unexpected error %v", err)
	}
	if !strings.Contains(err.Error(), msg) {
		t.Fatalf("error %q lacks the panel's message", err)
	}
}
