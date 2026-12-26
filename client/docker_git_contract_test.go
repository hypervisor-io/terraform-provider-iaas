package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDockerGitControlsPreserveTypedRefusalsWithoutReplay(t *testing.T) {
	for _, refusal := range []struct {
		status int
		reason string
	}{
		{409, "git_deployment_in_progress"}, {403, "insufficient_scope"}, {409, "git_source_retry_unsupported"},
	} {
		for _, operation := range []string{"delete", "retry", "check-status", "start", "stop", "restart", "remove"} {
			t.Run(operation+"/"+refusal.reason, func(t *testing.T) {
				calls := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					expected := "/api/instance/inst-1/docker/dep-1"
					method := "DELETE"
					if operation != "delete" {
						expected += "/" + operation
						method = "POST"
					}
					if r.Method != method || r.URL.Path != expected {
						t.Errorf("request=%s %s", r.Method, r.URL.Path)
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(refusal.status)
					fmt.Fprintf(w, `{"success":false,"reason":%q,"message":"Control refused."}`, refusal.reason)
				}))
				defer srv.Close()
				c := New(srv.URL+"/api", "tok", time.Second, false)
				ctx := context.Background()
				var err error
				switch operation {
				case "delete":
					err = c.DeleteDockerDeployment(ctx, "inst-1", "dep-1")
				case "retry":
					_, err = c.RetryDockerDeployment(ctx, "inst-1", "dep-1")
				case "check-status":
					_, err = c.CheckDockerDeploymentStatus(ctx, "inst-1", "dep-1")
				default:
					_, err = c.ControlDockerDeployment(ctx, "inst-1", "dep-1", operation)
				}
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Status != refusal.status || apiErr.Reason != refusal.reason || calls != 1 {
					t.Fatalf("calls=%d err=%+v", calls, err)
				}
			})
		}
	}
}

func TestDockerGitReadAcceptsOmittedBuildLog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":true,"docker_enabled":1,"deployments":[{"id":"dep-1","status":"running","git_application_id":"app-1"}]}`)
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", time.Second, false)
	row, err := c.GetDockerDeployment(context.Background(), "inst-1", "dep-1")
	if err != nil || row["status"] != "running" {
		t.Fatalf("row=%+v err=%v", row, err)
	}
	if _, ok := row["build_log"]; ok {
		t.Fatal("client fabricated a build log")
	}
}
