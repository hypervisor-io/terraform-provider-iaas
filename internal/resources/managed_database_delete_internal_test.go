package resources

import (
	"bytes"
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
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"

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

func boolPtr(v bool) *bool { return &v }

type dbDelResourceSpec struct {
	name          string
	kind          string // "managed_database" or "db_replica"
	engine        string
	deleteBackups *bool // nil leaves attribute null in state
}

func (s dbDelResourceSpec) wantsDeleteBackupsBody() bool {
	return s.kind == "managed_database" && s.deleteBackups != nil && *s.deleteBackups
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
		if s.deleteBackups != nil {
			vals["delete_backups"] = tftypes.NewValue(tftypes.Bool, *s.deleteBackups)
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

type fakeDeleteClock struct {
	mu    sync.Mutex
	start time.Time
	now   time.Time
	waits []time.Duration
}

func (c *fakeDeleteClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeDeleteClock) elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now.Sub(c.start)
}

func (c *fakeDeleteClock) recordedWaits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.waits))
	copy(out, c.waits)
	return out
}

func installFakeDeleteClock(t *testing.T) *fakeDeleteClock {
	t.Helper()
	start := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	clk := &fakeDeleteClock{start: start, now: start}

	databaseDeleteNow = func() time.Time {
		clk.mu.Lock()
		defer clk.mu.Unlock()
		return clk.now
	}
	databaseDeleteSleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		clk.mu.Lock()
		clk.waits = append(clk.waits, d)
		clk.now = clk.now.Add(d)
		clk.mu.Unlock()
		return nil
	}
	t.Cleanup(func() {
		databaseDeleteNow = nil
		databaseDeleteSleep = nil
	})
	return clk
}

func dbDelOK(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"success":true,"message":"Managed database deleted."}`))
}

// unexpectedExtraDelete answers 500 (non-retryable) so any runaway retry loop
// fails immediately rather than spinning until test timeout.
func unexpectedExtraDelete(w http.ResponseWriter, n int32) {
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = fmt.Fprintf(w, `{"success":false,"message":"unexpected extra delete call #%d"}`, n)
}

const dbDestroyingShow = `{"success":true,"managed_database":{"id":"db-1","status":"destroying"}}`

var allDBDeleteTargets = []dbDelResourceSpec{
	{name: "managed_database_sql", kind: "managed_database", engine: "mysql", deleteBackups: boolPtr(true)},
	{name: "managed_database_cache", kind: "managed_database", engine: "valkey", deleteBackups: boolPtr(true)},
	{name: "db_replica", kind: "db_replica"},
}

func TestDatabaseDelete_PublicIPInFlightTwiceThen200(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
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
					case 3:
						dbDelOK(w)
					default:
						unexpectedExtraDelete(w, n)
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
			if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
				t.Fatalf("waits = %v; want %v", got, wantWaits)
			}

			bodies := f.bodies()
			if target.wantsDeleteBackupsBody() {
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

func TestDatabaseDelete_DeleteBackupsUnsetOrFalseOmitsBodyAcrossRetries(t *testing.T) {
	specs := []dbDelResourceSpec{
		{name: "managed_database_sql_nil", kind: "managed_database", engine: "mysql", deleteBackups: nil},
		{name: "managed_database_sql_false", kind: "managed_database", engine: "mysql", deleteBackups: boolPtr(false)},
		{name: "managed_database_cache_nil", kind: "managed_database", engine: "valkey", deleteBackups: nil},
		{name: "managed_database_cache_false", kind: "managed_database", engine: "valkey", deleteBackups: boolPtr(false)},
	}
	for _, target := range specs {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					switch n {
					case 1:
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"public_ip_operation_in_flight","message":"IP change in flight."}`))
					case 2:
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"database_delete_refused","message":"Host busy."}`))
					case 3:
						dbDelOK(w)
					default:
						unexpectedExtraDelete(w, n)
					}
				},
				showReply: func(int32) (int, string) {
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
			if got := atomic.LoadInt32(&f.shows); got != 1 {
				t.Fatalf("shows = %d; want 1", got)
			}
			wantWaits := []time.Duration{30 * time.Second, 15 * time.Second}
			if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
				t.Fatalf("waits = %v; want %v", got, wantWaits)
			}
			for i, raw := range f.bodies() {
				if len(raw) != 0 {
					t.Fatalf("attempt %d: body = %q; want empty body when delete_backups is unset or false", i+1, string(raw))
				}
			}
		})
	}
}

func TestDatabaseDelete_RefusedBackoffCapThen200(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					switch {
					case n <= 4:
						// Include a small Retry-After header on attempt 1 to confirm
						// database_delete_refused uses its own 15s->30s->60s->60s backoff.
						if n == 1 {
							w.Header().Set("Retry-After", "5")
						}
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"database_delete_refused","message":"Backing host refused delete temporarily."}`))
					case n == 5:
						dbDelOK(w)
					default:
						unexpectedExtraDelete(w, n)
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
			if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
				t.Fatalf("waits = %v; want %v", got, wantWaits)
			}
			if target.wantsDeleteBackupsBody() {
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

func TestDatabaseDelete_MixedRetryableReasonsThen200(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					switch n {
					case 1:
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"public_ip_operation_in_flight","message":"IP op 1"}`))
					case 2:
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"database_delete_refused","message":"Host busy"}`))
					case 3:
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"public_ip_operation_in_flight","message":"IP op 2"}`))
					case 4:
						dbDelOK(w)
					default:
						unexpectedExtraDelete(w, n)
					}
				},
				showReply: func(int32) (int, string) {
					return http.StatusNotFound, `{"message":"Managed Database not found"}`
				},
			}

			resp := target.invokeDelete(t, context.Background(), f, "")
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if got := atomic.LoadInt32(&f.deletes); got != 4 {
				t.Fatalf("deletes = %d; want 4", got)
			}
			if got := atomic.LoadInt32(&f.shows); got != 1 {
				t.Fatalf("shows = %d; want 1", got)
			}
			wantWaits := []time.Duration{
				30 * time.Second,
				15 * time.Second,
				30 * time.Second,
			}
			if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
				t.Fatalf("waits = %v; want %v", got, wantWaits)
			}
		})
	}
}

func TestDatabaseDelete_RetryAfterClamping(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
			headers := []string{"", "0", "2", "45", "300"}
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					idx := int(n) - 1
					switch {
					case idx < len(headers):
						if headers[idx] != "" {
							w.Header().Set("Retry-After", headers[idx])
						}
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"public_ip_operation_in_flight","message":"A public IP change is in flight."}`))
					case idx == len(headers):
						dbDelOK(w)
					default:
						unexpectedExtraDelete(w, n)
					}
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
			if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
				t.Fatalf("waits = %v; want %v", got, wantWaits)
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
				clk := installFakeDeleteClock(t)
				f := &dbDelFake{
					onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
						if n > tc.wantDeletes {
							unexpectedExtraDelete(w, n)
							return
						}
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
				if got := clk.recordedWaits(); !reflect.DeepEqual(got, tc.wantWaits) {
					t.Fatalf("waits = %v; want %v", got, tc.wantWaits)
				}
				if got := clk.elapsed(); got != tc.wantElapsed {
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
				clk := installFakeDeleteClock(t)
				f := &dbDelFake{
					onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
						switch n {
						case 1:
							if tc.retryAfter != "" {
								w.Header().Set("Retry-After", tc.retryAfter)
							}
							w.WriteHeader(http.StatusConflict)
							_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":"retryable refusal"}`, tc.reason)
						case 2:
							w.WriteHeader(http.StatusNotFound)
							_, _ = w.Write([]byte(`{"message":"Managed Database not found"}`))
						default:
							unexpectedExtraDelete(w, n)
						}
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
				if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
					t.Fatalf("waits = %v; want %v", got, wantWaits)
				}
			})
		}
	}
}

func TestDatabaseDelete_Initial404PreservedAsError(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					if n != 1 {
						unexpectedExtraDelete(w, n)
						return
					}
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
			if got := clk.recordedWaits(); len(got) != 0 {
				t.Fatalf("waits = %v; want none", got)
			}
		})
	}
}

func TestDatabaseDelete_NonRetryableOnSecondAttempt(t *testing.T) {
	cases := []struct {
		name         string
		firstReason  string
		firstWait    time.Duration
		secondStatus int
		secondReason string
		secondMsg    string
	}{
		{
			name:         "public_ip_then_409_has_replicas",
			firstReason:  client.ReasonPublicIPOperationInFlight,
			firstWait:    30 * time.Second,
			secondStatus: http.StatusConflict,
			secondReason: "has_replicas",
			secondMsg:    "Delete read replicas before deleting the primary database.",
		},
		{
			name:         "refused_then_409_has_replicas",
			firstReason:  client.ReasonDatabaseDeleteRefused,
			firstWait:    15 * time.Second,
			secondStatus: http.StatusConflict,
			secondReason: "has_replicas",
			secondMsg:    "Replica appeared before delete succeeded.",
		},
		{
			name:         "public_ip_then_500",
			firstReason:  client.ReasonPublicIPOperationInFlight,
			firstWait:    30 * time.Second,
			secondStatus: http.StatusInternalServerError,
			secondReason: "",
			secondMsg:    "Upstream panel failure on second attempt.",
		},
		{
			name:         "refused_then_500",
			firstReason:  client.ReasonDatabaseDeleteRefused,
			firstWait:    15 * time.Second,
			secondStatus: http.StatusInternalServerError,
			secondReason: "",
			secondMsg:    "Host daemon crashed on second attempt.",
		},
	}

	for _, target := range allDBDeleteTargets {
		for _, tc := range cases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				clk := installFakeDeleteClock(t)
				const firstMsg = "temporary refusal on attempt 1"
				f := &dbDelFake{
					onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
						switch n {
						case 1:
							w.WriteHeader(http.StatusConflict)
							_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":%q}`, tc.firstReason, firstMsg)
						case 2:
							w.WriteHeader(tc.secondStatus)
							if tc.secondReason != "" {
								_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":%q}`, tc.secondReason, tc.secondMsg)
							} else {
								_, _ = fmt.Fprintf(w, `{"success":false,"message":%q}`, tc.secondMsg)
							}
						default:
							unexpectedExtraDelete(w, n)
						}
					},
					showReply: func(int32) (int, string) {
						return http.StatusOK, dbDestroyingShow
					},
				}

				resp := target.invokeDelete(t, context.Background(), f, "")
				if !resp.Diagnostics.HasError() {
					t.Fatal("expected error diagnostic on non-retryable second attempt, got none")
				}
				detail := resp.Diagnostics.Errors()[0].Detail()
				if !strings.Contains(detail, tc.secondMsg) {
					t.Errorf("diagnostic detail %q missing second attempt message %q", detail, tc.secondMsg)
				}
				if tc.secondReason != "" {
					wantReason := "(reason: " + tc.secondReason + ")"
					if !strings.Contains(detail, wantReason) {
						t.Errorf("diagnostic detail %q missing %q", detail, wantReason)
					}
				}
				if strings.Contains(detail, firstMsg) {
					t.Errorf("diagnostic detail %q leaked first attempt message %q", detail, firstMsg)
				}
				if got := atomic.LoadInt32(&f.deletes); got != 2 {
					t.Fatalf("deletes = %d; want 2", got)
				}
				if got := atomic.LoadInt32(&f.shows); got != 0 {
					t.Fatalf("shows = %d; want 0", got)
				}
				wantWaits := []time.Duration{tc.firstWait}
				if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
					t.Fatalf("waits = %v; want %v", got, wantWaits)
				}
			})
		}
	}
}

func TestDatabaseDelete_ContextCancelDuringWaitStopsImmediately(t *testing.T) {
	cases := []struct {
		name       string
		reason     string
		retryAfter string
		requestID  string
		wantWait   time.Duration
		message    string
	}{
		{
			name:       "public_ip_operation_in_flight",
			reason:     client.ReasonPublicIPOperationInFlight,
			retryAfter: "120",
			requestID:  "req-ip-cancel-1",
			wantWait:   120 * time.Second,
			message:    "public IP detach running on node",
		},
		{
			name:     "database_delete_refused",
			reason:   client.ReasonDatabaseDeleteRefused,
			wantWait: 15 * time.Second,
			message:  "host refused database delete while busy",
		},
	}

	for _, target := range allDBDeleteTargets {
		for _, tc := range cases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				// Deliberately leave databaseDeleteSleep nil so the real time.NewTimer
				// + ctx.Done() path is exercised, canceling deterministically once
				// the timer is armed.
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				var gotWait time.Duration
				databaseDeleteWaitStart = func(d time.Duration) {
					gotWait = d
					cancel()
				}
				t.Cleanup(func() { databaseDeleteWaitStart = nil })

				f := &dbDelFake{
					onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
						if n != 1 {
							unexpectedExtraDelete(w, n)
							return
						}
						if tc.retryAfter != "" {
							w.Header().Set("Retry-After", tc.retryAfter)
						}
						if tc.requestID != "" {
							w.Header().Set("X-Request-Id", tc.requestID)
						}
						w.WriteHeader(http.StatusConflict)
						_, _ = fmt.Fprintf(w, `{"success":false,"reason":%q,"message":%q}`, tc.reason, tc.message)
					},
					showReply: func(int32) (int, string) {
						return http.StatusOK, dbDestroyingShow
					},
				}

				start := time.Now()
				resp := target.invokeDelete(t, ctx, f, "")
				elapsed := time.Since(start)

				if elapsed > time.Second {
					t.Fatalf("Delete took %v after cancel; must stop immediately", elapsed)
				}
				if gotWait != tc.wantWait {
					t.Fatalf("armed wait = %v; want %v", gotWait, tc.wantWait)
				}
				if !resp.Diagnostics.HasError() {
					t.Fatal("expected context cancellation diagnostic, got none")
				}
				detail := resp.Diagnostics.Errors()[0].Detail()
				for _, want := range []string{context.Canceled.Error(), tc.message, "(reason: " + tc.reason + ")"} {
					if !strings.Contains(detail, want) {
						t.Errorf("diagnostic detail %q missing %q", detail, want)
					}
				}
				if tc.requestID != "" {
					wantReq := "(request_id=" + tc.requestID + ")"
					if !strings.Contains(detail, wantReq) {
						t.Errorf("diagnostic detail %q missing %q", detail, wantReq)
					}
				} else if strings.Contains(detail, "request_id=") {
					t.Errorf("diagnostic detail %q unexpectedly included request_id=", detail)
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
				clk := installFakeDeleteClock(t)
				f := &dbDelFake{
					onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
						if n != 1 {
							unexpectedExtraDelete(w, n)
							return
						}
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
				if got := clk.recordedWaits(); len(got) != 0 {
					t.Fatalf("waits = %v; want zero waits", got)
				}
			})
		}
	}
}

func TestDatabaseDelete_PollUsesRemainingTimeoutBudget(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					switch n {
					case 1:
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"reason":"database_delete_refused","message":"Host busy"}`))
					case 2:
						dbDelOK(w)
					default:
						unexpectedExtraDelete(w, n)
					}
				},
				showReply: func(int32) (int, string) {
					return http.StatusOK, dbDestroyingShow
				},
			}

			// 15s consumed by the retry wait leaves ~200ms for GET polling.
			// If Delete passed the full 15.2s timeout to waiter.WaitFor, this
			// would exceed the 2s real-wall assertion.
			start := time.Now()
			resp := target.invokeDelete(t, context.Background(), f, "15200ms")
			wall := time.Since(start)

			if !resp.Diagnostics.HasError() {
				t.Fatal("expected poll timeout error when GET stays destroying, got none")
			}
			if wall > 2*time.Second {
				t.Fatalf("poll took %v wall time; expected ~200ms remaining budget (not full 15.2s)", wall)
			}
			if got := atomic.LoadInt32(&f.deletes); got != 2 {
				t.Fatalf("deletes = %d; want 2", got)
			}
			if got := atomic.LoadInt32(&f.shows); got < 1 {
				t.Fatalf("shows = %d; want at least 1 poll", got)
			}
			wantWaits := []time.Duration{15 * time.Second}
			if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
				t.Fatalf("waits = %v; want %v", got, wantWaits)
			}
		})
	}
}

func TestDatabaseDelete_NonPositiveRemainingPollTimeoutClampsToOneNanosecond(t *testing.T) {
	for _, target := range allDBDeleteTargets {
		t.Run(target.name, func(t *testing.T) {
			clk := installFakeDeleteClock(t)
			f := &dbDelFake{
				onDelete: func(n int32, w http.ResponseWriter, _ []byte) {
					if n != 1 {
						unexpectedExtraDelete(w, n)
						return
					}
					// Simulate a slow DELETE that answered 200 after the delete
					// deadline already passed so remaining <= 0.
					clk.advance(3 * time.Minute)
					dbDelOK(w)
				},
				showReply: func(int32) (int, string) {
					return http.StatusOK, dbDestroyingShow
				},
			}

			// Guard the parent ctx so a broken clamp (passing <= 0 to waiter.WaitFor,
			// which disables the waiter timeout) fails via context.DeadlineExceeded
			// with many polls rather than hanging the whole test run.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			start := time.Now()
			resp := target.invokeDelete(t, ctx, f, "2m")
			wall := time.Since(start)

			if !resp.Diagnostics.HasError() {
				t.Fatal("expected poll timeout error when remaining <= 0 and GET returns destroying")
			}
			if wall > time.Second {
				t.Fatalf("poll took %v; remaining <= 0 must clamp to 1ns instead of disabling waiter timeout", wall)
			}
			if got := atomic.LoadInt32(&f.deletes); got != 1 {
				t.Fatalf("deletes = %d; want 1", got)
			}
			if got := atomic.LoadInt32(&f.shows); got != 1 {
				t.Fatalf("shows = %d; want exactly 1 immediate poll before deadline expiry", got)
			}
		})
	}
}

func TestDeleteDatabaseWithRetry_ReturnsRemainingPollBudget(t *testing.T) {
	clk := installFakeDeleteClock(t)
	attempts := 0
	alreadyGone, remaining, err := deleteDatabaseWithRetry(context.Background(), 60*time.Second, func() error {
		attempts++
		switch attempts {
		case 1:
			return &client.APIError{
				Status:  http.StatusConflict,
				Reason:  client.ReasonDatabaseDeleteRefused,
				Message: "host busy",
			}
		case 2:
			return nil
		default:
			return errors.New("unexpected extra delete call")
		}
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if alreadyGone {
		t.Fatal("alreadyGone = true; want false")
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d; want 2", attempts)
	}
	if remaining != 45*time.Second {
		t.Fatalf("remaining = %v; want 45s", remaining)
	}
	wantWaits := []time.Duration{15 * time.Second}
	if got := clk.recordedWaits(); !reflect.DeepEqual(got, wantWaits) {
		t.Fatalf("waits = %v; want %v", got, wantWaits)
	}
}

func TestDeleteDatabaseWithRetry_RealSleepCancelsImmediately(t *testing.T) {
	cases := []struct {
		name       string
		reason     string
		retryAfter time.Duration
		requestID  string
		wantWait   time.Duration
		message    string
	}{
		{
			name:       "public_ip_operation_in_flight_with_request_id",
			reason:     client.ReasonPublicIPOperationInFlight,
			retryAfter: 120 * time.Second,
			requestID:  "req-cancel-123",
			wantWait:   120 * time.Second,
			message:    "public IP operation in flight",
		},
		{
			name:     "database_delete_refused_without_request_id",
			reason:   client.ReasonDatabaseDeleteRefused,
			wantWait: 15 * time.Second,
			message:  "host refused delete",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Real sleepDatabaseDelete (databaseDeleteSleep == nil), canceling
			// deterministically when the wait timer starts.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var gotWait time.Duration
			databaseDeleteWaitStart = func(d time.Duration) {
				gotWait = d
				cancel()
			}
			t.Cleanup(func() { databaseDeleteWaitStart = nil })

			attempts := 0
			start := time.Now()
			alreadyGone, _, err := deleteDatabaseWithRetry(ctx, 5*time.Minute, func() error {
				attempts++
				if attempts > 1 {
					return errors.New("unexpected extra delete call after cancel")
				}
				return &client.APIError{
					Status:     http.StatusConflict,
					Reason:     tc.reason,
					Message:    tc.message,
					RetryAfter: tc.retryAfter,
					RequestID:  tc.requestID,
				}
			})
			elapsed := time.Since(start)

			if elapsed > time.Second {
				t.Fatalf("deleteDatabaseWithRetry took %v after cancel; want prompt return", elapsed)
			}
			if gotWait != tc.wantWait {
				t.Fatalf("armed wait = %v; want %v", gotWait, tc.wantWait)
			}
			if alreadyGone {
				t.Fatal("alreadyGone = true; want false")
			}
			if attempts != 1 {
				t.Fatalf("attempts = %d; want 1", attempts)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v; want errors.Is(err, context.Canceled)", err)
			}
			for _, want := range []string{tc.message, "(reason: " + tc.reason + ")"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q; missing %q", err.Error(), want)
				}
			}
			if tc.requestID != "" {
				wantReq := "(request_id=" + tc.requestID + ")"
				if !strings.Contains(err.Error(), wantReq) {
					t.Errorf("err = %q; missing %q", err.Error(), wantReq)
				}
			} else if strings.Contains(err.Error(), "request_id=") {
				t.Errorf("err = %q; unexpectedly included request_id=", err.Error())
			}
		})
	}
}

func TestDeleteDatabaseWithRetry_LogsInfoPerWaitWithReasonAndDuration(t *testing.T) {
	clk := installFakeDeleteClock(t)
	var logBuf bytes.Buffer
	ctx := tflogtest.RootLogger(context.Background(), &logBuf)

	attempts := 0
	alreadyGone, _, err := deleteDatabaseWithRetry(ctx, 5*time.Minute, func() error {
		attempts++
		switch attempts {
		case 1:
			return &client.APIError{
				Status:     http.StatusConflict,
				Reason:     client.ReasonPublicIPOperationInFlight,
				Message:    "IP op in flight",
				RetryAfter: 45 * time.Second,
			}
		case 2:
			return &client.APIError{
				Status:  http.StatusConflict,
				Reason:  client.ReasonDatabaseDeleteRefused,
				Message: "host busy",
			}
		case 3:
			return nil
		default:
			return errors.New("unexpected extra delete call")
		}
	})
	if err != nil || alreadyGone {
		t.Fatalf("alreadyGone=%v err=%v; want false, nil", alreadyGone, err)
	}
	if got := clk.recordedWaits(); !reflect.DeepEqual(got, []time.Duration{45 * time.Second, 15 * time.Second}) {
		t.Fatalf("waits = %v; want [45s 15s]", got)
	}

	entries, decErr := tflogtest.MultilineJSONDecode(&logBuf)
	if decErr != nil {
		t.Fatalf("decoding tflog output: %v (raw: %s)", decErr, logBuf.String())
	}
	if len(entries) != 2 {
		t.Fatalf("log entries = %d; want exactly 2 (one per wait): %+v", len(entries), entries)
	}
	wantEntries := []struct {
		reason string
		wait   string
	}{
		{reason: client.ReasonPublicIPOperationInFlight, wait: "45s"},
		{reason: client.ReasonDatabaseDeleteRefused, wait: "15s"},
	}
	for i, want := range wantEntries {
		if entries[i]["@level"] != "info" {
			t.Errorf("entry[%d] @level = %v; want info", i, entries[i]["@level"])
		}
		if entries[i]["reason"] != want.reason {
			t.Errorf("entry[%d] reason = %v; want %q", i, entries[i]["reason"], want.reason)
		}
		if entries[i]["wait"] != want.wait {
			t.Errorf("entry[%d] wait = %v; want %q", i, entries[i]["wait"], want.wait)
		}
	}
}

func TestDeleteDatabaseWithRetry_ZeroTimeoutFallsBackToDefaultDeleteTimeout(t *testing.T) {
	clk := installFakeDeleteClock(t)
	attempts := 0
	const wantAttempts = 15 // 30m default / 2m wait = 14 waits + final attempt at 28m
	alreadyGone, _, err := deleteDatabaseWithRetry(context.Background(), 0, func() error {
		attempts++
		if attempts > wantAttempts {
			return errors.New("unexpected extra delete call past defaultDeleteTimeout")
		}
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
	// With defaultDeleteTimeout (30m) and 120s waits:
	// 14 waits advance T from 0m to 28m; on attempt 15, 28m+2m == 30m hits deadline and stops.
	if attempts != wantAttempts {
		t.Fatalf("attempts = %d; want %d", attempts, wantAttempts)
	}
	waits := clk.recordedWaits()
	if len(waits) != wantAttempts-1 {
		t.Fatalf("len(waits) = %d; want %d", len(waits), wantAttempts-1)
	}
	for i, w := range waits {
		if w != 120*time.Second {
			t.Fatalf("waits[%d] = %v; want 120s", i, w)
		}
	}
	if got := clk.elapsed(); got != 28*time.Minute {
		t.Fatalf("elapsed = %v; want 28m", got)
	}
}

func TestDatabaseDelete_SchemaDocumentsTimeoutsDeletePublicIPGuidance(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  resource.Resource
	}{
		{"iaas_managed_database", NewManagedDatabaseResource()},
		{"iaas_db_replica", NewDBReplicaResource()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sresp resource.SchemaResponse
			tc.res.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
			blk, ok := sresp.Schema.Blocks["timeouts"].(schema.SingleNestedBlock)
			if !ok {
				t.Fatalf("timeouts block missing or unexpected type %T", sresp.Schema.Blocks["timeouts"])
			}
			delAttr, ok := blk.Attributes["delete"].(schema.StringAttribute)
			if !ok {
				t.Fatalf("timeouts.delete attribute missing or unexpected type %T", blk.Attributes["delete"])
			}
			for _, want := range []string{
				"https://pkg.go.dev/time#ParseDuration",
				`"s" (seconds), "m" (minutes), "h" (hours)`,
				"only applicable if changes are saved into state before the destroy operation occurs",
				"30m",
				"2m",
				"public_ip_operation_in_flight",
				"Retry-After: 120",
			} {
				if !strings.Contains(delAttr.Description, want) {
					t.Errorf("timeouts.delete description %q missing %q", delAttr.Description, want)
				}
			}
		})
	}
}
