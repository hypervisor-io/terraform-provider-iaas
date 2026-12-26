package resources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

// databaseDeleteTimeoutDescription extends the terraform-plugin-framework-timeouts
// default delete description with retry-on-409 guidance.
const databaseDeleteTimeoutDescription = `A string that can be [parsed as a duration](https://pkg.go.dev/time#ParseDuration) ` +
	`consisting of numbers and unit suffixes, such as "30s" or "2h45m". Valid time units are ` +
	`"s" (seconds), "m" (minutes), "h" (hours). Setting a timeout for a Delete operation is ` +
	`only applicable if changes are saved into state before the destroy operation occurs. ` +
	`Defaults to 30m. Keep this greater than 2m when deleting right after a public address ` +
	`change: the panel answers 409 public_ip_operation_in_flight with Retry-After: 120 ` +
	`and the provider waits out the named Retry-After before retrying.`

const (
	// Bounds for 409 public_ip_operation_in_flight waits (Retry-After header).
	dbDeletePublicIPDefaultWait = 30 * time.Second
	dbDeletePublicIPMinWait     = 5 * time.Second
	dbDeletePublicIPMaxWait     = 120 * time.Second

	// Exponential backoff bounds for 409 database_delete_refused waits
	// (15s -> 30s -> 60s -> 60s ...).
	dbDeleteRefusedInitialWait = 15 * time.Second
	dbDeleteRefusedMaxWait     = 60 * time.Second
)

// Test seams: nil in production.
var (
	databaseDeleteNow       func() time.Time
	databaseDeleteSleep     func(ctx context.Context, d time.Duration) error
	databaseDeleteWaitStart func(d time.Duration)
)

func nowDatabaseDelete() time.Time {
	if databaseDeleteNow != nil {
		return databaseDeleteNow()
	}
	return time.Now()
}

func sleepDatabaseDelete(ctx context.Context, d time.Duration) error {
	if databaseDeleteSleep != nil {
		return databaseDeleteSleep(ctx, d)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	if databaseDeleteWaitStart != nil {
		databaseDeleteWaitStart(d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func publicIPInFlightWait(retryAfter time.Duration) time.Duration {
	if retryAfter <= 0 {
		return dbDeletePublicIPDefaultWait
	}
	if retryAfter < dbDeletePublicIPMinWait {
		return dbDeletePublicIPMinWait
	}
	if retryAfter > dbDeletePublicIPMaxWait {
		return dbDeletePublicIPMaxWait
	}
	return retryAfter
}

func databaseDeleteRetryWait(err error, refusedBackoff *time.Duration) (time.Duration, string, bool) {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		return 0, "", false
	}
	switch apiErr.Reason {
	case client.ReasonPublicIPOperationInFlight:
		return publicIPInFlightWait(apiErr.RetryAfter), apiErr.Reason, true
	case client.ReasonDatabaseDeleteRefused:
		wait := *refusedBackoff
		next := wait * 2
		if next > dbDeleteRefusedMaxWait {
			next = dbDeleteRefusedMaxWait
		}
		*refusedBackoff = next
		return wait, apiErr.Reason, true
	default:
		return 0, "", false
	}
}

// formatDatabaseDeleteWaitCancelError wraps sleepErr (preserving errors.Is for
// context.Canceled / context.DeadlineExceeded) while attaching the panel's last
// refusal message, reason, and optional request_id as plain text so
// tfdiag.FromErr keeps both the cancellation and the panel context.
func formatDatabaseDeleteWaitCancelError(sleepErr, lastErr error) error {
	var apiErr *client.APIError
	if !errors.As(lastErr, &apiErr) {
		return sleepErr
	}
	reqPart := ""
	if apiErr.RequestID != "" {
		reqPart = fmt.Sprintf(" (request_id=%s)", apiErr.RequestID)
	}
	return fmt.Errorf("%w (last panel reply: %s (reason: %s)%s)", sleepErr, apiErr.Message, apiErr.Reason, reqPart)
}

// deleteDatabaseWithRetry invokes deleteFn (DELETE /api/database/{id}) and
// repeats the two temporary 409 refusals within timeout (falling back to
// defaultDeleteTimeout when timeout <= 0):
//   - 409 public_ip_operation_in_flight: wait Retry-After (default 30s when
//     missing or <= 0, clamped to [5s, 120s]).
//   - 409 database_delete_refused: exponential backoff starting at 15s and
//     capped at 60s (15s -> 30s -> 60s -> 60s ...).
//
// When a repeat attempt (after at least one retryable 409) answers 404, the
// database is already gone and alreadyGone is returned as true so the caller
// skips GET polling. An initial 404 on attempt 1 and every other status or
// reason fail immediately. When the next wait would reach or exceed the delete
// deadline, the last *client.APIError is returned unchanged so diagnostics keep
// the panel's last reason and message.
func deleteDatabaseWithRetry(ctx context.Context, timeout time.Duration, deleteFn func() error) (alreadyGone bool, remaining time.Duration, err error) {
	if timeout <= 0 {
		timeout = defaultDeleteTimeout
	}
	deadline := nowDatabaseDelete().Add(timeout)
	refusedBackoff := dbDeleteRefusedInitialWait
	retried := false

	for {
		err := deleteFn()
		if err == nil {
			return false, deadline.Sub(nowDatabaseDelete()), nil
		}
		if retried && client.IsNotFound(err) {
			return true, 0, nil
		}

		wait, reason, retryable := databaseDeleteRetryWait(err, &refusedBackoff)
		if !retryable {
			return false, 0, err
		}

		now := nowDatabaseDelete()
		if !now.Add(wait).Before(deadline) {
			return false, 0, err
		}
		tflog.Info(ctx, "waiting before retrying managed database delete", map[string]any{
			"reason": reason,
			"wait":   wait.String(),
		})
		if sleepErr := sleepDatabaseDelete(ctx, wait); sleepErr != nil {
			return false, 0, formatDatabaseDeleteWaitCancelError(sleepErr, err)
		}
		retried = true
	}
}
