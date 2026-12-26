package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// NOTE: like the other client tests, this uses net/http/httptest directly
// rather than internal/acctest (which would create an import cycle).
//
// The instance resource is the GOLDEN ASYNC resource: create is TWO-PHASE
// (phase 1 records the row synchronously and returns the id; phase 2 deploys the
// OS asynchronously and returns a task_id), readiness converges via a task
// poller, and DELETE converges by polling SHOW until 404. These client methods
// are the thin transport layer the resource composes.

// TestCreateCSInstance_Success verifies that CreateCSInstance:
//   - POSTs to /cloud-service/instances
//   - sends the prebuilt body the caller supplied (location_id, plan_id, …)
//   - returns the unwrapped instance object WITH its id (read from "instance").
//
// Phase 1 is SYNCHRONOUS and HTTP 200: the controller returns the full instance
// model (with id) under key "instance". There is NO task in phase 1.
func TestCreateCSInstance_Success(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK) // create returns 200, not 201
		_, _ = w.Write([]byte(`{"success":true,"message":"Instance record created","instance":{"id":"i1","display_name":"web-01","cpu_cores":2,"ram":2048}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	body := map[string]any{
		"location_id": "g1",
		"plan_id":     "p1",
	}
	obj, err := c.CreateCSInstance(context.Background(), body)
	if err != nil {
		t.Fatalf("CreateCSInstance returned error: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("method = %s; want POST", gotMethod)
	}
	if gotPath != "/api/cloud-service/instances" {
		t.Errorf("path = %s; want /api/cloud-service/instances", gotPath)
	}
	if obj["id"] != "i1" {
		t.Errorf("obj[id] = %v; want i1", obj["id"])
	}
	if gotBody["location_id"] != "g1" {
		t.Errorf("body[location_id] = %v; want g1", gotBody["location_id"])
	}
	if gotBody["plan_id"] != "p1" {
		t.Errorf("body[plan_id] = %v; want p1", gotBody["plan_id"])
	}
}

// TestCreateCSInstance_Failure verifies a 200 success:false response surfaces the
// API message as an error (C3 - e.g. plan_id not offered at location_id).
func TestCreateCSInstance_Failure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":false,"message":"plan is not offered at this location"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.CreateCSInstance(context.Background(), map[string]any{"location_id": "g1", "plan_id": "p1"})
	if err == nil {
		t.Fatal("CreateCSInstance: expected error for success:false, got nil")
	}
	if !contains(err.Error(), "plan is not offered at this location") {
		t.Errorf("error = %q; want it to contain the API message", err.Error())
	}
}

// TestDeployInstance_Success verifies phase 2: POST /instance/{id}/deploy returns
// 200 with a TOP-LEVEL task_id (no nested object). DeployInstance must return the
// bare envelope so the caller can read task_id.
func TestDeployInstance_Success(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"Deploy queued","task_id":"t1"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	body := map[string]any{
		"image_id": "img1",
		"ssh_keys": []string{"k1"},
	}
	obj, err := c.DeployInstance(context.Background(), "i1", body)
	if err != nil {
		t.Fatalf("DeployInstance returned error: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s; want POST", gotMethod)
	}
	if gotPath != "/api/instance/i1/deploy" {
		t.Errorf("path = %s; want /api/instance/i1/deploy", gotPath)
	}
	if obj["task_id"] != "t1" {
		t.Errorf("obj[task_id] = %v; want t1", obj["task_id"])
	}
	if gotBody["image_id"] != "img1" {
		t.Errorf("body[image_id] = %v; want img1", gotBody["image_id"])
	}
	// ssh_keys must travel as an array under the key "ssh_keys" (NOT ssh_key_id).
	keys, ok := gotBody["ssh_keys"].([]any)
	if !ok || len(keys) != 1 || keys[0] != "k1" {
		t.Errorf("body[ssh_keys] = %v; want [k1]", gotBody["ssh_keys"])
	}
}

// TestDeployInstance_Failure verifies a 200 success:false deploy surfaces the
// message as an error (e.g. image_id missing/invalid).
func TestDeployInstance_Failure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":false,"message":"image not found"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.DeployInstance(context.Background(), "i1", map[string]any{"image_id": "bad"})
	if err == nil {
		t.Fatal("DeployInstance: expected error for success:false, got nil")
	}
	if !contains(err.Error(), "image not found") {
		t.Errorf("error = %q; want it to contain the API message", err.Error())
	}
}

// TestGetInstance_Success verifies GET /instance/{id} returns the BARE instance
// model (no envelope, no success wrapper). GetInstance must return the top-level
// map unchanged.
func TestGetInstance_Success(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"i1","display_name":"web-01","cpu_cores":2,"ram":2048,"status":1,"deployed":1,"vnc_password":"secret","primary_public_ip":{"ip":"1.2.3.4"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	obj, err := c.GetInstance(context.Background(), "i1")
	if err != nil {
		t.Fatalf("GetInstance returned error: %v", err)
	}
	if gotPath != "/api/instance/i1" {
		t.Errorf("path = %s; want /api/instance/i1", gotPath)
	}
	if obj["id"] != "i1" {
		t.Errorf("obj[id] = %v; want i1", obj["id"])
	}
	if obj["vnc_password"] != "secret" {
		t.Errorf("obj[vnc_password] = %v; want secret", obj["vnc_password"])
	}
	// primary_public_ip is an appended nested object.
	ipObj, ok := obj["primary_public_ip"].(map[string]any)
	if !ok || ipObj["ip"] != "1.2.3.4" {
		t.Errorf("obj[primary_public_ip] = %v; want {ip:1.2.3.4}", obj["primary_public_ip"])
	}
}

// TestGetInstance_NotFound verifies a 404 is recognised by client.IsNotFound
// (used by both Read drift-handling and the DELETE convergence waiter).
func TestGetInstance_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not found."}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.GetInstance(context.Background(), "missing")
	if err == nil {
		t.Fatal("GetInstance: expected error for 404, got nil")
	}
	if !IsNotFound(err) {
		t.Errorf("IsNotFound = false; want true (err: %v)", err)
	}
}

// TestGetInstanceTask_Success verifies GET /instance/{id}/task/{taskId} unwraps
// the "task" object (carrying the authoritative status used by the create waiter).
func TestGetInstanceTask_Success(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"logs":[{"message":"booting"}],"task":{"id":"t1","status":"completed","progress":100}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	obj, err := c.GetInstanceTask(context.Background(), "i1", "t1")
	if err != nil {
		t.Fatalf("GetInstanceTask returned error: %v", err)
	}
	if gotPath != "/api/instance/i1/task/t1" {
		t.Errorf("path = %s; want /api/instance/i1/task/t1", gotPath)
	}
	if obj["status"] != "completed" {
		t.Errorf("obj[status] = %v; want completed", obj["status"])
	}
}

// TestDeleteCSInstance_Success verifies DELETE /cloud-service/instances/{id} with
// success:true returns no error (the slave finalizes the row asynchronously).
func TestDeleteCSInstance_Success(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"Instance deletion queued"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.DeleteCSInstance(context.Background(), "i1"); err != nil {
		t.Fatalf("DeleteCSInstance returned error: %v", err)
	}
	if gotMethod != http.MethodDelete {
		t.Errorf("method = %s; want DELETE", gotMethod)
	}
	if gotPath != "/api/cloud-service/instances/i1" {
		t.Errorf("path = %s; want /api/cloud-service/instances/i1", gotPath)
	}
}

// TestDeleteCSInstance_Failure verifies a 200 success:false delete surfaces the
// message as an error (e.g. protection_enabled).
func TestDeleteCSInstance_Failure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":false,"message":"protection is enabled on this instance"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	err := c.DeleteCSInstance(context.Background(), "i1")
	if err == nil {
		t.Fatal("DeleteCSInstance: expected error for success:false, got nil")
	}
	if !contains(err.Error(), "protection is enabled") {
		t.Errorf("error = %q; want it to contain the API message", err.Error())
	}
}

// TestUpdateInstance_Success verifies PATCH /instance/{id} sends only the changed
// metadata fields and returns the refreshed object.
func TestUpdateInstance_Success(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"Instance updated","instance":{"id":"i1","display_name":"renamed"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	obj, err := c.UpdateInstance(context.Background(), "i1", map[string]any{"display_name": "renamed"})
	if err != nil {
		t.Fatalf("UpdateInstance returned error: %v", err)
	}
	if gotMethod != http.MethodPatch {
		t.Errorf("method = %s; want PATCH", gotMethod)
	}
	if gotPath != "/api/instance/i1" {
		t.Errorf("path = %s; want /api/instance/i1", gotPath)
	}
	if gotBody["display_name"] != "renamed" {
		t.Errorf("body[display_name] = %v; want renamed", gotBody["display_name"])
	}
	if obj["display_name"] != "renamed" {
		t.Errorf("obj[display_name] = %v; want renamed", obj["display_name"])
	}
}

// TestRescueInstance_EnterSuccess verifies POST /instance/{id}/rescue with
// body {enable:true} returns the BARE envelope (no nested object key) so the
// caller can read the top-level task_id, per InstanceService::rescue() at
// Master 8eb77dcfe.
func TestRescueInstance_EnterSuccess(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"The instance is entering rescue mode.","task_id":"t1","rescue":{"active":true,"since":"2026-09-24T00:00:00.000000Z","username":"root","password":"aB3xQ9zK7mP2rL5t"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	obj, err := c.RescueInstance(context.Background(), "i1", true)
	if err != nil {
		t.Fatalf("RescueInstance returned error: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s; want POST", gotMethod)
	}
	if gotPath != "/api/instance/i1/rescue" {
		t.Errorf("path = %s; want /api/instance/i1/rescue", gotPath)
	}
	if gotBody["enable"] != true {
		t.Errorf("body[enable] = %v; want true", gotBody["enable"])
	}
	if obj["task_id"] != "t1" {
		t.Errorf("obj[task_id] = %v; want t1", obj["task_id"])
	}
	rescue, ok := obj["rescue"].(map[string]any)
	if !ok {
		t.Fatalf("obj[rescue] is not an object: %#v", obj["rescue"])
	}
	if rescue["active"] != true {
		t.Errorf("rescue[active] = %v; want true", rescue["active"])
	}
	if rescue["password"] != "aB3xQ9zK7mP2rL5t" {
		t.Errorf("rescue[password] = %v; want aB3xQ9zK7mP2rL5t", rescue["password"])
	}
}

// TestRescueInstance_ExitSendsEnableFalse verifies the exit call sends
// {enable:false} (as opposed to omitting the key or sending a string).
func TestRescueInstance_ExitSendsEnableFalse(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"message":"The instance is exiting rescue mode.","task_id":"t2","rescue":{"active":false,"since":null,"username":"root","password":null}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	obj, err := c.RescueInstance(context.Background(), "i1", false)
	if err != nil {
		t.Fatalf("RescueInstance returned error: %v", err)
	}
	if v, ok := gotBody["enable"]; !ok || v != false {
		t.Errorf("body[enable] = %v (present=%v); want false", v, ok)
	}
	rescue, _ := obj["rescue"].(map[string]any)
	if rescue["active"] != false {
		t.Errorf("rescue[active] = %v; want false", rescue["active"])
	}
	if rescue["password"] != nil {
		t.Errorf("rescue[password] = %v; want nil", rescue["password"])
	}
}

// TestRescueInstance_ConflictFailure verifies a 409 guard failure (e.g.
// already active, suspended, task running) surfaces as an error carrying the
// API message - InstanceService::rescue() returns the ConflictException's
// status code (409) rather than 200 for these cases, unlike most other
// instance write paths in this client.
func TestRescueInstance_ConflictFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"success":false,"message":"This instance is already in rescue mode."}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.RescueInstance(context.Background(), "i1", true)
	if err == nil {
		t.Fatal("RescueInstance: expected error for 409 conflict, got nil")
	}
	if !contains(err.Error(), "already in rescue mode") {
		t.Errorf("error = %q; want it to contain the API message", err.Error())
	}
}

// TestRescueInstance_EmptyID verifies the client-side guard against an empty id.
func TestRescueInstance_EmptyID(t *testing.T) {
	c := New("http://example.invalid/api", "tok", 10*time.Second, false)
	if _, err := c.RescueInstance(context.Background(), "", true); err == nil {
		t.Fatal("RescueInstance: expected error for empty id, got nil")
	}
}

// TestDeleteCSInstance_409DeleteInProgressIsAccepted: a repeated delete answers
// 409 reason delete_in_progress (nothing started); it is not an error.
func TestDeleteCSInstance_409DeleteInProgressIsAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"success":false,"reason":"delete_in_progress","message":"This instance is already being deleted."}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.DeleteCSInstance(context.Background(), "i1"); err != nil {
		t.Fatalf("delete_in_progress must be accepted, got %v", err)
	}
}

// TestDeleteCSInstance_OtherConflictsStayErrors: only delete_in_progress is accepted.
func TestDeleteCSInstance_OtherConflictsStayErrors(t *testing.T) {
	for _, body := range []string{
		`{"success":false,"reason":"public_ip_operation_in_flight","message":"x"}`,
		`{"success":false,"message":"no reason"}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(body))
		}))
		c := New(srv.URL+"/api", "tok", 10*time.Second, false)
		if err := c.DeleteCSInstance(context.Background(), "i1"); err == nil {
			t.Errorf("409 %s must stay an error", body)
		}
		srv.Close()
	}
}

func TestInstanceDeleteFailure(t *testing.T) {
	if InstanceDeleteFailure("i1", map[string]any{"delete_state": nil}) != nil ||
		InstanceDeleteFailure("i1", map[string]any{"delete_state": "deleting"}) != nil ||
		InstanceDeleteFailure("i1", map[string]any{}) != nil {
		t.Fatal("null, deleting and absent are not failures")
	}
	err := InstanceDeleteFailure("i1", map[string]any{"delete_state": "failed", "delete_error": "boom", "delete_attempts": float64(5)})
	var de *InstanceDeleteError
	if !errors.As(err, &de) || de.Message != "boom" || de.Attempts != 5 {
		t.Fatalf("got %v", err)
	}
	if e := InstanceDeleteFailure("i1", map[string]any{"delete_state": "failed"}); e == nil || !strings.Contains(e.Error(), "no reason") {
		t.Fatalf("missing delete_error still fails: %v", e)
	}
}

// 3397-CREATE-IDEM: CreateCSInstance carries an Idempotency-Key. A fresh key per
// call, the same key on a transport retry of one call, and a caller key is kept.
func TestCreateCSInstance_SendsIdempotencyKey(t *testing.T) {
	var keys []string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"success":false,"message":"slow down"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"instance":{"id":"i1"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	body := map[string]any{"location_id": "g1", "plan_id": "p1"}

	if _, err := c.CreateCSInstance(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("a retried attempt must reuse the same key, got %q", keys)
	}

	if _, err := c.CreateCSInstance(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	if keys[2] == "" || keys[2] == keys[0] {
		t.Fatalf("a new create call must use a new key, got %q", keys)
	}

	if _, err := c.CreateCSInstanceWithKey(context.Background(), body, "caller-key-1"); err != nil {
		t.Fatal(err)
	}
	if keys[3] != "caller-key-1" {
		t.Fatalf("a caller key must be sent as given, got %q", keys[3])
	}
}

// 3397 F2: a keyed create that times out is sent again with the SAME key, and the
// panel (modelled here by a handler that creates once per key) makes one instance.
func TestCreateCSInstance_TimeoutIsRetriedWithTheSameKeyAndCreatesOnce(t *testing.T) {
	var mu sync.Mutex
	creates := 0
	seen := map[string]bool{}
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		mu.Lock()
		keys = append(keys, key)
		first := !seen[key]
		if first {
			seen[key] = true
			creates++
		}
		mu.Unlock()
		if first {
			time.Sleep(300 * time.Millisecond) // the create committed, the answer comes after the client gave up
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"instance":{"id":"i1"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 100*time.Millisecond, false)
	c.retryBaseDelay = time.Millisecond
	obj, err := c.CreateCSInstance(context.Background(), map[string]any{"location_id": "g1", "plan_id": "p1"})
	if err != nil {
		t.Fatalf("a timed-out keyed create must be retried: %v", err)
	}
	if obj["id"] != "i1" {
		t.Fatalf("id = %v", obj["id"])
	}
	mu.Lock()
	defer mu.Unlock()
	if creates != 1 {
		t.Fatalf("one create expected, got %d (keys %q)", creates, keys)
	}
	if len(keys) < 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("the retry must reuse the key, got %q", keys)
	}
}

// 3397 F2: a transport error WITHOUT a key is still returned at once (unchanged).
func TestUnkeyedTransportErrorIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 50*time.Millisecond, false)
	c.retryBaseDelay = time.Millisecond
	if _, err := c.CreateVPC(context.Background(), map[string]any{"name": "x"}); err == nil {
		t.Fatal("expected a timeout error")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("an unkeyed request must not be retried on a transport error, got %d calls", got)
	}
}

// 3397 F2: 409 idempotency_in_progress is waited out with the same key and the
// replayed answer is returned; the wait is not limited by the busy attempt count.
func TestCreateCSInstance_InProgress409IsWaitedOutThenReplayed(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		n := len(keys)
		mu.Unlock()
		if n <= 7 { // more than the busy attempts (5)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"success":false,"reason":"idempotency_in_progress","message":"still running"}`))
			return
		}
		w.Header().Set("Idempotent-Replayed", "true")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"instance":{"id":"i1"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 5*time.Second, false)
	c.busyDefaultWait = time.Millisecond
	c.busyWaitCap = 2 * time.Millisecond
	obj, err := c.CreateCSInstance(context.Background(), map[string]any{"location_id": "g1", "plan_id": "p1"})
	if err != nil {
		t.Fatalf("an in-progress 409 must be waited out: %v", err)
	}
	if obj["id"] != "i1" {
		t.Fatalf("id = %v", obj["id"])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 8 {
		t.Fatalf("8 calls expected, got %d", len(keys))
	}
	for _, k := range keys {
		if k == "" || k != keys[0] {
			t.Fatalf("every call must carry the same key, got %q", keys)
		}
	}
}

// 3397 F2: the wait ends at inProgressTotalCap and the 409 reaches the caller.
func TestCreateCSInstance_InProgress409GivesUpAtTheCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"success":false,"reason":"idempotency_in_progress","message":"still running"}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 5*time.Second, false)
	c.busyDefaultWait = time.Millisecond
	c.busyWaitCap = time.Millisecond
	c.inProgressTotalCap = 20 * time.Millisecond
	if _, err := c.CreateCSInstance(context.Background(), map[string]any{"location_id": "g1", "plan_id": "p1"}); err == nil {
		t.Fatal("expected the 409 after the cap")
	}
}

// R2-1: SetInstanceFirmware posts to /instance/{id}/firmware/{firmware}, refuses a bad value before any call, and
// surfaces a refusal as an error.
func TestSetInstanceFirmware(t *testing.T) {
	var gotMethod, gotPath string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"success":true,"message":"Firmware set to uefi."}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":false,"reason":"firmware_unsupported_on_node","message":"UEFI cannot be selected yet."}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.SetInstanceFirmware(context.Background(), "i1", "uefi"); err != nil {
		t.Fatalf("SetInstanceFirmware: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/instance/i1/firmware/uefi" {
		t.Errorf("got %s %s", gotMethod, gotPath)
	}
	if err := c.SetInstanceFirmware(context.Background(), "i1", "coreboot"); err == nil {
		t.Error("a firmware other than bios or uefi must be refused before any call")
	}
	status = http.StatusConflict
	if err := c.SetInstanceFirmware(context.Background(), "i1", "uefi"); err == nil {
		t.Error("a refusal must be an error")
	}
}

// The panel's processing lock on an Idempotency-Key lasts 10 minutes: the default wait must outlast it.
func TestDefaultInProgressWaitOutlastsPanelLock(t *testing.T) {
	if c := New("http://x/api", "t", time.Second, false); c.inProgressTotalCap < 600*time.Second {
		t.Fatalf("inProgressTotalCap = %v; must exceed the panel's 600 s lock", c.inProgressTotalCap)
	}
}
