package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

type dbDelFake struct {
	deletes      int32
	shows        int32
	mu           sync.Mutex
	deleteBodies [][]byte
	onDelete     func(n int32, w http.ResponseWriter, body []byte)
	showReply    func(n int32) (int, string)
}

func (f *dbDelFake) bodies() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]byte, len(f.deleteBodies))
	copy(out, f.deleteBodies)
	return out
}

type dbDelResourceSpec struct {
	name          string
	kind          string // "managed_database" or "db_replica"
	engine        string
	deleteBackups bool
}

func (s dbDelResourceSpec) invokeDelete(t *testing.T, ctx context.Context, f *dbDelFake, deleteTimeout string) resource.DeleteResponse {
	t.Helper()
	t.Setenv("IAAS_INSTANCE_POLL_INTERVAL", "2ms")

	const dbID = "db-1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/api/database/"+dbID:
			raw, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.deleteBodies = append(f.deleteBodies, raw)
			f.mu.Unlock()
			f.onDelete(atomic.AddInt32(&f.deletes, 1), w, raw)
		case r.Method == http.MethodGet && r.URL.Path == "/api/database/"+dbID:
			code, body := f.showReply(atomic.AddInt32(&f.shows, 1))
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	c := client.New(srv.URL+"/api", "tok", 5*time.Second, false)

	var res resource.Resource
	switch s.kind {
	case "managed_database":
		res = &managedDatabaseResource{client: c}
	case "db_replica":
		res = &dbReplicaResource{client: c}
	default:
		t.Fatalf("unknown resource kind %q", s.kind)
	}

	var sresp resource.SchemaResponse
	res.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
	typ := sresp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	vals["id"] = tftypes.NewValue(tftypes.String, dbID)
	if s.kind == "managed_database" {
		if s.engine != "" {
			vals["engine"] = tftypes.NewValue(tftypes.String, s.engine)
		}
		if s.deleteBackups {
			vals["delete_backups"] = tftypes.NewValue(tftypes.Bool, true)
		}
	}
	if deleteTimeout != "" {
		tObj := typ.AttributeTypes["timeouts"].(tftypes.Object)
		tVals := map[string]tftypes.Value{}
		for k, at := range tObj.AttributeTypes {
			tVals[k] = tftypes.NewValue(at, nil)
		}
		tVals["delete"] = tftypes.NewValue(tftypes.String, deleteTimeout)
		vals["timeouts"] = tftypes.NewValue(tObj, tVals)
	}

	req := resource.DeleteRequest{
		State: tfsdk.State{
			Schema: sresp.Schema,
			Raw:    tftypes.NewValue(typ, vals),
		},
	}
	var resp resource.DeleteResponse
	res.Delete(ctx, req, &resp)
	return resp
}

func installFakeDeleteClock(t *testing.T) (*[]time.Duration, func() time.Duration) {
	t.Helper()
	start := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	now := start
	var waits []time.Duration

	databaseDeleteNow = func() time.Time { return now }
	databaseDeleteSleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		waits = append(waits, d)
		now = now.Add(d)
		return nil
	}
	t.Cleanup(func() {
		databaseDeleteNow = nil
		databaseDeleteSleep = nil
	})
	return &waits, func() time.Duration { return now.Sub(start) }
}

func dbDelOK(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"success":true,"message":"Managed database deleted."}`))
}

const dbDestroyingShow = `{"success":true,"managed_database":{"id":"db-1","status":"destroying"}}`

var allDBDeleteTargets = []dbDelResourceSpec{
	{name: "managed_database_sql", kind: "managed_database", engine: "mysql", deleteBackups: true},
	{name: "managed_database_cache", kind: "managed_database", engine: "valkey", deleteBackups: true},
	{name: "db_replica", kind: "db_replica"},
}

func TestDatabaseDelete_PublicIPInFlightTwiceThen200(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			waits, _ := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					switch n {
					case 1:
						w.Header().Set("Retry-After", "30")
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"public_ip_operation_in_flight","message":"A public IP change is in flight."}`))
					case 2:
						w.Header().Set("Retry-After", "45")
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"public_ip_operation_in_flight","message":"A public IP change is still in flight."}`))
					default:
						dbDelOK(w)
					}
				},
				showReply: func(n int32) (int, string) {
					if n < 2 {
						return http.StatusOK, dbDestroyingShow
					}
					return http.StatusNotFound, `{"message":"Managed Database not found"}`
				},
			}

			resp := target.invokeDelete(t, context.Background(), f, "")
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if got := atomic.LoadInt32(&f.deletes); got != 3 {
				t.Fatalf("deletes = %d; want 3", got)
			}
			if got := atomic.LoadInt32(&f.shows); got != 2 {
				t.Fatalf("shows = %d; want 2 (destroying then 404)", got)
			}
			wantWaits := []time.Duration{30 * time.Second, 45 * time.Second}
			if !reflect.DeepEqual(*waits, wantWaits) {
				t.Fatalf("waits = %v; want %v", *waits, wantWaits)
			}

			bodies := f.bodies()
			if target.deleteBackups {
				for i, raw := range bodies {
					var body map[string]any
					if err := json.Unmarshal(raw, &body); err != nil {
						t.Fatalf("attempt %d: invalid JSON body %q: %v", i+1, string(raw), err)
					}
					if body["delete_backups"] != true {
						t.Fatalf("attempt %d: delete_backups = %v; want true (must be preserved across retries)", i+1, body["delete_backups"])
					}
				}
			} else {
				for i, raw := range bodies {
					if len(strings.TrimSpace(string(raw))) != 0 {
						t.Fatalf("attempt %d: unexpected body %q for replica delete", i+1, string(raw))
					}
				}
			}
		})
	}
}

func TestDatabaseDelete_RefusedBackoffCapThen200(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			waits, _ := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					if n <= 4 {
						// Include a small Retry-After header on attempt 1 to confirm
						// database_delete_refused uses its own 15s->30s->60s->60s backoff.
						if n == 1 {
							w.Header().Set("Retry-After", "5")
						}
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"database_delete_refused","message":"Backing host refused delete temporarily."}`))
						return
					}
					dbDelOK(w)
				},
				showReply: func(n int32) (int, string) {
					if n < 2 {
						return http.StatusOK, dbDestroyingShow
					}
					return http.StatusNotFound, `{"message":"Managed Database not found"}`
				},
			}

			resp := target.invokeDelete(t, context.Background(), f, "")
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if got := atomic.LoadInt32(&f.deletes); got != 5 {
				t.Fatalf("deletes = %d; want 5", got)
			}
			if got := atomic.LoadInt32(&f.shows); got != 2 {
				t.Fatalf("shows = %d; want 2", got)
			}
			wantWaits := []time.Duration{
				15 * time.Second,
				30 * time.Second,
				60 * time.Second,
				60 * time.Second,
			}
			if !reflect.DeepEqual(*waits, wantWaits) {
				t.Fatalf("waits = %v; want %v", *waits, wantWaits)
			}
			if target.deleteBackups {
				for i, raw := range f.bodies() {
					var body map[string]any
					if err := json.Unmarshal(raw, &body); err != nil || body["delete_backups"] != true {
						t.Fatalf("attempt %d: body = %q; want delete_backups=true", i+1, string(raw))
					}
				}
			}
		})
	}
}

func TestDatabaseDelete_RetryAfterClamping(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			waits, _ := installFakeDeleteClock(t)
			headers := []string{"", "0", "2", "45", "300"}
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					idx := int(n) - 1
					if idx < len(headers) {
						if headers[idx] != "" {
							w.Header().Set("Retry-After", headers[idx])
						}
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"public_ip_operation_in_flight","message":"A public IP change is in flight."}`))
						return
					}
					dbDelOK(w)
				},
				showReply: func(int32) (int, string) {
					return http.StatusNotFound, `{"message":"Managed Database not found"}`
				},
			}

			resp := target.invokeDelete(t, context.Background(), f, "")
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if got := atomic.LoadInt32(&f.deletes); got != int32(len(headers)+1) {
				t.Fatalf("deletes = %d; want %d", got, len(headers)+1)
			}
			if got := atomic.LoadInt32(&f.shows); got != 1 {
				t.Fatalf("shows = %d; want 1", got)
			}
			wantWaits := []time.Duration{
				30 * time.Second,  // missing -> default 30s
				30 * time.Second,  // 0 -> default 30s
				5 * time.Second,   // 2s -> min 5s
				45 * time.Second,  // 45s -> exact 45s
				120 * time.Second, // 300s -> max 120s
			}
			if !reflect.DeepEqual(*waits, wantWaits) {
				t.Fatalf("waits = %v; want %v", *waits, wantWaits)
			}
		})
	}
}

func TestDatabaseDelete_RefusedUntilTimeoutPreservesLastReasonAndMessage(t *testing.T) {
	cases := []struct {
		name           string
		reason         string
		retryAfter     string
		deleteTimeout  string
		wantDeletes    int32
		wantWaits      []time.Duration
		wantElapsed    time.Duration
		finalMessage   string
		earlierMessage string
	}{
		{
			name:           "database_delete_refused",
			reason:         client.ReasonDatabaseDeleteRefused,
			deleteTimeout:  "2m",
			wantDeletes:    4,
			wantWaits:      []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second},
			wantElapsed:    105 * time.Second,
			earlierMessage: "earlier refusal should not win",
			finalMessage:   "host still busy deleting backing VM",
		},
		{
			name:           "public_ip_operation_in_flight",
			reason:         client.ReasonPublicIPOperationInFlight,
			retryAfter:     "45",
			deleteTimeout:  "2m",
			wantDeletes:    3,
			wantWaits:      []time.Duration{45 * time.Second, 45 * time.Second},
			wantElapsed:    90 * time.Second,
			earlierMessage: "earlier ip operation should not win",
			finalMessage:   "public IP release still in flight on node",
		},
	}

	for _, target := range allDBDeleteTargets {
		for _, tc := range cases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				waits, elapsed := installFakeDeleteClock(t)
				f := &dbDelFake{
					onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
						if tc.retryAfter != "" {
							w.Header().Set("Retry-After", tc.retryAfter)
						}
						msg := tc.earlierMessage
						if n == tc.wantDeletes {
							msg = tc.finalMessage
						}
						w.WriteHeader(http.StatusConflict)
						_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":%q}`, tc.reason, msg)
					},
					showReply: func(int32) (int, string) {
						return http.StatusOK, dbDestroyingShow
					},
				}

				resp := target.invokeDelete(t, context.Background(), f, tc.deleteTimeout)
				if !resp.Diagnostics.HasError() {
					t.Fatal("expected timeout failure diagnostic, got none")
				}
				detail := resp.Diagnostics.Errors()[0].Detail()
				if !strings.Contains(detail, tc.finalMessage) {
					t.Errorf("diagnostic detail %q missing last panel message %q", detail, tc.finalMessage)
				}
				wantReason := "(reason: " + tc.reason + ")"
				if !strings.Contains(detail, wantReason) {
					t.Errorf("diagnostic detail %q missing %q", detail, wantReason)
				}
				if strings.Contains(detail, tc.earlierMessage) {
					t.Errorf("diagnostic detail %q kept stale earlier message instead of last attempt", detail)
				}
				if got := atomic.LoadInt32(&f.deletes); got != tc.wantDeletes {
					t.Fatalf("deletes = %d; want %d", got, tc.wantDeletes)
				}
				if got := atomic.LoadInt32(&f.shows); got != 0 {
					t.Fatalf("shows = %d; want 0 (never poll GET on refused delete)", got)
				}
				if !reflect.DeepEqual(*waits, tc.wantWaits) {
					t.Fatalf("waits = %v; want %v", *waits, tc.wantWaits)
				}
				if got := elapsed(); got != tc.wantElapsed {
					t.Fatalf("elapsed = %v; want %v (must not oversleep past deadline)", got, tc.wantElapsed)
				}
			})
		}
	}
}

func TestDatabaseDelete_Repeat404IsSuccessWithoutPolling(t *testing.T) {
	cases := []struct {
		name       string
		reason     string
		retryAfter string
		wantWait   time.Duration
	}{
		{
			name:       "after_public_ip_operation_in_flight",
			reason:     client.ReasonPublicIPOperationInFlight,
			retryAfter: "",
			wantWait:   30 * time.Second,
		},
		{
			name:     "after_database_delete_refused",
			reason:   client.ReasonDatabaseDeleteRefused,
			wantWait: 15 * time.Second,
		},
	}

	for _, target := range allDBDeleteTargets {
		for _, tc := range cases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				waits, _ := installFakeDeleteClock(t)
				f := &dbDelFake{
					onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
						if n == 1 {
							if tc.retryAfter != "" {
								w.Header().Set("Retry-After", tc.retryAfter)
							}
							w.WriteHeader(http.StatusConflict)
							_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":"retryable refusal"}`, tc.reason)
							return
						}
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"message":"Managed Database not found"}`))
					},
					showReply: func(int32) (int, string) {
						return http.StatusOK, dbDestroyingShow
					},
				}

				resp := target.invokeDelete(t, context.Background(), f, "")
				if resp.Diagnostics.HasError() {
					t.Fatalf("404 on repeat must succeed cleanly; got diags: %v", resp.Diagnostics)
				}
				if got := atomic.LoadInt32(&f.deletes); got != 2 {
					t.Fatalf("deletes = %d; want 2", got)
				}
				if got := atomic.LoadInt32(&f.shows); got != 0 {
					t.Fatalf("shows = %d; want 0 (skip GET polling when repeat DELETE returns 404)", got)
				}
				wantWaits := []time.Duration{tc.wantWait}
				if !reflect.DeepEqual(*waits, wantWaits) {
					t.Fatalf("waits = %v; want %v", *waits, wantWaits)
				}
			})
		}
	}
}

func TestDatabaseDelete_Initial404PreservedAsError(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			waits, _ := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(_ int32, w http.ResponseWriter, _ []byte) {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"Managed Database not found"}`))
				},
				showReply: func(int32) (int, string) {
					return http.StatusNotFound, `{}`
				},
			}

			resp := target.invokeDelete(t, context.Background(), f, "")
			if !resp.Diagnostics.HasError() {
				t.Fatal("initial 404 on attempt 1 must preserve error diagnostic")
			}
			if detail := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(detail, "Managed Database not found") {
				t.Errorf("diagnostic detail %q missing 404 message", detail)
			}
			if got := atomic.LoadInt32(&f.deletes); got != 1 {
				t.Fatalf("deletes = %d; want 1", got)
			}
			if got := atomic.LoadInt32(&f.shows); got != 0 {
				t.Fatalf("shows = %d; want 0", got)
			}
			if len(*waits) != 0 {
				t.Fatalf("waits = %v; want none", *waits)
			}
		})
	}
}

func TestDatabaseDelete_ContextCancelDuringWaitStopsImmediately(t *testing.T) {
	cases := []struct {
		name       string
		reason     string
		retryAfter string
	}{
		{
			name:       "public_ip_operation_in_flight",
			reason:     client.ReasonPublicIPOperationInFlight,
			retryAfter: "120",
		},
		{
			name:   "database_delete_refused",
			reason: client.ReasonDatabaseDeleteRefused,
		},
	}

	for _, target := range allDBDeleteTargets {
		for _, tc := range cases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				// Deliberately leave databaseDeleteSleep nil so the real time.NewTimer
				// + ctx.Done() path is exercised.
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				firstAttempt := make(chan struct{})
				var once sync.Once
				f := &dbDelFake{
					onDelete: func(_ int32, w http.ResponseWriter, _ []byte) {
						if tc.retryAfter != "" {
							w.Header().Set("Retry-After", tc.retryAfter)
						}
						w.WriteHeader(http.StatusConflict)
						_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":"waiting on host"}`, tc.reason)
						once.Do(func() { close(firstAttempt) })
					},
					showReply: func(int32) (int, string) {
						return http.StatusOK, dbDestroyingShow
					},
				}

				go func() {
					<-firstAttempt
					time.Sleep(20 * time.Millisecond)
					cancel()
				}()

				start := time.Now()
				resp := target.invokeDelete(t, ctx, f, "")
				elapsed := time.Since(start)

				if elapsed > time.Second {
					t.Fatalf("Delete took %v after cancel; must stop immediately", elapsed)
				}
				if !resp.Diagnostics.HasError() {
					t.Fatal("expected context cancellation diagnostic, got none")
				}
				if detail := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(detail, context.Canceled.Error()) {
					t.Errorf("diagnostic detail %q missing context canceled", detail)
				}
				if got := atomic.LoadInt32(&f.deletes); got != 1 {
					t.Fatalf("deletes = %d; want 1 (no further HTTP calls after cancel)", got)
				}
				if got := atomic.LoadInt32(&f.shows); got != 0 {
					t.Fatalf("shows = %d; want 0", got)
				}
			})
		}
	}
}

func TestDatabaseDelete_NonRetryableStatusesFailImmediately(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		reason  string
		message string
	}{
		{
			name:    "409_has_replicas",
			status:  http.StatusConflict,
			reason:  "has_replicas",
			message: "Delete read replicas before deleting the primary database.",
		},
		{
			name:    "422_cluster_member_delete_not_supported",
			status:  http.StatusUnprocessableEntity,
			reason:  "cluster_member_delete_not_supported",
			message: "Cluster members cannot be deleted directly.",
		},
		{
			name:    "500_internal_error",
			status:  http.StatusInternalServerError,
			reason:  "",
			message: "Internal server error.",
		},
		{
			name:    "422_with_database_delete_refused_reason",
			status:  http.StatusUnprocessableEntity,
			reason:  client.ReasonDatabaseDeleteRefused,
			message: "Wrong status code for retry.",
		},
		{
			name:    "500_with_public_ip_reason",
			status:  http.StatusInternalServerError,
			reason:  client.ReasonPublicIPOperationInFlight,
			message: "Server error must not retry.",
		},
		{
			name:    "409_empty_reason",
			status:  http.StatusConflict,
			reason:  "",
			message: "Unclassified conflict.",
		},
	}

	for _, target := range allDBDeleteTargets {
		for _, tc := range cases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				waits, _ := installFakeDeleteClock(t)
				f := &dbDelFake{
					onDelete: func(_ int32, w http.ResponseWriter, _ []byte) {
						w.WriteHeader(tc.status)
						if tc.reason != "" {
							_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":%q}`, tc.reason, tc.message)
						} else {
							_, _ = fmt.Fprintf(w, `{"success":false,"message":%q}`, tc.message)
						}
					},
					showReply: func(int32) (int, string) {
						return http.StatusOK, dbDestroyingShow
					},
				}

				resp := target.invokeDelete(t, context.Background(), f, "")
				if !resp.Diagnostics.HasError() {
					t.Fatalf("expected error diagnostic for %s, got none", tc.name)
				}
				detail := resp.Diagnostics.Errors()[0].Detail()
				if !strings.Contains(detail, tc.message) {
					t.Errorf("diagnostic detail %q missing message %q", detail, tc.message)
				}
				if tc.reason != "" {
					wantReason := "(reason: " + tc.reason + ")"
					if !strings.Contains(detail, wantReason) {
						t.Errorf("diagnostic detail %q missing %q", detail, wantReason)
					}
				}
				if got := atomic.LoadInt32(&f.deletes); got != 1 {
					t.Fatalf("deletes = %d; want 1 (zero retries)", got)
				}
				if got := atomic.LoadInt32(&f.shows); got != 0 {
					t.Fatalf("shows = %d; want 0 (zero GET polls)", got)
				}
				if len(*waits) != 0 {
					t.Fatalf("waits = %v; want zero waits", *waits)
				}
			})
		}
	}
}

func TestDeleteDatabaseWithRetry_ZeroTimeoutFallsBackToTenMinutes(t *testing.T) {
	waits, elapsed := installFakeDeleteClock(t)
	attempts := 0
	alreadyGone, _, err := deleteDatabaseWithRetry(context.Background(), 0, func() error {
		attempts++
		return &client.APIError{
			Status:     http.StatusConflict,
			Reason:     client.ReasonPublicIPOperationInFlight,
			Message:    "IP detach in flight",
			RetryAfter: 120 * time.Second,
		}
	})
	if alreadyGone {
		t.Fatal("alreadyGone = true; want false")
	}
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != client.ReasonPublicIPOperationInFlight {
		t.Fatalf("err = %v; want APIError with reason %s", err, client.ReasonPublicIPOperationInFlight)
	}
	// With a 10m (600s) default deadline and 120s waits:
	// T=0 -> +120s (120) -> +120s (240) -> +120s (360) -> +120s (480) -> next 120s hits 600s deadline and stops.
	wantWaits := []time.Duration{
		120 * time.Second,
		120 * time.Second,
		120 * time.Second,
		120 * time.Second,
	}
	if attempts != 5 {
		t.Fatalf("attempts = %d; want 5", attempts)
	}
	if !reflect.DeepEqual(*waits, wantWaits) {
		t.Fatalf("waits = %v; want %v", *waits, wantWaits)
	}
	if got := elapsed(); got != 8*time.Minute {
		t.Fatalf("elapsed = %v; want 8m", got)
	}
}
