package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Desktop endpoints (Beta, task 356). Like the other client tests this file
// uses net/http/httptest directly rather than internal/acctest.MockServer
// (import cycle).

const desktopInstanceID = "11111111-1111-1111-1111-111111111111"

// ---------------------------------------------------------------------------
// GetInstanceDesktop
// ---------------------------------------------------------------------------

// TestGetInstanceDesktop_FullEnvelope verifies the GET returns the FULL
// envelope (desktop is nested, users and the account flags ride along) and
// hits the per-server desktop path.
func TestGetInstanceDesktop_FullEnvelope(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"company_code":"abcde-fghij","available":true,"can_manage":true,"account_left":null,` +
			`"users":[{"id":"u1","username":"anna","display_name":"Anna"}],` +
			`"desktop":{"state":"preparing","reachable":true,"notice":null,"busy":true,"mode":"managed","windows_username":null,"windows_domain":"","admin":false,"clipboard":"off","needs_reset":false,` +
			`"user":{"id":"u1","username":"anna","display_name":"Anna","totp":false,"can_edit":true},"session":null,"firewall":null}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	env, err := c.GetInstanceDesktop(context.Background(), desktopInstanceID)
	if err != nil {
		t.Fatalf("GetInstanceDesktop returned error: %v", err)
	}
	if gotMethod != http.MethodGet {
		t.Errorf("method = %s; want GET", gotMethod)
	}
	if gotPath != "/api/instance/"+desktopInstanceID+"/desktop" {
		t.Errorf("path = %s", gotPath)
	}
	desk, ok := env["desktop"].(map[string]any)
	if !ok {
		t.Fatalf("envelope has no desktop object: %v", env)
	}
	if desk["state"] != "preparing" || desk["mode"] != "managed" {
		t.Errorf("desktop = %v", desk)
	}
	if env["company_code"] != "abcde-fghij" {
		t.Errorf("company_code = %v", env["company_code"])
	}
}

// TestGetInstanceDesktop_NullDesktopIsNotAnError verifies a server with no
// desktop (desktop:null) is returned as-is, not as a decode error: a missing
// desktop is not a failure of the GET.
func TestGetInstanceDesktop_NullDesktopIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"company_code":null,"available":true,"can_manage":true,"account_left":null,"users":[],"desktop":null}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	env, err := c.GetInstanceDesktop(context.Background(), desktopInstanceID)
	if err != nil {
		t.Fatalf("desktop:null must not be an error, got: %v", err)
	}
	if env["desktop"] != nil {
		t.Errorf("desktop = %v; want nil", env["desktop"])
	}
}

// TestGetInstanceDesktop_NotFound verifies the 404 (feature off, unknown or
// foreign server) surfaces as an *APIError with reason not_found, recognised
// by IsNotFound.
func TestGetInstanceDesktop_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not found.","reason":"not_found"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.GetInstanceDesktop(context.Background(), desktopInstanceID)
	if err == nil {
		t.Fatal("expected a 404 error, got nil")
	}
	if !IsNotFound(err) {
		t.Errorf("IsNotFound = false for %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != "not_found" {
		t.Errorf("err = %v; want APIError reason not_found", err)
	}
}

// ---------------------------------------------------------------------------
// EnableInstanceDesktop
// ---------------------------------------------------------------------------

// TestEnableInstanceDesktop_PasswordOnce verifies the enable POST sends the
// body as built, and the envelope returns the ONE-TIME password (user=new) and
// the optional warning.
func TestEnableInstanceDesktop_PasswordOnce(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"password":"XXXX-XXXX-XXXX-XXXX","warning":"An existing Windows account replaced another desktop account."}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	env, err := c.EnableInstanceDesktop(context.Background(), desktopInstanceID, map[string]any{
		"mode": "managed", "user": "new", "username": "anna", "display_name": "Anna", "admin": true,
	})
	if err != nil {
		t.Fatalf("EnableInstanceDesktop returned error: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/instance/"+desktopInstanceID+"/desktop" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
	if gotBody["mode"] != "managed" || gotBody["user"] != "new" || gotBody["username"] != "anna" || gotBody["admin"] != true {
		t.Errorf("body = %v", gotBody)
	}
	if env["password"] != "XXXX-XXXX-XXXX-XXXX" {
		t.Errorf("password = %v; want the one-time password", env["password"])
	}
	if env["warning"] == nil {
		t.Errorf("warning missing: %v", env)
	}
}

// TestEnableInstanceDesktop_SentOnce verifies a 5xx is NOT replayed: the
// enable writes a row and may generate a one-time password, so the client
// sends it exactly once.
func TestEnableInstanceDesktop_SentOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"boom"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	c.retryBaseDelay = time.Millisecond
	if _, err := c.EnableInstanceDesktop(context.Background(), desktopInstanceID, map[string]any{"mode": "managed", "user": "new"}); err == nil {
		t.Fatal("expected the 500 to surface as an error")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("enable was sent %d times; want exactly 1 (no 5xx replay)", n)
	}
}

// TestEnableInstanceDesktop_AlreadyOn verifies the 409 not_allowed of an
// already-on desktop keeps its typed reason and message.
func TestEnableInstanceDesktop_AlreadyOn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"Desktop access is already on.","reason":"not_allowed"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.EnableInstanceDesktop(context.Background(), desktopInstanceID, map[string]any{"mode": "managed", "user": "new"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v; want *APIError", err)
	}
	if apiErr.Status != http.StatusConflict || apiErr.Reason != ReasonDesktopNotAllowed {
		t.Errorf("status = %d reason = %q", apiErr.Status, apiErr.Reason)
	}
	if !contains(apiErr.Message, "already on") {
		t.Errorf("message = %q", apiErr.Message)
	}
}

// TestEnableInstanceDesktop_NotAvailable verifies the 422 not_available (the
// server cannot have desktop access) keeps its typed reason.
func TestEnableInstanceDesktop_NotAvailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Desktop access is only available for Windows servers.","reason":"not_available"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.EnableInstanceDesktop(context.Background(), desktopInstanceID, map[string]any{"mode": "managed", "user": "new"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 422 || apiErr.Reason != ReasonDesktopNotAvailable {
		t.Fatalf("err = %v; want 422 not_available", err)
	}
}

// TestEnableInstanceDesktop_InvalidRequestFieldErrors verifies the 422
// invalid_request carries the field errors (errors.<field>).
func TestEnableInstanceDesktop_InvalidRequestFieldErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"The username has already been taken.","reason":"invalid_request","errors":{"username":["The username has already been taken."]}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	_, err := c.EnableInstanceDesktop(context.Background(), desktopInstanceID, map[string]any{"mode": "managed", "user": "new", "username": "anna"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != ReasonDesktopInvalidRequest {
		t.Fatalf("err = %v; want 422 invalid_request", err)
	}
	if msgs := apiErr.FieldErrors["username"]; len(msgs) != 1 || !contains(msgs[0], "already been taken") {
		t.Errorf("field errors = %v", apiErr.FieldErrors)
	}
}

// ---------------------------------------------------------------------------
// UpdateInstanceDesktop / DisableInstanceDesktop (204, no body)
// ---------------------------------------------------------------------------

// TestUpdateInstanceDesktop_204 verifies the PUT sends {clipboard} and a 204
// with an empty body is a success (not a JSON decode error).
func TestUpdateInstanceDesktop_204(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.UpdateInstanceDesktop(context.Background(), desktopInstanceID, map[string]any{"clipboard": "both"}); err != nil {
		t.Fatalf("UpdateInstanceDesktop on a 204 returned error: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/instance/"+desktopInstanceID+"/desktop" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
	if gotBody["clipboard"] != "both" {
		t.Errorf("body = %v", gotBody)
	}
}

// TestDisableInstanceDesktop_204 verifies the DELETE disable accepts the 204.
func TestDisableInstanceDesktop_204(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.DisableInstanceDesktop(context.Background(), desktopInstanceID); err != nil {
		t.Fatalf("DisableInstanceDesktop on a 204 returned error: %v", err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/instance/"+desktopInstanceID+"/desktop" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
}

// TestDisableInstanceDesktop_NoDesktop404 verifies a disable of a server with
// no desktop surfaces the 404 (IsNotFound), so a resource delete can treat it
// as already-gone.
func TestDisableInstanceDesktop_NoDesktop404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"This server has no desktop.","reason":"not_found"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	err := c.DisableInstanceDesktop(context.Background(), desktopInstanceID)
	if !IsNotFound(err) {
		t.Errorf("err = %v; want a 404 IsNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// RetryInstanceDesktop / EndInstanceDesktopSession
// ---------------------------------------------------------------------------

// TestRetryInstanceDesktop_ResetFlag verifies the retry POST body carries the
// reset flag and the 204 is a success.
func TestRetryInstanceDesktop_ResetFlag(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.RetryInstanceDesktop(context.Background(), desktopInstanceID, true); err != nil {
		t.Fatalf("RetryInstanceDesktop returned error: %v", err)
	}
	if gotPath != "/api/instance/"+desktopInstanceID+"/desktop/retry" {
		t.Errorf("path = %s", gotPath)
	}
	if gotBody["reset"] != true {
		t.Errorf("body = %v; want reset:true", gotBody)
	}
	// reset false is still sent explicitly (the contract's body is {reset}).
	if err := c.RetryInstanceDesktop(context.Background(), desktopInstanceID, false); err != nil {
		t.Fatalf("RetryInstanceDesktop(false) returned error: %v", err)
	}
	if gotBody["reset"] != false {
		t.Errorf("body = %v; want reset:false", gotBody)
	}
}

// TestRetryInstanceDesktop_Suspended409AndUnavailable503 verifies the typed
// refusals: 409 not_allowed (server suspended) and 503 not_available
// (automatic setup unavailable). The 503 is NOT replayed into success: the
// reason says retrying will not help for this server.
func TestRetryInstanceDesktop_Suspended409AndUnavailable503(t *testing.T) {
	cases := []struct {
		status int
		body   string
		reason string
	}{
		{http.StatusConflict, `{"message":"The server is suspended.","reason":"not_allowed"}`, ReasonDesktopNotAllowed},
		{http.StatusServiceUnavailable, `{"message":"Automatic desktop setup is not available for this server.","reason":"not_available"}`, ReasonDesktopNotAvailable},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		c := New(srv.URL+"/api", "tok", 10*time.Second, false)
		c.retryBaseDelay = time.Millisecond
		err := c.RetryInstanceDesktop(context.Background(), desktopInstanceID, false)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.Reason != tc.reason {
			t.Errorf("status %d: err = %v; want reason %s", tc.status, err, tc.reason)
		}
		srv.Close()
	}
}

// TestRetryInstanceDesktop_SentOnce verifies the retry POST is sent exactly
// once even on a 5xx (a replay could queue a second setup).
func TestRetryInstanceDesktop_SentOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"boom"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	c.retryBaseDelay = time.Millisecond
	if err := c.RetryInstanceDesktop(context.Background(), desktopInstanceID, false); err == nil {
		t.Fatal("expected the 500 to surface as an error")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("retry was sent %d times; want exactly 1", n)
	}
}

// TestEndInstanceDesktopSession_204 verifies the session DELETE path and the
// 204 success.
func TestEndInstanceDesktopSession_204(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.EndInstanceDesktopSession(context.Background(), desktopInstanceID); err != nil {
		t.Fatalf("EndInstanceDesktopSession returned error: %v", err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/instance/"+desktopInstanceID+"/desktop/session" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
}

// ---------------------------------------------------------------------------
// CreateInstanceDesktopPassword / SetInstanceDesktopUser
// ---------------------------------------------------------------------------

// TestCreateInstanceDesktopPassword verifies the password POST returns the
// one-time password envelope.
func TestCreateInstanceDesktopPassword(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"password":"XXXX-XXXX-XXXX-XXXX"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	env, err := c.CreateInstanceDesktopPassword(context.Background(), desktopInstanceID)
	if err != nil {
		t.Fatalf("CreateInstanceDesktopPassword returned error: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/instance/"+desktopInstanceID+"/desktop/password" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
	if env["password"] != "XXXX-XXXX-XXXX-XXXX" {
		t.Errorf("password = %v", env["password"])
	}
}

// TestCreateInstanceDesktopPassword_NotPersisted503 verifies the 503
// not_available (the password did not persist) keeps its typed reason and is
// not replayed into a second generation.
func TestCreateInstanceDesktopPassword_NotPersisted503(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"message":"The password could not be saved.","reason":"not_available"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	c.retryBaseDelay = time.Millisecond
	_, err := c.CreateInstanceDesktopPassword(context.Background(), desktopInstanceID)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.Reason != ReasonDesktopNotAvailable {
		t.Fatalf("err = %v; want 503 not_available", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("password POST was sent %d times; want exactly 1", n)
	}
}

// TestSetInstanceDesktopUser_NewAndSame verifies the set-user PUT body and
// that the one-time password is present only when user="new" (the same user
// returns success with no password).
func TestSetInstanceDesktopUser_NewAndSame(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	var withPassword atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		if withPassword.Load() {
			_, _ = w.Write([]byte(`{"success":true,"password":"XXXX-XXXX-XXXX-XXXX"}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)

	withPassword.Store(true)
	env, err := c.SetInstanceDesktopUser(context.Background(), desktopInstanceID, map[string]any{"user": "new", "username": "bob", "display_name": "Bob"})
	if err != nil {
		t.Fatalf("SetInstanceDesktopUser(new) returned error: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/instance/"+desktopInstanceID+"/desktop/user" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
	if gotBody["user"] != "new" || gotBody["username"] != "bob" {
		t.Errorf("body = %v", gotBody)
	}
	if env["password"] != "XXXX-XXXX-XXXX-XXXX" {
		t.Errorf("password = %v; want the one-time password for user=new", env["password"])
	}

	withPassword.Store(false)
	env, err = c.SetInstanceDesktopUser(context.Background(), desktopInstanceID, map[string]any{"user": "u1"})
	if err != nil {
		t.Fatalf("SetInstanceDesktopUser(same) returned error: %v", err)
	}
	if _, ok := env["password"]; ok {
		t.Errorf("the same user must return no password: %v", env)
	}
}

// ---------------------------------------------------------------------------
// List endpoints (paged, meta envelope)
// ---------------------------------------------------------------------------

// desktopListMux serves a two-page list whose paginator fields live in "meta",
// so the walk must follow meta.current_page/meta.last_page.
func desktopListMux(path, row string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api"+path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		page := r.URL.Query().Get("page")
		w.WriteHeader(http.StatusOK)
		if page == "2" {
			_, _ = w.Write([]byte(`{"success":true,"data":[` + row + `],"meta":{"current_page":2,"last_page":2,"per_page":15,"total":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":[` + row + `],"meta":{"current_page":1,"last_page":2,"per_page":15,"total":2}}`))
	}))
}

// TestListDesktops_QueryAndPaging verifies the filter parameters reach the
// query string and both meta-paginator pages are walked.
func TestListDesktops_QueryAndPaging(t *testing.T) {
	var gotQuery atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery.Store(r.URL.RawQuery)
		page := r.URL.Query().Get("page")
		w.WriteHeader(http.StatusOK)
		if page == "2" {
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"d2","instance_id":"i2","name":"Dev PC","hostname":"dev-pc","state":"preparing","reachable":false,"in_use":false,"user":null,"last_connected_at":null}],"meta":{"current_page":2,"last_page":2,"per_page":15,"total":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"d1","instance_id":"i1","name":"Office PC","hostname":"office-pc","state":"ready","reachable":true,"in_use":false,"user":"anna","last_connected_at":"2026-12-26T10:00:00+00:00"}],"meta":{"current_page":1,"last_page":2,"per_page":15,"total":2}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	rows, err := c.ListDesktops(context.Background(), DesktopListQuery{
		Search: "office", State: "ready", DesktopUserID: "u1", ProjectID: "unassigned",
	})
	if err != nil {
		t.Fatalf("ListDesktops returned error: %v", err)
	}
	if len(rows) != 2 || rows[0]["id"] != "d1" || rows[1]["id"] != "d2" {
		t.Errorf("rows = %v; want both pages", rows)
	}
	q := gotQuery.Load().(string)
	for _, want := range []string{"search=office", "state=ready", "desktop_user_id=u1", "project_id=unassigned"} {
		if !contains(q, want) {
			t.Errorf("first-page query %q missing %q", q, want)
		}
	}
}

// TestListDesktops_FeatureOff404 verifies the list 404 (feature off) surfaces
// as an IsNotFound error.
func TestListDesktops_FeatureOff404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not found.","reason":"not_found"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if _, err := c.ListDesktops(context.Background(), DesktopListQuery{}); !IsNotFound(err) {
		t.Errorf("err = %v; want a 404", err)
	}
}

// TestListDesktopUsers_QueryAndPaging verifies the desktop-user list filters
// and the meta-paginator walk.
func TestListDesktopUsers_QueryAndPaging(t *testing.T) {
	var gotQuery atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery.Store(r.URL.RawQuery)
		page := r.URL.Query().Get("page")
		w.WriteHeader(http.StatusOK)
		if page == "2" {
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"u2","username":"bob","display_name":"Bob","desktops":0,"last_login_at":null,"totp":false,"enabled":true,"can_manage":true}],"meta":{"current_page":2,"last_page":2,"per_page":15,"total":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"u1","username":"anna","display_name":"Anna","desktops":1,"last_login_at":"2026-12-26T10:00:00+00:00","totp":true,"enabled":true,"can_manage":true}],"meta":{"current_page":1,"last_page":2,"per_page":15,"total":2}}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	rows, err := c.ListDesktopUsers(context.Background(), DesktopUserListQuery{Search: "an", Status: "enabled", Totp: "on"})
	if err != nil {
		t.Fatalf("ListDesktopUsers returned error: %v", err)
	}
	if len(rows) != 2 || rows[0]["username"] != "anna" || rows[1]["username"] != "bob" {
		t.Errorf("rows = %v; want both pages", rows)
	}
	q := gotQuery.Load().(string)
	for _, want := range []string{"search=an", "status=enabled", "totp=on"} {
		if !contains(q, want) {
			t.Errorf("first-page query %q missing %q", q, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Desktop-user actions
// ---------------------------------------------------------------------------

// TestSetDesktopUserStatus verifies the status PUT body and the 204 success.
func TestSetDesktopUserStatus(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.SetDesktopUserStatus(context.Background(), "u1", false); err != nil {
		t.Fatalf("SetDesktopUserStatus returned error: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/desktop-users/u1/status" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
	if gotBody["enabled"] != false {
		t.Errorf("body = %v; want enabled:false", gotBody)
	}
}

// TestDeleteDesktopUser_StillOpens409 verifies the 409 not_allowed of a user
// who still opens desktops keeps the panel's sentence (it names the servers).
func TestDeleteDesktopUser_StillOpens409(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"This desktop user still opens: Office PC. Give those desktops to another user or turn desktop access off first.","reason":"not_allowed"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	err := c.DeleteDesktopUser(context.Background(), "u1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Reason != ReasonDesktopNotAllowed {
		t.Fatalf("err = %v; want 409 not_allowed", err)
	}
	if !contains(apiErr.Message, "still opens") {
		t.Errorf("message = %q", apiErr.Message)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/desktop-users/u1" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
}

// TestDeleteDesktopUser_204 verifies the plain delete success.
func TestDeleteDesktopUser_204(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if err := c.DeleteDesktopUser(context.Background(), "u1"); err != nil {
		t.Fatalf("DeleteDesktopUser on a 204 returned error: %v", err)
	}
}

// TestCreateDesktopUserPassword verifies the one-time password envelope of the
// per-user password POST.
func TestCreateDesktopUserPassword(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"password":"XXXX-XXXX-XXXX-XXXX"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	env, err := c.CreateDesktopUserPassword(context.Background(), "u1")
	if err != nil {
		t.Fatalf("CreateDesktopUserPassword returned error: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/desktop-users/u1/password" {
		t.Errorf("%s %s", gotMethod, gotPath)
	}
	if env["password"] != "XXXX-XXXX-XXXX-XXXX" {
		t.Errorf("password = %v", env["password"])
	}
}

// TestDesktopUserAction_Forbidden403 verifies the 403 not_allowed (the acting
// member cannot manage every server the user opens) keeps its typed reason.
func TestDesktopUserAction_Forbidden403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You may not manage every server this desktop user opens.","reason":"not_allowed"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	err := c.SetDesktopUserStatus(context.Background(), "u1", true)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 403 || apiErr.Reason != ReasonDesktopNotAllowed {
		t.Fatalf("err = %v; want 403 not_allowed", err)
	}
}
