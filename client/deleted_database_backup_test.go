package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDeletedDatabaseBackupEndpoints(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"b1"}],"meta":{"current_page":1,"last_page":1}}`))
		case r.Method == "POST":
			w.WriteHeader(202)
			_, _ = w.Write([]byte(`{"success":true,"data":{"managed_database_id":"n","task_id":"t","status":"restoring"}}`))
		default:
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	ctx := context.Background()
	items, err := c.ListDeletedDatabaseBackups(ctx, "db 1")
	if err != nil || len(items) != 1 {
		t.Fatalf("list: %v %v", items, err)
	}
	if err := c.DeleteDeletedDatabaseBackup(ctx, "b1"); err != nil {
		t.Fatal(err)
	}
	res, err := c.RestoreDeletedDatabaseBackupToNew(ctx, "b1", map[string]any{"name": "x"})
	if err != nil || res.Status != "restoring" || res.TaskID != "t" {
		t.Fatalf("restore: %+v %v", res, err)
	}
	want := []string{
		"GET /api/deleted-database-backups?database_id=db+1 ",
		"DELETE /api/deleted-database-backups/b1 ",
		"POST /api/deleted-database-backups/b1/restore-to-new {\"name\":\"x\"}",
	}
	for i, w := range want {
		if i >= len(seen) || seen[i] != w {
			t.Errorf("request %d = %q, want %q", i, seen[i], w)
		}
	}
	if _, err := c.RestoreDeletedDatabaseBackupToNew(ctx, "", nil); err == nil {
		t.Error("empty id must fail")
	}
}
