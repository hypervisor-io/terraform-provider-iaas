// Package client provides a minimal HTTP transport for the IaaS API.
// It handles base-URL construction, bearer-token auth, and raw response
// body reading. Envelope decoding and error mapping live in separate files.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
)

const (
	defaultTimeout        = 30 * time.Second
	defaultRetryBaseDelay = 500 * time.Millisecond

	// maxRetryAttempts is the total number of attempts (1 initial + up to 3 retries).
	maxRetryAttempts = 4

	// maxRetryDelay caps the sleep between retries regardless of backoff calculation.
	maxRetryDelay = 30 * time.Second

	// Busy refusals (HTTP 409 reason address_reservation_busy or concurrent_update_retry,
	// always with a Retry-After header, normally 1 second). The Master states
	// that the request changed nothing ("another request is in progress, safe
	// to retry"), so replaying it can neither duplicate a create nor repeat a
	// delete; that holds for every verb, including the single-attempt actions
	// that never replay a 429/5xx. They are the ONLY 409 reasons retried here:
	// a real conflict (plan_in_use, load_balancer_destroy_failed,
	// vpc_delete_incomplete, ...) is returned at once.
	maxBusyAttempts = 5               // 1 initial + up to 4 retries
	defaultBusyWait = 1 * time.Second // when the header is absent or unparsable
	// defaultInProgressTotalCap is the total wait for a 409 idempotency_in_progress: the Master's claim
	// on a key lasts 10 minutes (600 s; it was 180 s before the admin API gained the same
	// header), so the wait outlasts it.
	defaultInProgressTotalCap   = 620 * time.Second
	ReasonIdempotencyInProgress = "idempotency_in_progress"

	defaultBusyWaitCap  = 10 * time.Second // upper bound of ONE wait, whatever Retry-After says
	defaultBusyTotalCap = 30 * time.Second // upper bound of all busy waits of one call
)

// Reasons of the typed busy refusals (see maxBusyAttempts).
const (
	ReasonAddressReservationBusy = "address_reservation_busy"
	ReasonConcurrentUpdateRetry  = "concurrent_update_retry"
	ReasonDatabaseError          = "database_error"
	// ReasonVpcNetworkUnavailable: 503, the location cannot take the VPC network or
	// subnet (a lasting refusal such as several EVPN controllers). Retrying will not
	// help: it is returned at once, never replayed; the user contacts support.
	ReasonVpcNetworkUnavailable = "vpc_network_unavailable"
	// ReasonVpcSdnSyncFailed: 503 with Retry-After, the network sync of a VPC create failed for
	// a transient reason and the VPC was not kept; the bounded 5xx replay waits Retry-After.
	ReasonVpcSdnSyncFailed = "vpc_sdn_sync_failed"
	// ReasonDeleteInProgress: a repeated instance delete while one is running.
	// Nothing was started or changed, so for a caller that wants the instance
	// gone it is the same as "accepted".
	ReasonDeleteInProgress = "delete_in_progress"
	// ReasonDeleteState: a deploy or reinstall refused (before any task) for an
	// instance whose delete is running or failed.
	ReasonDeleteState = "delete_state"
	// ReasonInvalidHostname: 422, the hostname is not an RFC 1123 host name (errors.hostname).
	ReasonInvalidHostname = "invalid_hostname"
	// ReasonInvalidCloudConfig: 422 at submit (errors.cloudcfg), or the failure_reason of a deploy task whose
	// cloud-config could not be merged.
	ReasonInvalidCloudConfig = "invalid_cloud_config"
	// ReasonPublicIPOperationInFlight: an instance delete refused while a public
	// address change is on its way to the host (Retry-After 120); it clears by itself.
	ReasonPublicIPOperationInFlight = "public_ip_operation_in_flight"
	// ReasonDatabaseDeleteRefused: a managed database delete refused temporarily
	// while the backing host or instance cannot yet accept the delete; repeat
	// with exponential backoff within the delete timeout.
	ReasonDatabaseDeleteRefused = "database_delete_refused"
)

// Client is the HTTP transport for the IaaS REST API.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client

	// retryBaseDelay is the base sleep between retry attempts.
	// Exposed as an unexported field so tests can set it to a tiny value
	// (e.g. 1 ms) to keep the suite fast without sleeping for real seconds.
	// New() sets it to defaultRetryBaseDelay (500 ms).
	retryBaseDelay time.Duration

	// busyDefaultWait, busyWaitCap and busyTotalCap bound the busy-refusal
	// retry (see maxBusyAttempts). Unexported so tests can shrink them.
	busyDefaultWait time.Duration
	busyWaitCap     time.Duration
	busyTotalCap    time.Duration
	busyAttempts    int

	// inProgressTotalCap bounds how long a keyed request waits for a first request
	// with the same Idempotency-Key that is still running (409 idempotency_in_progress).
	// The Master's claim lasts 600 s, so the default is a little longer.
	inProgressTotalCap time.Duration
}

// WithBusyRetry sets the bounds of the busy-refusal retry (HTTP 409
// address_reservation_busy / concurrent_update_retry): attempts is the TOTAL number of
// tries (1 means never retry), perWait caps one wait and total caps all waits
// of one call. Values below 1 or 0 keep the defaults (5 tries, 10 s, 30 s).
// Interactive callers such as the MCP server use a short budget so a tool call
// never sits silently for long. It returns c for chaining; call it before the
// client is shared between goroutines.
func (c *Client) WithBusyRetry(attempts int, perWait, total time.Duration) *Client {
	if attempts >= 1 {
		c.busyAttempts = attempts
	}
	if perWait > 0 {
		c.busyWaitCap = perWait
	}
	if total > 0 {
		c.busyTotalCap = total
	}
	return c
}

// New constructs a Client.
//
//   - endpoint: API base URL ending in "/api" (trailing slash stripped).
//   - token: bearer token sent in every request's Authorization header.
//   - timeout: http.Client.Timeout; if zero, defaults to 30 s.
//   - insecure: when true the TLS transport skips certificate verification
//     (useful for self-signed staging certificates).
func New(endpoint, token string, timeout time.Duration, insecure bool) *Client {
	if timeout == 0 {
		timeout = defaultTimeout
	}

	var transport http.RoundTripper
	if insecure {
		base := http.DefaultTransport.(*http.Transport).Clone()
		base.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // intentional; caller opts in
		transport = base
	}

	return &Client{
		baseURL: strings.TrimRight(endpoint, "/"),
		token:   token,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
		retryBaseDelay:  defaultRetryBaseDelay,
		busyDefaultWait: defaultBusyWait,
		busyWaitCap:     defaultBusyWaitCap,
		busyTotalCap:    defaultBusyTotalCap,
		busyAttempts:    maxBusyAttempts,

		inProgressTotalCap: defaultInProgressTotalCap,
	}
}

// do executes an HTTP request against the API.
//
//   - method: HTTP verb (GET, POST, …).
//   - path: resource path starting with "/" (e.g. "/ssh-keys").
//   - body: if non-nil, JSON-marshalled and sent as the request body.
//
// Returns the raw *http.Response (caller must close Body if needed, though
// the body bytes are already drained), the full body bytes, and any error.
// The response's X-Request-Id header is preserved on the returned *http.Response
// for diagnostics (http.Header.Get is case-insensitive, so both
// "X-Request-Id" and "X-Request-ID" are accessible).
//
// Retry behaviour (C6):
//   - Retries apply to HTTP 429 and 5xx responses only; all other status codes
//     (including 401/403/404) are returned immediately without retry.
//     Transport-level errors (e.g. connection refused, TLS failure) are also
//     returned immediately without retry, EXCEPT on a keyed request (an
//     Idempotency-Key header is set): a timeout or reset is retried with the
//     same key, and a 409 idempotency_in_progress is waited out (up to
//     inProgressTotalCap, 620 s) and sent again with the same key.
//   - Retried requests use exponential back-off + jitter, up to maxRetryAttempts
//     total tries (1 initial + 3 retries).
//   - The back-off sleep is cancellable via ctx.
//   - On the final attempt the last response is returned as-is so callers can
//     inspect the status; callers call responseError to turn it into an error.
func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, []byte, error) {
	return c.doWithHeaders(ctx, method, path, body, nil)
}

// doWithHeaders is do with optional per-request extra headers. The fixed
// transport headers (Authorization, Accept, Content-Type) are always set; the
// extra headers are applied on top (and may override them, by design - callers
// only pass application headers such as Idempotency-Key). The retry/backoff and
// body-handling semantics are identical to do.
//
// This is the minimal seam the create path uses to attach an Idempotency-Key
// header: the Master's idempotency.strict middleware reads the "Idempotency-Key"
// request header and replays the cached 2xx response for 24h, so a retried
// create that reuses the same key is deduplicated server-side (the record is
// kept in the Master's cache only: a panel update or cache flush between the
// first request and the retry drops it). Every extra
// header is re-applied on each retry attempt (a fresh request is built per
// attempt), so the idempotency key survives a 429/5xx retry.
func (c *Client) doWithHeaders(ctx context.Context, method, path string, body any, extraHeaders map[string]string) (*http.Response, []byte, error) {
	return c.doWithAttempts(ctx, method, path, body, extraHeaders, maxRetryAttempts)
}

// doWithAttempts lets non-idempotent actions opt out of replay while sharing the
// same authentication, body reading, and error handling as ordinary requests.
//
// On top of the 429/5xx replay it waits out the two typed busy refusals (HTTP
// 409 address_reservation_busy / concurrent_update_retry) up to busyAttempts times (default maxBusyAttempts),
// honouring Retry-After within busyWaitCap per wait and busyTotalCap overall.
// When it gives up, the last 409 is returned unchanged, so the caller's error
// carries the server's own message and reason.
func (c *Client) doWithAttempts(ctx context.Context, method, path string, body any, extraHeaders map[string]string, attempts int) (*http.Response, []byte, error) {
	var waited, waitedInProgress time.Duration
	keyed := extraHeaders["Idempotency-Key"] != ""
	for busy := 1; ; busy++ {
		resp, data, err := c.doAttempts(ctx, method, path, body, extraHeaders, attempts)
		if err != nil {
			return resp, data, err
		}
		var wait time.Duration
		if keyed && isInProgressRefusal(resp.StatusCode, data) {
			// A keyed request whose first attempt is still running on the Master: wait for it with the SAME key
			// (the answer is then replayed) instead of failing and leaving a create nobody tracks. Bounded by
			// the length of the Master's claim, not by busyAttempts.
			wait = c.busyWait(resp.Header.Get("Retry-After"))
			if waitedInProgress+wait > c.inProgressTotalCap {
				return resp, data, nil
			}
			waitedInProgress += wait
		} else {
			if busy >= c.busyAttempts || !isBusyRefusal(resp.StatusCode, resp.Header, data) {
				return resp, data, err
			}
			wait = c.busyWait(resp.Header.Get("Retry-After"))
			if waited+wait > c.busyTotalCap {
				return resp, data, nil
			}
			waited += wait
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// isTransientVpcRefusal reports the 503 vpc_sdn_sync_failed of a VPC create: the
// Proxmox network sync failed for a transient reason, the VPC was not kept, and the
// answer names Retry-After.
func isTransientVpcRefusal(status int, body []byte) bool {
	if status != http.StatusServiceUnavailable {
		return false
	}
	var parsed struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(body, &parsed) == nil && parsed.Reason == ReasonVpcSdnSyncFailed
}

// isLastingRefusal reports a 503 whose reason says retrying will not help
// (vpc_network_unavailable): the 429/5xx replay skips it.
func isLastingRefusal(status int, body []byte) bool {
	if status != http.StatusServiceUnavailable {
		return false
	}
	var parsed struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(body, &parsed) == nil && parsed.Reason == ReasonVpcNetworkUnavailable
}

// isInProgressRefusal reports a 409 whose reason is idempotency_in_progress: the first request with this
// Idempotency-Key is still running, so nothing new was started and the same key can simply be sent again.
func isInProgressRefusal(status int, body []byte) bool {
	if status != http.StatusConflict {
		return false
	}
	var parsed struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(body, &parsed) == nil && parsed.Reason == ReasonIdempotencyInProgress
}

// isBusyRefusal reports whether the response is one of the two typed 409 busy
// refusals that guarantee nothing was created, changed or deleted.
//
// The Retry-After header is REQUIRED as well as the reason: the panel sends it
// on every such answer, and the reason `database_busy` is a DIFFERENT refusal, sent without
// that header, by the managed-database backup and restore admission ("another
// operation is running on this database": a real conflict that lasts until the
// other operation ends, and the MCP server sends a backup once). Retrying
// those would be wrong, so a 409 without Retry-After is never retried.
func isBusyRefusal(status int, header http.Header, body []byte) bool {
	if status != http.StatusConflict || parseRetryAfter(header.Get("Retry-After"), time.Now()) <= 0 {
		return false
	}
	var parsed struct {
		Reason json.RawMessage `json:"reason"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return false
	}
	var reason string
	if json.Unmarshal(parsed.Reason, &reason) != nil {
		return false
	}
	return reason == ReasonAddressReservationBusy || reason == ReasonConcurrentUpdateRetry
}

// busyWait is the Retry-After the server named (default busyDefaultWait),
// capped at busyWaitCap, plus up to 25 % jitter so parallel resources of one
// apply do not retry in lockstep.
func (c *Client) busyWait(header string) time.Duration {
	wait := parseRetryAfter(header, time.Now())
	if wait <= 0 {
		wait = c.busyDefaultWait
	}
	if wait > c.busyWaitCap {
		wait = c.busyWaitCap
	}
	return wait + time.Duration(rand.Int64N(int64(wait/4)+1))
}

// doAttempts is one pass of the 429/5xx retry loop (see doWithAttempts).
func (c *Client) doAttempts(ctx context.Context, method, path string, body any, extraHeaders map[string]string, attempts int) (*http.Response, []byte, error) {
	rawURL := c.baseURL + path

	// Pre-marshal the body once; each attempt creates a new bytes.Reader.
	var encoded []byte
	if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("marshalling request body: %w", err)
		}
	}

	var lastTransportErr error
	var serverWait time.Duration // Retry-After of the previous 5xx answer (bounded by busyWaitCap)
	for attempt := 0; attempt < attempts; attempt++ {
		// If this is a retry, sleep with exponential back-off + jitter,
		// but honour ctx cancellation.
		if attempt > 0 {
			// delay = base * 2^(attempt-1) + small jitter, capped at maxRetryDelay.
			shift := attempt - 1
			if shift > 10 {
				shift = 10 // guard against overflow for large maxRetryAttempts
			}
			delay := c.retryBaseDelay * (1 << uint(shift))
			if delay > maxRetryDelay {
				delay = maxRetryDelay
			}
			// Add up to 10 % jitter (deterministic range; tiny base makes it negligible in tests).
			jitter := time.Duration(rand.Int64N(int64(delay/10) + 1))
			delay += jitter
			// A transient 5xx that names Retry-After (vpc_sdn_sync_failed: 60 s) is waited out at least that
			// long, but never longer than one busy wait (busyWaitCap), so the replay stays bounded.
			if serverWait > delay {
				delay = serverWait
			}

			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, nil, ctx.Err()
			case <-timer.C:
			}
		}

		// Build a fresh request for each attempt (body reader must be reset).
		var reqBody io.Reader
		if encoded != nil {
			reqBody = bytes.NewReader(encoded)
		}

		req, err := http.NewRequestWithContext(ctx, method, rawURL, reqBody)
		if err != nil {
			return nil, nil, fmt.Errorf("building request %s %s: %w", method, rawURL, err)
		}

		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		if encoded != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		// Apply optional per-request headers (e.g. Idempotency-Key) AFTER the
		// fixed headers so a fresh request per retry attempt always carries them.
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			// A keyed request (Idempotency-Key set) is safe to send again: the Master replays the first answer
			// or reports it still running. A timeout or a reset may mean the create committed, so repeat it with
			// the SAME key; without a key a transport error is returned at once, as before.
			if extraHeaders["Idempotency-Key"] != "" && ctx.Err() == nil && attempt < attempts-1 {
				lastTransportErr = fmt.Errorf("executing request %s %s: %w", method, rawURL, err)
				continue
			}
			return nil, nil, fmt.Errorf("executing request %s %s: %w", method, rawURL, err)
		}

		data, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			if extraHeaders["Idempotency-Key"] != "" && ctx.Err() == nil && attempt < attempts-1 {
				lastTransportErr = fmt.Errorf("reading response body: %w", readErr)
				continue
			}
			return nil, nil, fmt.Errorf("reading response body: %w", readErr)
		}

		// Replace the drained body with an empty reader so callers that close
		// resp.Body don't panic.
		resp.Body = io.NopCloser(bytes.NewReader(nil))

		// Decide whether to retry.
		isRetryable := resp.StatusCode == http.StatusTooManyRequests || // 429
			(resp.StatusCode >= 500 && resp.StatusCode < 600) // 5xx

		if isRetryable && isLastingRefusal(resp.StatusCode, data) {
			// vpc_network_unavailable: replaying cannot change the answer.
			isRetryable = false
		}
		serverWait = 0
		if isTransientVpcRefusal(resp.StatusCode, data) {
			serverWait = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if serverWait > c.busyWaitCap {
				serverWait = c.busyWaitCap
			}
		}

		if !isRetryable || attempt == attempts-1 {
			// Either not retryable, or this was the final attempt - return.
			return resp, data, nil
		}
		// Retryable and more attempts remain - loop.
	}

	// Unreachable (loop always returns on last attempt), but satisfies compiler.
	if lastTransportErr != nil {
		return nil, nil, lastTransportErr
	}
	return nil, nil, fmt.Errorf("do: exhausted %d attempts for %s %s", attempts, method, rawURL)
}
