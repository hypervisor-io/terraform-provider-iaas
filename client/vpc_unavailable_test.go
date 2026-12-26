package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func vpcRefusalServer(t *testing.T, reason string, retryAfter string, okAfter int32, calls *int32, stamps *[]time.Time) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(calls, 1)
		*stamps = append(*stamps, time.Now())
		w.Header().Set("Content-Type", "application/json")
		if okAfter > 0 && n > okAfter {
			_, _ = w.Write([]byte(`{"success":true,"vpc":{"id":"v1"}}`))
			return
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"success":false,"reason":"` + reason + `","message":"x"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// vpc_network_unavailable is a lasting refusal: one request, no replay.
func TestVpcNetworkUnavailableIsNotReplayed(t *testing.T) {
	var calls int32
	var stamps []time.Time
	srv := vpcRefusalServer(t, ReasonVpcNetworkUnavailable, "", 0, &calls, &stamps)
	c := fastBusyClient(srv.URL)
	if _, err := c.CreateVPC(context.Background(), map[string]any{"name": "x"}); err == nil {
		t.Fatal("want an error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (no replay)", got)
	}
}

// vpc_sdn_sync_failed is replayed (bounded) and waits at least Retry-After (capped by busyWaitCap).
func TestVpcSdnSyncFailedIsReplayedWithRetryAfter(t *testing.T) {
	var calls int32
	var stamps []time.Time
	srv := vpcRefusalServer(t, ReasonVpcSdnSyncFailed, "1", 2, &calls, &stamps)
	c := fastBusyClient(srv.URL)
	c.busyWaitCap = 40 * time.Millisecond
	if _, err := c.CreateVPC(context.Background(), map[string]any{"name": "x"}); err != nil {
		t.Fatalf("want success after two refusals: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
	if gap := stamps[1].Sub(stamps[0]); gap < 35*time.Millisecond {
		t.Errorf("replay after %v, want about the capped Retry-After (40ms)", gap)
	}
}

// A permanent 503 stays bounded at maxRetryAttempts.
func TestVpcSdnSyncFailedReplayIsBounded(t *testing.T) {
	var calls int32
	var stamps []time.Time
	srv := vpcRefusalServer(t, ReasonVpcSdnSyncFailed, "1", 0, &calls, &stamps)
	c := fastBusyClient(srv.URL)
	c.busyWaitCap = 5 * time.Millisecond
	if _, err := c.CreateVPC(context.Background(), map[string]any{"name": "x"}); err == nil {
		t.Fatal("want an error")
	}
	if got := atomic.LoadInt32(&calls); got != maxRetryAttempts {
		t.Errorf("calls = %d, want %d", got, maxRetryAttempts)
	}
}
