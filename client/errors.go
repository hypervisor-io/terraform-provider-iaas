package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ipLockHint is appended to a 401/403 error message unless the API names an account-status
// reason (account_*), in which case accountStatusHint is used instead.
// The token is IP-locked (only works from the IP it was registered with).
// Callers should also verify the token is enabled, not expired, and has
// the required scope / subuser permission.
const ipLockHint = "check that your token is registered from this IP address (tokens are IP-locked), " +
	"the token is enabled and not expired, and has the required scope / subuser permission"

// accountStatusHint replaces ipLockHint when the API refuses a request because
// the token owner's account, or for a team member the team owner's account,
// is not Active (reason account_inactive or account_suspended). The IP-lock advice would mislead in that case.
const accountStatusHint = "the account behind this token, or the account it belongs to, is not active (inactive or suspended); " +
	"ask the panel administrator to reactivate it"

// ReasonNeededByBackups is the 409 refusal to delete an S3 access key or bucket
// that backups of deleted databases are still stored in or reached with.
const ReasonNeededByBackups = "needed_by_backups"

// neededByBackupsHint says how to clear that refusal.
const neededByBackupsHint = "nothing was deleted; delete the backups of the deleted databases " +
	"(in the panel, or DELETE /deleted-database-backups/{id}), then run this again"

// ReasonTargetTimeOutOfRange is the 422 refusal of a point-in-time restore whose
// target_time cannot be restored; the message names the times that can.
const ReasonTargetTimeOutOfRange = "target_time_out_of_range"

// ReasonAccountLocked is the typed refusal of an account locked after a gateway
// chargeback of spent top-up credit: HTTP 403 on every user API route, 422 on a
// billed create, and 403 with error_code account_locked on the sandbox key auth.
// Retrying never helps; only an administrator lifts it.
const ReasonAccountLocked = "account_locked"

// accountLockedHint replaces ipLockHint (403) and is appended to a 422 for
// reason account_locked. The IP-allowlist advice would mislead in that case.
const accountLockedHint = "The account is on hold. Open a support ticket."

// Typed 422 refusals of a billed create (static IP allocate and others): the
// account cannot pay for the new resource. Not retryable; the hint says what to do.
const (
	ReasonCreditLimitReached = "credit_limit_reached"
	ReasonInsufficientCredit = "insufficient_credit"
)

const (
	creditLimitHint        = "credit limit reached, pay the open invoice or ask for a higher limit"
	insufficientCreditHint = "not enough credit, top up"
)

// APIError represents a non-2xx response from the IaaS API.
// It is a plain Go error - no terraform-plugin-framework dependency.
// Resource-layer code translates *APIError → Terraform diagnostics.
type APIError struct {
	// Status is the HTTP status code (e.g. 404, 422).
	Status int
	// Message is the human-readable summary from the API's "message" field,
	// or a status-based default when absent.
	// For 401/403 it also includes the IP-lock/scope hint (ipLockHint), or the
	// account-status hint (accountStatusHint) when the API sent an account_* reason.
	Message string
	// FieldErrors is populated for 422 Unprocessable Entity responses;
	// keys are field names, values are slices of validation messages.
	FieldErrors map[string][]string
	// RequestID holds the X-Request-Id response header when present.
	RequestID string
	// Reason is the API's machine-readable "reason" code when the body carries
	// one (e.g. "volume_operation_refused", "volume_attached"). Empty when the
	// API sent none. It is the typed refusal callers branch on; never parse
	// Message for it.
	Reason string
	// RetryAfter is the wait the API asked for in a Retry-After response
	// header (delta-seconds, or an HTTP date converted to the time left), for
	// example on a volume cooldown (HTTP 429, reason volume_cooldown). Zero
	// when the header is absent, unparsable, zero or in the past. It is the
	// raw server value; callers apply their own bounds.
	RetryAfter time.Duration
	// PendingNatGateways lists the ids of the NAT gateways a VPC delete is
	// still waiting for (reason vpc_delete_pending). Empty otherwise.
	PendingNatGateways []string
}

// Error implements the error interface.
// Format: "<status>: <message>[ (reason: <code>)][; <field>: [msg, ...]...][; (request id: <id>)]"
func (e *APIError) Error() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d: %s", e.Status, e.Message)
	if e.Reason != "" {
		fmt.Fprintf(&sb, " (reason: %s)", e.Reason)
	}
	fields := make([]string, 0, len(e.FieldErrors))
	for f := range e.FieldErrors {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	for _, f := range fields {
		fmt.Fprintf(&sb, "; %s: [%s]", f, strings.Join(e.FieldErrors[f], ", "))
	}
	if e.RequestID != "" {
		fmt.Fprintf(&sb, " (request id: %s)", e.RequestID)
	}
	return sb.String()
}

// responseError returns a *APIError for non-2xx responses, or nil for 2xx.
//
// Parsing rules:
//   - 2xx → nil.
//   - 422 → parse {"errors":{field:[...]}} into FieldErrors, plus top-level "message".
//   - 401/403 → Message includes ipLockHint, or accountStatusHint when reason is account_*.
//   - others (404, generic 4xx, 5xx) → Message from body "message" field if present,
//     else a status-based default.
//
// RequestID is set from the X-Request-Id response header when present.
func responseError(resp *http.Response, body []byte) error {
	// 2xx is not an error.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}

	apiErr := &APIError{
		Status:     resp.StatusCode,
		RequestID:  resp.Header.Get("X-Request-Id"),
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}

	// Try to parse the body as JSON to extract message / errors. Most
	// controllers return the Laravel-standard {"message":…} envelope, but a few
	// (notably the Kubernetes KubeconfigController) return {"error":…} instead -
	// fall back to that key when "message" is absent so the specific text is not
	// lost.
	var parsed struct {
		Message string                     `json:"message"`
		Error   string                     `json:"error"`
		Errors  map[string]json.RawMessage `json:"errors"`
		Reason  json.RawMessage            `json:"reason"`
		Code    string                     `json:"error_code"`
		Pending []json.RawMessage          `json:"pending_nat_gateways"`
	}
	_ = json.Unmarshal(body, &parsed) // best-effort; ignore unmarshal failures

	// reason is a string code on every typed refusal; any other JSON shape is
	// ignored rather than failing the whole parse.
	var reason string
	if len(parsed.Reason) > 0 && json.Unmarshal(parsed.Reason, &reason) == nil {
		apiErr.Reason = reason
	}

	// The sandbox key auth names the typed refusal in error_code, not reason.
	if apiErr.Reason == "" && parsed.Code == ReasonAccountLocked {
		apiErr.Reason = ReasonAccountLocked
	}

	// pending_nat_gateways is a list of ids; an entry given as an object is
	// read through its id, anything else is skipped.
	for _, raw := range parsed.Pending {
		var id string
		if json.Unmarshal(raw, &id) == nil && id != "" {
			apiErr.PendingNatGateways = append(apiErr.PendingNatGateways, id)
			continue
		}
		var obj struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
			apiErr.PendingNatGateways = append(apiErr.PendingNatGateways, obj.ID)
		}
	}

	// Base message from the parsed body, or a status-based fallback.
	msg := parsed.Message
	if msg == "" {
		msg = parsed.Error
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
	}

	// An account on hold: one clear sentence, never the IP-lock or scope hint.
	if apiErr.Reason == ReasonAccountLocked &&
		(resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusUnprocessableEntity) {
		apiErr.Message = msg + "; " + accountLockedHint
		if resp.StatusCode == http.StatusUnprocessableEntity && len(parsed.Errors) > 0 {
			fieldErrs := make(map[string][]string, len(parsed.Errors))
			for field, raw := range parsed.Errors {
				var msgs []string
				if err := json.Unmarshal(raw, &msgs); err == nil {
					fieldErrs[field] = msgs
				}
			}
			apiErr.FieldErrors = fieldErrs
		}
		return apiErr
	}

	switch resp.StatusCode {
	case http.StatusUnprocessableEntity: // 422
		apiErr.Message = msg
		switch apiErr.Reason {
		case ReasonCreditLimitReached:
			apiErr.Message = msg + "; " + creditLimitHint
		case ReasonInsufficientCredit:
			apiErr.Message = msg + "; " + insufficientCreditHint
		}
		if len(parsed.Errors) > 0 {
			fieldErrs := make(map[string][]string, len(parsed.Errors))
			for field, raw := range parsed.Errors {
				var msgs []string
				if err := json.Unmarshal(raw, &msgs); err == nil {
					fieldErrs[field] = msgs
				}
			}
			apiErr.FieldErrors = fieldErrs
		}

	case http.StatusUnauthorized, http.StatusForbidden: // 401, 403
		if strings.HasPrefix(apiErr.Reason, "account_") {
			apiErr.Message = msg + "; " + accountStatusHint
		} else {
			apiErr.Message = msg + "; " + ipLockHint
		}

	default:
		apiErr.Message = msg
		if resp.StatusCode == http.StatusConflict && apiErr.Reason == ReasonNeededByBackups {
			apiErr.Message = msg + "; " + neededByBackupsHint
		}
	}

	return apiErr
}

// maxRetryAfter caps a parsed Retry-After so a hostile or broken value can
// never overflow a time.Duration; callers bound it further.
const maxRetryAfter = 24 * time.Hour

// parseRetryAfter reads a Retry-After header value (RFC 9110 section 10.2.3):
// a non-negative integer number of seconds, or an HTTP date. It returns 0 for
// an absent, malformed, zero or past value.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if v[0] >= '0' && v[0] <= '9' {
		for i := 0; i < len(v); i++ {
			if v[i] < '0' || v[i] > '9' {
				return 0
			}
		}
		secs, err := strconv.ParseInt(v, 10, 64)
		if err != nil || secs > int64(maxRetryAfter/time.Second) {
			// Out of range for an int64: absurdly large, cap it.
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0
	}
	d := t.Sub(now)
	if d <= 0 {
		return 0
	}
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

// IsNotFound reports whether err is an *APIError with HTTP status 404.
// Resource Read handlers use this to remove a resource from state when the API
// returns 404 (resource destroyed outside Terraform).
func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}
