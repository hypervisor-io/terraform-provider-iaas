package client

import (
	"context"
	"fmt"
	"net/url"
)

// Virtual Desktop endpoints (Beta), verified against the task-356 contract
// (routes/user_api.php, prefix /api). Every endpoint needs the instances scope
// family: reads instances:read, every other verb instances:write. All 13
// desktop endpoints sit behind the desktop feature switch: with the feature off
// (and a valid credential) every one of them answers 404 not_found, with no
// existence hint.
//
// PER SERVER ({id} is the instance UUID):
//
//	GET    /instance/{id}/desktop           -> FULL envelope {success, company_code,
//	       available, can_manage, account_left, users:[...], desktop:{...}|null}.
//	       desktop is null when the server has no desktop (NOT an error).
//	POST   /instance/{id}/desktop           enable; body {mode, user, username?,
//	       display_name?, admin?, windows_username?, windows_password?,
//	       windows_domain?} -> 200 {success} plus "password" ONLY when user="new"
//	       (shown ONCE, never in any GET; Cache-Control: no-store) and "warning"
//	       only when an existing Windows account replaced another desktop
//	       account. ASYNC: returns once the row is written and preparation is
//	       queued; poll the GET (state preparing/ready/attention, busy,
//	       needs_reset). Re-POST on an already-on desktop is 409 not_allowed
//	       UNLESS it re-enters existing Windows credentials.
//	PUT    /instance/{id}/desktop           settings; body {clipboard: both|in|
//	       out|off} -> 204, no body. Synchronous.
//	DELETE /instance/{id}/desktop           disable -> 204. Ends live sessions
//	       and removes the desktop row; the desktop is gone from the GET
//	       immediately (the managed Windows account is disabled by a sweep).
//	POST   /instance/{id}/desktop/retry     body {reset?: bool} -> 204. Queues
//	       another setup; reset:true only applies when needs_reset is true.
//	       ASYNC: poll the GET. 409 not_allowed while the server is suspended;
//	       503 not_available when automatic setup is unavailable.
//	DELETE /instance/{id}/desktop/session   end the live session -> 204.
//	POST   /instance/{id}/desktop/password  new one-time portal password for the
//	       desktop user of this server -> 200 {success, password} (shown ONCE,
//	       Cache-Control: no-store). All sign-ins of that user end. 503
//	       not_available when the password did not persist.
//	PUT    /instance/{id}/desktop/user      give the server to another desktop
//	       user; body {user: "new"|uuid, username?, display_name?} -> 200
//	       {success} plus "password" ONLY when user="new" (shown ONCE).
//	       Assigning the SAME user changes nothing and returns no password.
//	       ASYNC when the Windows account must be re-prepared: poll the GET.
//
// PER ACCOUNT:
//
//	GET    /desktops                        list, oldest first; query search,
//	       state (ready|preparing|attention|in_use), desktop_user_id, project_id
//	       (uuid or "unassigned"), page, per_page (default 15, clamped 1-100).
//	       Paginator {success, data:[...], meta:{current_page, last_page, ...}}.
//	GET    /desktop-users                   list; query search, status
//	       (enabled|disabled), totp (on|off), page, per_page. Same paginator.
//	PUT    /desktop-users/{userId}/status    body {enabled: bool} -> 204.
//	       Disabling ends all sessions and sign-ins of that desktop user.
//	DELETE /desktop-users/{userId}           -> 204. Refused 409 not_allowed
//	       while the user still opens any desktop (the message names them).
//	POST   /desktop-users/{userId}/password  new one-time portal password -> 200
//	       {success, password} (shown ONCE, Cache-Control: no-store). All
//	       sign-ins of that user end. 503 not_available when it did not persist.
//
// Typed refusals of the desktop domain: 403 not_allowed (the acting member may
// not manage every server the user opens), 404 not_found (feature off, server
// bind, no desktop, missing/foreign desktop user), 409 not_allowed (already on,
// user still opens servers, retry while suspended), 422 invalid_request (with
// field errors), 422 not_available (the server cannot have desktop access),
// 422 weak_password, 503 not_available. APIError preserves status, reason and
// message for every one of them.
//
// Generated passwords are returned ONCE in the enabling response and never
// again by any read: callers must treat them as secrets and must not log them.

// Typed refusal reasons of the desktop domain and of the server-create
// security-group fields (task 356).
const (
	// ReasonDesktopNotAllowed: 403/409 not_allowed (a member may not manage the
	// servers of a desktop user, desktop access is already on, the user still
	// opens servers, retry while suspended).
	ReasonDesktopNotAllowed = "not_allowed"
	// ReasonDesktopInvalidRequest: 422 invalid_request, with field errors.
	ReasonDesktopInvalidRequest = "invalid_request"
	// ReasonDesktopNotAvailable: 422 (the server cannot have desktop access, or
	// desktop was requested at create while the feature is off or the image is
	// not Windows) and 503 (retry when automatic setup is unavailable, or a
	// password that did not persist).
	ReasonDesktopNotAvailable = "not_available"
	// ReasonDesktopWeakPassword: 422 weak_password (a supplied Windows or
	// portal password fails the desktop password rules).
	ReasonDesktopWeakPassword = "weak_password"
	// ReasonSecurityGroupNotAttachable: 422 at server create; a
	// security_group_ids entry does not exist, is global, or belongs to another
	// account. Nothing is created.
	ReasonSecurityGroupNotAttachable = "security_group_not_attachable"
	// ReasonMaxSecurityGroupsExceeded: 422 at server create; more than 10
	// security groups. Nothing is created.
	ReasonMaxSecurityGroupsExceeded = "max_security_groups_exceeded"
)

// desktopPath builds the per-server desktop path.
func desktopPath(instanceID string) string {
	return "/instance/" + url.PathEscape(instanceID) + "/desktop"
}

// GetInstanceDesktop reads the desktop state of one server. It returns the FULL
// envelope (key ""): desktop is null when the server has no desktop, which is
// not an error, so the caller must inspect env["desktop"] itself instead of
// unwrapping it here. A 404 (feature off, unknown/foreign server) is an
// *APIError recognised by IsNotFound.
func (c *Client) GetInstanceDesktop(ctx context.Context, instanceID string) (map[string]any, error) {
	if instanceID == "" {
		return nil, fmt.Errorf("GetInstanceDesktop: empty instance id")
	}
	return c.doItem(ctx, "GET", desktopPath(instanceID), nil, "")
}

// EnableInstanceDesktop enables desktop access on one server (POST
// /instance/{id}/desktop). body carries mode, user and the optional
// username/display_name/admin/windows_username/windows_password/windows_domain
// fields; it is also the re-entry path for existing Windows credentials on an
// already-on existing desktop (user "keep", or the assigned user).
//
// The returned envelope may carry "password" (ONE-TIME portal password, only
// when user="new"; a secret - never log it) and "warning" (an existing Windows
// account replaced another desktop account). The setup itself is asynchronous:
// the call returns once the desktop row is written and preparation is queued;
// poll GetInstanceDesktop (state preparing/ready/attention, busy, needs_reset).
//
// Sent ONCE (doItemOnce): the POST writes a row and may generate a one-time
// password, so a 429/5xx is never replayed - a replay could answer 409
// (already on) or burn the generated password.
func (c *Client) EnableInstanceDesktop(ctx context.Context, instanceID string, body map[string]any) (map[string]any, error) {
	if instanceID == "" {
		return nil, fmt.Errorf("EnableInstanceDesktop: empty instance id")
	}
	return c.doItemOnce(ctx, "POST", desktopPath(instanceID), body, "")
}

// UpdateInstanceDesktop updates the desktop settings of one server (PUT
// /instance/{id}/desktop, body {clipboard: both|in|out|off}). Synchronous; the
// answer is 204 with no body.
func (c *Client) UpdateInstanceDesktop(ctx context.Context, instanceID string, body map[string]any) error {
	if instanceID == "" {
		return fmt.Errorf("UpdateInstanceDesktop: empty instance id")
	}
	return c.doVoid(ctx, "PUT", desktopPath(instanceID), body)
}

// DisableInstanceDesktop disables desktop access on one server (DELETE
// /instance/{id}/desktop): ends live sessions and removes the desktop row (the
// managed Windows account is queued for disable, an existing account is left as
// is). The answer is 204; the desktop is gone from the GET immediately. A 404
// (no desktop) is an *APIError recognised by IsNotFound.
func (c *Client) DisableInstanceDesktop(ctx context.Context, instanceID string) error {
	if instanceID == "" {
		return fmt.Errorf("DisableInstanceDesktop: empty instance id")
	}
	return c.doVoid(ctx, "DELETE", desktopPath(instanceID), nil)
}

// RetryInstanceDesktop queues another desktop setup, or confirms a password
// reset (POST /instance/{id}/desktop/retry, body {reset}). reset:true only
// applies when the desktop needs_reset (attention reason password_mismatch);
// otherwise it is ignored. The answer is 204 and the setup is asynchronous:
// poll GetInstanceDesktop. 409 not_allowed while the server is suspended; 503
// not_available when automatic setup is unavailable for the server.
//
// Sent ONCE: a 5xx cannot prove the setup was not queued.
func (c *Client) RetryInstanceDesktop(ctx context.Context, instanceID string, reset bool) error {
	if instanceID == "" {
		return fmt.Errorf("RetryInstanceDesktop: empty instance id")
	}
	return c.doVoidOnce(ctx, "POST", desktopPath(instanceID)+"/retry", map[string]any{"reset": reset})
}

// EndInstanceDesktopSession ends the live desktop session of one server
// (DELETE /instance/{id}/desktop/session). The answer is 204.
//
// Sent ONCE: a 5xx cannot prove the session was not ended.
func (c *Client) EndInstanceDesktopSession(ctx context.Context, instanceID string) error {
	if instanceID == "" {
		return fmt.Errorf("EndInstanceDesktopSession: empty instance id")
	}
	return c.doVoidOnce(ctx, "DELETE", desktopPath(instanceID)+"/session", nil)
}

// CreateInstanceDesktopPassword creates a new ONE-TIME portal password for the
// desktop user of this server (POST /instance/{id}/desktop/password). All
// sign-ins of that user end and the user must change the password at the next
// sign-in. The returned envelope carries "password" - shown ONCE here, never
// again by any read; a secret, never log it. 404 when the desktop or its
// assigned user is missing; 503 not_available when the password did not
// persist.
//
// Sent ONCE: a replay could burn the first generated password.
func (c *Client) CreateInstanceDesktopPassword(ctx context.Context, instanceID string) (map[string]any, error) {
	if instanceID == "" {
		return nil, fmt.Errorf("CreateInstanceDesktopPassword: empty instance id")
	}
	return c.doItemOnce(ctx, "POST", desktopPath(instanceID)+"/password", nil, "")
}

// SetInstanceDesktopUser gives the server to another desktop user; desktop
// access stays on (PUT /instance/{id}/desktop/user, body {user: "new"|uuid,
// username?, display_name?}). The returned envelope carries "password" ONLY
// when user="new" (ONE-TIME; a secret, never log it); assigning the same user
// changes nothing and returns no password. When the Windows account must be
// re-prepared the change is asynchronous: poll GetInstanceDesktop.
//
// Sent ONCE: a replay with user="new" could create a second desktop user or
// burn the generated password.
func (c *Client) SetInstanceDesktopUser(ctx context.Context, instanceID string, body map[string]any) (map[string]any, error) {
	if instanceID == "" {
		return nil, fmt.Errorf("SetInstanceDesktopUser: empty instance id")
	}
	return c.doItemOnce(ctx, "PUT", desktopPath(instanceID)+"/user", body, "")
}

// DesktopListQuery are the optional filters of GET /desktops. Empty fields are
// omitted from the request.
type DesktopListQuery struct {
	Search        string // server name, hostname, desktop user name/display name, Windows account
	State         string // ready, preparing, attention, in_use (unknown matches nothing)
	DesktopUserID string // UUID
	ProjectID     string // UUID or "unassigned"
}

// ListDesktops returns the account's desktops, oldest first, walking every
// page. The filters of q that are set ride along as query parameters.
func (c *Client) ListDesktops(ctx context.Context, q DesktopListQuery) ([]map[string]any, error) {
	v := url.Values{}
	if q.Search != "" {
		v.Set("search", q.Search)
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	if q.DesktopUserID != "" {
		v.Set("desktop_user_id", q.DesktopUserID)
	}
	if q.ProjectID != "" {
		v.Set("project_id", q.ProjectID)
	}
	path := "/desktops"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	return c.doList(ctx, "GET", path, nil)
}

// DesktopUserListQuery are the optional filters of GET /desktop-users. Empty
// fields are omitted from the request.
type DesktopUserListQuery struct {
	Search string // user name, display name
	Status string // enabled, disabled (unknown matches nothing)
	Totp   string // on, off (unknown matches nothing)
}

// ListDesktopUsers returns the account's desktop users the caller may see,
// walking every page. The filters of q that are set ride along as query
// parameters.
func (c *Client) ListDesktopUsers(ctx context.Context, q DesktopUserListQuery) ([]map[string]any, error) {
	v := url.Values{}
	if q.Search != "" {
		v.Set("search", q.Search)
	}
	if q.Status != "" {
		v.Set("status", q.Status)
	}
	if q.Totp != "" {
		v.Set("totp", q.Totp)
	}
	path := "/desktop-users"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	return c.doList(ctx, "GET", path, nil)
}

// SetDesktopUserStatus enables or disables one desktop user (PUT
// /desktop-users/{userId}/status, body {enabled}). The answer is 204.
// Disabling ends all sessions and sign-ins of that desktop user. 403
// not_allowed when the acting member cannot manage every server the user
// opens. Synchronous.
func (c *Client) SetDesktopUserStatus(ctx context.Context, desktopUserID string, enabled bool) error {
	if desktopUserID == "" {
		return fmt.Errorf("SetDesktopUserStatus: empty desktop user id")
	}
	return c.doVoid(ctx, "PUT", "/desktop-users/"+url.PathEscape(desktopUserID)+"/status", map[string]any{"enabled": enabled})
}

// DeleteDesktopUser deletes one desktop user (DELETE /desktop-users/{userId}).
// The answer is 204. Refused 409 not_allowed while the user still opens any
// desktop; the message names the servers and says to reassign or disable those
// desktops first. Synchronous.
func (c *Client) DeleteDesktopUser(ctx context.Context, desktopUserID string) error {
	if desktopUserID == "" {
		return fmt.Errorf("DeleteDesktopUser: empty desktop user id")
	}
	return c.doVoid(ctx, "DELETE", "/desktop-users/"+url.PathEscape(desktopUserID), nil)
}

// CreateDesktopUserPassword creates a new ONE-TIME portal password for one
// desktop user (POST /desktop-users/{userId}/password). All sign-ins of that
// user end and the user must change the password at the next sign-in. The
// returned envelope carries "password" - shown ONCE here, never again; a
// secret, never log it. 503 not_available when the password did not persist.
//
// Sent ONCE: a replay could burn the first generated password.
func (c *Client) CreateDesktopUserPassword(ctx context.Context, desktopUserID string) (map[string]any, error) {
	if desktopUserID == "" {
		return nil, fmt.Errorf("CreateDesktopUserPassword: empty desktop user id")
	}
	return c.doItemOnce(ctx, "POST", "/desktop-users/"+url.PathEscape(desktopUserID)+"/password", nil, "")
}
