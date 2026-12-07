package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// responseError - unit tests (no HTTP server needed)
// ---------------------------------------------------------------------------

// TestResponseError_422_FieldErrors verifies that a 422 response with the
// Laravel validation shape is parsed into FieldErrors.
func TestResponseError_422_FieldErrors(t *testing.T) {
	body := []byte(`{"message":"Validation failed","errors":{"name":["The name field is required."],"label":["Too short.","Must be unique."]}}`)
	resp := &http.Response{
		StatusCode: http.StatusUnprocessableEntity,
		Header:     http.Header{},
	}

	err := responseError(resp, body)
	if err == nil {
		t.Fatal("responseError: expected non-nil error for 422, got nil")
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("responseError: expected *APIError; got %T", err)
	}

	if apiErr.Status != 422 {
		t.Errorf("Status = %d; want 422", apiErr.Status)
	}
	if apiErr.Message != "Validation failed" {
		t.Errorf("Message = %q; want %q", apiErr.Message, "Validation failed")
	}
	if len(apiErr.FieldErrors) == 0 {
		t.Fatal("FieldErrors is empty; expected populated map")
	}
	nameErrs, ok := apiErr.FieldErrors["name"]
	if !ok {
		t.Fatalf("FieldErrors[\"name\"] missing; got keys: %v", apiErr.FieldErrors)
	}
	if len(nameErrs) != 1 || nameErrs[0] != "The name field is required." {
		t.Errorf("FieldErrors[\"name\"] = %v; want [\"The name field is required.\"]", nameErrs)
	}
	labelErrs, ok := apiErr.FieldErrors["label"]
	if !ok {
		t.Fatal("FieldErrors[\"label\"] missing")
	}
	if len(labelErrs) != 2 {
		t.Errorf("FieldErrors[\"label\"] = %v; want 2 entries", labelErrs)
	}
}

// TestResponseError_401_Hint verifies that a 401 response produces an *APIError
// whose Error() string contains the IP-lock hint.
func TestResponseError_401_Hint(t *testing.T) {
	body := []byte(`{"message":"Unauthenticated."}`)
	resp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"X-Request-Id": []string{"req-401"}},
	}

	err := responseError(resp, body)
	if err == nil {
		t.Fatal("responseError: expected non-nil error for 401, got nil")
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("responseError: expected *APIError; got %T", err)
	}
	if apiErr.Status != 401 {
		t.Errorf("Status = %d; want 401", apiErr.Status)
	}
	if apiErr.RequestID != "req-401" {
		t.Errorf("RequestID = %q; want %q", apiErr.RequestID, "req-401")
	}

	// The Error() string must contain both the IP-locked phrasing and the
	// scope/subuser phrasing from ipLockHint, so truncation regressions are caught.
	errStr := apiErr.Error()
	if !strings.Contains(errStr, "IP-locked") {
		t.Errorf("Error() = %q; expected IP-locked hint substring", errStr)
	}
	if !strings.Contains(errStr, "subuser") {
		t.Errorf("Error() = %q; expected subuser hint substring", errStr)
	}
}

// TestResponseError_403_Hint verifies the same hint for 403.
func TestResponseError_403_Hint(t *testing.T) {
	body := []byte(`{"message":"Forbidden."}`)
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{},
	}

	err := responseError(resp, body)
	if err == nil {
		t.Fatal("responseError: expected non-nil error for 403, got nil")
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError; got %T", err)
	}
	// Both the IP-locked phrasing and the scope/subuser phrasing must be present.
	errStr := apiErr.Error()
	if !strings.Contains(errStr, "IP-locked") {
		t.Errorf("Error() = %q; expected IP-locked hint substring", errStr)
	}
	if !strings.Contains(errStr, "subuser") {
		t.Errorf("Error() = %q; expected subuser hint substring", errStr)
	}
}

// TestResponseError_404_IsNotFound verifies that a 404 response satisfies IsNotFound.
func TestResponseError_404_IsNotFound(t *testing.T) {
	body := []byte(`{"message":"Not found."}`)
	resp := &http.Response{
		StatusCode: http.StatusNotFound,
		Header:     http.Header{},
	}

	err := responseError(resp, body)
	if err == nil {
		t.Fatal("responseError: expected non-nil error for 404, got nil")
	}
	if !IsNotFound(err) {
		t.Errorf("IsNotFound = false; want true for 404 APIError (err: %v)", err)
	}
}

// TestResponseError_2xx_Nil verifies that 2xx responses return nil.
func TestResponseError_2xx_Nil(t *testing.T) {
	for _, code := range []int{200, 201, 204} {
		resp := &http.Response{StatusCode: code, Header: http.Header{}}
		if err := responseError(resp, []byte(`{}`)); err != nil {
			t.Errorf("responseError(%d) = %v; want nil", code, err)
		}
	}
}

// TestResponseError_RequestID verifies that X-Request-Id is captured in APIError.
func TestResponseError_RequestID(t *testing.T) {
	body := []byte(`{"message":"internal error"}`)
	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Header:     http.Header{"X-Request-Id": []string{"req-xyz"}},
	}

	err := responseError(resp, body)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError; got %T", err)
	}
	if apiErr.RequestID != "req-xyz" {
		t.Errorf("RequestID = %q; want %q", apiErr.RequestID, "req-xyz")
	}
	if !strings.Contains(apiErr.Error(), "req-xyz") {
		t.Errorf("Error() = %q; should mention request id", apiErr.Error())
	}
}

// TestResponseError_ErrorString_422 verifies the Error() string mentions field errors.
func TestResponseError_ErrorString_422(t *testing.T) {
	body := []byte(`{"message":"Validation failed","errors":{"name":["required"]}}`)
	resp := &http.Response{StatusCode: 422, Header: http.Header{}}

	err := responseError(resp, body)
	s := err.Error()
	if !strings.Contains(s, "422") {
		t.Errorf("Error() = %q; should contain status 422", s)
	}
	if !strings.Contains(s, "name") {
		t.Errorf("Error() = %q; should mention field 'name'", s)
	}
}

// TestResponseError_Reason verifies the typed refusal reason is parsed into
// APIError.Reason and named in Error(), and that a body without one (or with a
// non-string one) leaves it empty.
func TestResponseError_Reason(t *testing.T) {
	resp := &http.Response{StatusCode: 422, Header: http.Header{}}
	err := responseError(resp, []byte(`{"success":false,"reason":"volume_operation_refused","message":"The node refused the volume operation."}`))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError; got %T", err)
	}
	if apiErr.Reason != "volume_operation_refused" {
		t.Errorf("Reason = %q; want volume_operation_refused", apiErr.Reason)
	}
	if !strings.Contains(apiErr.Error(), "(reason: volume_operation_refused)") {
		t.Errorf("Error() = %q; should name the reason", apiErr.Error())
	}

	for _, body := range []string{`{"message":"x"}`, `{"message":"x","reason":{"code":1}}`, `not json`} {
		err := responseError(&http.Response{StatusCode: 409, Header: http.Header{}}, []byte(body))
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError for %s", body)
		}
		if apiErr.Reason != "" || strings.Contains(apiErr.Error(), "reason:") {
			t.Errorf("body %s: Reason = %q, Error() = %q; want no reason", body, apiErr.Reason, apiErr.Error())
		}
	}
}

// ---------------------------------------------------------------------------
// IsNotFound helper
// ---------------------------------------------------------------------------

func TestIsNotFound_NonAPIError(t *testing.T) {
	if IsNotFound(fmt.Errorf("plain error")) {
		t.Error("IsNotFound(plain error) = true; want false")
	}
	if IsNotFound(nil) {
		t.Error("IsNotFound(nil) = true; want false")
	}
}

func TestIsNotFound_Non404APIError(t *testing.T) {
	apiErr := &APIError{Status: 500, Message: "oops"}
	if IsNotFound(apiErr) {
		t.Error("IsNotFound(500 APIError) = true; want false")
	}
}

// ---------------------------------------------------------------------------
// do - retry integration tests (via httptest)
// ---------------------------------------------------------------------------

// TestDo_429ThenOK verifies that do retries on 429 and returns the 200 response.
func TestDo_429ThenOK(t *testing.T) {
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limited"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	c.retryBaseDelay = 1 * time.Millisecond // make test fast

	resp, body, err := c.do(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("do returned error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d; want 200", resp.StatusCode)
	}
	if string(body) != `{"ok":true}` {
		t.Errorf("body = %q; want {\"ok\":true}", string(body))
	}
	if hits.Load() != 2 {
		t.Errorf("server hit %d times; want exactly 2", hits.Load())
	}
}

// TestDo_5xxThenOK verifies that do retries on 5xx and returns the 200 response.
func TestDo_5xxThenOK(t *testing.T) {
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"server error"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	c.retryBaseDelay = 1 * time.Millisecond

	resp, _, err := c.do(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("do returned error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d; want 200", resp.StatusCode)
	}
	if hits.Load() != 2 {
		t.Errorf("server hit %d times; want exactly 2", hits.Load())
	}
}

// TestDo_401_NotRetried verifies that do does NOT retry 401 responses.
func TestDo_401_NotRetried(t *testing.T) {
	var hits atomic.Int32

	body401 := []byte(`{"message":"Unauthenticated."}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write(body401)
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	c.retryBaseDelay = 1 * time.Millisecond

	resp, _, err := c.do(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("do returned unexpected transport error: %v", err)
	}
	defer resp.Body.Close()

	if hits.Load() != 1 {
		t.Errorf("server hit %d times; want exactly 1 (no retry for 401)", hits.Load())
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %d; want 401", resp.StatusCode)
	}
}

// TestDo_CtxCanceledDuringBackoff verifies that canceling the context during
// the retry backoff sleep causes do to return promptly with context.Canceled.
func TestDo_CtxCanceledDuringBackoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Always return 429.
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limited"}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	// Use a long base delay so the context cancel fires during the sleep.
	c.retryBaseDelay = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		_, _, err := c.do(ctx, http.MethodGet, "/test", nil)
		errCh <- err
	}()

	// Give the first request time to land, then cancel.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected context.Canceled; got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("do did not return promptly after context cancel during backoff")
	}
}

// TestParseRetryAfter pins the Retry-After reader: delta-seconds, an HTTP
// date (time left), and every malformed, zero, negative or past value as 0.
func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"287", 287 * time.Second},
		{" 5 ", 5 * time.Second},
		{"1", time.Second},
		{"300", 300 * time.Second},
		{"0", 0},
		{"-5", 0},
		{"1.5", 0},
		{"5s", 0},
		{"soon", 0},
		{"99999999999999999999999", maxRetryAfter},
		{"999999", maxRetryAfter},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{now.Add(-90 * time.Second).Format(http.TimeFormat), 0},
		{now.Add(48 * time.Hour).Format(http.TimeFormat), maxRetryAfter},
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.in, now); got != tc.want {
			t.Errorf("parseRetryAfter(%q) = %v; want %v", tc.in, got, tc.want)
		}
	}
}

// TestResponseError_RetryAfterHeader verifies the header reaches APIError on a
// 429 cooldown, with the typed reason, and is absent when not sent.
func TestResponseError_RetryAfterHeader(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
	resp.Header.Set("Retry-After", "42")
	err := responseError(resp, []byte(`{"success":false,"reason":"volume_cooldown","message":"Volume is in cooldown. Try again in 42 seconds."}`))
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != "volume_cooldown" || apiErr.RetryAfter != 42*time.Second {
		t.Fatalf("err = %#v; want reason volume_cooldown and RetryAfter 42s", err)
	}

	resp = &http.Response{StatusCode: http.StatusConflict, Header: http.Header{}}
	err = responseError(resp, []byte(`{"success":false,"reason":"volume_busy","message":"Volume is busy with operation: attach. Please wait."}`))
	if !errors.As(err, &apiErr) || apiErr.Reason != "volume_busy" || apiErr.RetryAfter != 0 {
		t.Fatalf("err = %#v; want reason volume_busy and no RetryAfter", err)
	}
}

func TestResponseError_AccountReason_Hint(t *testing.T) {
	for _, reason := range []string{"account_inactive", "account_suspended"} {
		body := []byte(`{"success":false,"message":"Account is not active.","reason":"` + reason + `"}`)
		err := responseError(&http.Response{StatusCode: 403, Header: http.Header{}}, body)
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("%s: want *APIError, got %T", reason, err)
		}
		if apiErr.Reason != reason {
			t.Errorf("Reason = %q, want %q", apiErr.Reason, reason)
		}
		if !strings.Contains(apiErr.Message, accountStatusHint) {
			t.Errorf("%s: missing account hint: %s", reason, apiErr.Message)
		}
		if strings.Contains(apiErr.Message, "IP-locked") || strings.Contains(apiErr.Message, "IP address") {
			t.Errorf("%s: IP hint must not appear: %s", reason, apiErr.Message)
		}
		// A team member's blocked account is the team owner's: the wording must cover both.
		for _, want := range []string{"the account behind this token, or the account it belongs to, is not active", "inactive or suspended", "ask the panel administrator to reactivate it"} {
			if !strings.Contains(apiErr.Message, want) {
				t.Errorf("%s: message lacks %q: %s", reason, want, apiErr.Message)
			}
		}
		if strings.Contains(apiErr.Message, "owns this token") {
			t.Errorf("%s: old owner-only wording is back: %s", reason, apiErr.Message)
		}
	}
}

func TestResponseError_NonAccountReason_KeepsIPHint(t *testing.T) {
	for _, body := range []string{
		`{"message":"Forbidden"}`,
		`{"message":"Forbidden","reason":"scope_missing"}`,
		`{"message":"Forbidden","reason":42}`,
	} {
		err := responseError(&http.Response{StatusCode: 403, Header: http.Header{}}, []byte(body))
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("want *APIError, got %T", err)
		}
		if !strings.Contains(apiErr.Message, ipLockHint) {
			t.Errorf("body %s: IP hint missing: %s", body, apiErr.Message)
		}
		if strings.Contains(apiErr.Message, accountStatusHint) {
			t.Errorf("body %s: account hint must not appear: %s", body, apiErr.Message)
		}
	}
}

func TestResponseError_401_IgnoresNothingNew(t *testing.T) {
	err := responseError(&http.Response{StatusCode: 401, Header: http.Header{}}, []byte(`{"message":"Unauthenticated."}`))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError, got %T", err)
	}
	if apiErr.Message != "Unauthenticated.; "+ipLockHint {
		t.Errorf("401 message changed: %s", apiErr.Message)
	}
}

func TestResponseError_AccountLocked(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"403 reason", 403, `{"success":false,"message":"Your account is on hold, open a support ticket.","reason":"account_locked"}`},
		{"422 create gate", 422, `{"success":false,"message":"Your account is on hold, open a support ticket.","reason":"account_locked"}`},
		{"403 sandbox error_code", 403, `{"error":"Your account is on hold, open a support ticket.","error_code":"account_locked"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := responseError(&http.Response{StatusCode: tc.status, Header: http.Header{}}, []byte(tc.body))
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("want *APIError, got %T", err)
			}
			if apiErr.Reason != ReasonAccountLocked {
				t.Errorf("Reason = %q", apiErr.Reason)
			}
			if !strings.Contains(apiErr.Message, "The account is on hold. Open a support ticket.") {
				t.Errorf("missing hold hint: %s", apiErr.Message)
			}
			for _, bad := range []string{"IP-locked", "IP address", "not active", "reactivate"} {
				if strings.Contains(apiErr.Message, bad) {
					t.Errorf("must not contain %q: %s", bad, apiErr.Message)
				}
			}
		})
	}
}

func TestResponseError_AccountLocked_HTTPTest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"success":false,"message":"Your account is on hold, open a support ticket.","reason":"account_locked"}`))
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var apiErr *APIError
	if !errors.As(responseError(resp, b), &apiErr) || apiErr.Reason != ReasonAccountLocked {
		t.Fatalf("got %v", apiErr)
	}
}
