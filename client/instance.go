package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Instance endpoints (verified against the real controller, routes/user_api.php).
//
// The instance is the GOLDEN ASYNC resource and create is TWO-PHASE:
//
//	PHASE 1  CREATE  POST   /cloud-service/instances
//	                 body {location_id,plan_id,vpc_id?,vpc_subnet_id?,hostname?,static_ip_ids?}
//	                 → 200 {success,message,instance:{...full model incl id...}}
//	                 SYNCHRONOUS - records the row only (NO OS, NO task). Capture
//	                 instance.id from the response.
//
//	PHASE 2  DEPLOY  POST   /instance/{id}/deploy
//	                 body {image_id(REQUIRED),ssh_keys?,hostname?,timezone?,cloudcfg?}
//	                 → 200 {success,message,task_id:"<uuid>"}  (task_id is TOP-LEVEL,
//	                 no nested object). ASYNCHRONOUS - deploys the OS via a task.
//	                 NOTE: the ssh keys field is "ssh_keys" (array of ids), NOT
//	                 "ssh_key_id"; "password" is ignored (server force-generates).
//
//	TASK    POLL     GET    /instance/{id}/task/{taskId}
//	                 → {logs:[...],task:{...,status,progress}}; the create waiter
//	                 converges on task.status == "completed" (fail: "failed").
//
//	SHOW    GET    /instance/{id}              → BARE instance model (no envelope,
//	                 no success wrapper); 404 when absent/not-owned. Appended:
//	                 primary_public_ip{ip}, primary_private_ip, primary_vpc_ip,
//	                 task_running. vnc_password is CLEARTEXT here (Sensitive!).
//
//	UPDATE  PATCH  /instance/{id}              body {display_name?,hostname?,notes?,boot?}
//	                 → 200 {success,message,instance:{...}}. METADATA only, SYNC,
//	                 no task; plan/location/image/network are NOT mutable here.
//
//	DELETE  DELETE /cloud-service/instances/{id} → 200 {success}; the slave
//	                 finalizes asynchronously and the row soft-deletes later, so the
//	                 resource converges by polling SHOW until 404. A failure (e.g.
//	                 protection_enabled) is signalled with success:false at 200.
//
// Writes may return typed non-2xx refusals, including 422 capacity errors
// carrying a machine-readable reason. Legacy success:false envelopes are also
// rejected by doItem/doVoid. APIError preserves the reason for both consumers.

// ListCSInstances returns every instance visible to the token. The INDEX route
// GET /instances returns a raw Laravel paginator ({data:[...], current_page,
// last_page, ...}), so doList auto-paginates and accumulates all pages. There
// is no envelope key and no success flag on this read path.
//
// This read has no matching Terraform resource/data-source (the provider works
// per-id), so it exists purely for the MCP server's user.instance.list tool;
// it is additive and referenced by nothing else in the provider.
func (c *Client) ListCSInstances(ctx context.Context) ([]map[string]any, error) {
	return c.doList(ctx, "GET", "/instances", nil)
}

// CreateCSInstance performs PHASE 1: it records the instance row from the
// supplied body and returns the full instance object (with its id) under key
// "instance". This call is synchronous and does NOT deploy an OS - call
// DeployInstance next with the returned id.
//
// 3397-CREATE-IDEM: the create carries an Idempotency-Key (a fresh UUID per call).
// The transport re-sends the SAME key when the call times out, the connection
// breaks or the panel answers 429 or 5xx, and waits out 409 idempotency_in_progress
// (the first request is still running), so a retry is replayed by the panel's
// idempotency.strict middleware instead of recording a second, billed instance.
// Limits: the panel keeps the record in its cache only (a panel update or cache
// flush between the first request and the retry drops it), a refusal releases the
// key, and a create that fails every retry can still leave an instance the state
// does not know; the next apply uses a new key.
func (c *Client) CreateCSInstance(ctx context.Context, body map[string]any) (map[string]any, error) {
	return c.CreateCSInstanceWithKey(ctx, body, "")
}

// CreateCSInstanceWithKey is CreateCSInstance with a caller-chosen
// Idempotency-Key (a fresh UUID when idemKey is empty). A caller that retries the
// whole call itself (an MCP tool call replayed by its client) passes the same key.
func (c *Client) CreateCSInstanceWithKey(ctx context.Context, body map[string]any, idemKey string) (map[string]any, error) {
	if idemKey == "" {
		idemKey = newUUIDv4()
	}
	return c.doItemWithHeaders(ctx, "POST", "/cloud-service/instances", body, "instance", map[string]string{
		"Idempotency-Key": idemKey,
	})
}

// CreateCSInstanceEnvelopeWithKey is CreateCSInstanceWithKey but returns the FULL
// create envelope (key "") instead of just the "instance" sub-object. The
// envelope carries {success, message, instance:{id}, desktop?}. It is the create
// seam a caller uses when it sent the optional create-time "desktop" object and
// must read the top-level "desktop" the platform adds on success - whose
// "password" is a ONE-TIME portal password (only when a new desktop user was
// created) that no later GET returns, so it must be captured here. The
// Idempotency-Key handling is identical to CreateCSInstanceWithKey.
func (c *Client) CreateCSInstanceEnvelopeWithKey(ctx context.Context, body map[string]any, idemKey string) (map[string]any, error) {
	if idemKey == "" {
		idemKey = newUUIDv4()
	}
	return c.doItemWithHeaders(ctx, "POST", "/cloud-service/instances", body, "", map[string]string{
		"Idempotency-Key": idemKey,
	})
}

// DeployInstance performs PHASE 2: it deploys the OS onto an already-created
// instance and returns the bare envelope carrying the top-level task_id. The
// caller reads obj["task_id"] and polls GetInstanceTask until the task completes.
//
// The envelope has no nested object, so key "" returns the top-level map.
func (c *Client) DeployInstance(ctx context.Context, id string, body map[string]any) (map[string]any, error) {
	if id == "" {
		return nil, fmt.Errorf("DeployInstance: empty id")
	}
	return c.doItem(ctx, "POST", "/instance/"+url.PathEscape(id)+"/deploy", body, "")
}

// GetInstance fetches a single instance by id. SHOW returns the BARE instance
// model (no envelope), so key "" returns the top-level map unchanged. A 404 is
// returned as an *APIError recognised by IsNotFound (used by Read drift-handling
// and by the DELETE convergence waiter).
func (c *Client) GetInstance(ctx context.Context, id string) (map[string]any, error) {
	return c.doItem(ctx, "GET", "/instance/"+url.PathEscape(id), nil, "")
}

// GetInstanceTask fetches the deploy task for an instance and returns the
// unwrapped "task" object (carrying the authoritative status the create waiter
// converges on: "completed" = ready, "failed" = terminal).
func (c *Client) GetInstanceTask(ctx context.Context, instanceID, taskID string) (map[string]any, error) {
	path := "/instance/" + url.PathEscape(instanceID) + "/task/" + url.PathEscape(taskID)
	return c.doItem(ctx, "GET", path, nil, "task")
}

// UpdateInstance patches instance metadata (display_name, hostname, notes, boot).
// The PATCH is synchronous and the response wraps the refreshed object under key
// "instance". plan/location/image/network are immutable here.
func (c *Client) UpdateInstance(ctx context.Context, id string, fields map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "PATCH", "/instance/"+url.PathEscape(id), fields, "instance")
}

// RescueInstance enters or exits rescue mode (POST /instance/{id}/rescue,
// body {enable: bool}). Verified against UserApi\InstanceController::rescue()
// + InstanceService::rescue() at Master commit 8eb77dcfe: the response is a
// BARE envelope (no nested object key) carrying {success, message, task_id,
// rescue:{active,since,username,password}} on success (200) — the caller
// polls task_id via GetInstanceTask the same way Create polls the deploy
// task. A guard failure (already active/inactive, suspended, no task
// running, unsupported hypervisor, etc.) is a 409 with {success:false,
// message}, which doItem surfaces as an *APIError.
func (c *Client) RescueInstance(ctx context.Context, id string, enable bool) (map[string]any, error) {
	if id == "" {
		return nil, fmt.Errorf("RescueInstance: empty id")
	}
	body := map[string]any{"enable": enable}
	return c.doItem(ctx, "POST", "/instance/"+url.PathEscape(id)+"/rescue", body, "")
}

// SetInstanceFirmware sets the stored firmware of an instance (POST /instance/{id}/firmware/{firmware}, firmware
// bios or uefi). The change is synchronous in the panel's data and takes effect at the next stop and start (KVM) or
// the next deploy or rebuild (Proxmox). A refusal (invalid firmware, unsupported by the host) is an *APIError.
func (c *Client) SetInstanceFirmware(ctx context.Context, id, firmware string) error {
	if id == "" {
		return fmt.Errorf("SetInstanceFirmware: empty id")
	}
	if firmware != "bios" && firmware != "uefi" {
		return fmt.Errorf("SetInstanceFirmware: firmware must be bios or uefi, got %q", firmware)
	}
	return c.doVoid(ctx, "POST", "/instance/"+url.PathEscape(id)+"/firmware/"+url.PathEscape(firmware), nil)
}

// ReasonDeleteDispatchUnconfirmed is the typed 503 of an instance delete whose
// dispatch to the node could not be confirmed: treat it as accepted and poll.
const ReasonDeleteDispatchUnconfirmed = "delete_dispatch_unconfirmed"

// DeleteCSInstance enqueues deletion of an instance. The DELETE is asynchronous
// (the slave finalizes and the row soft-deletes later), so the resource converges
// by polling GetInstance until IsNotFound. A failure (e.g. protection_enabled) is
// signalled with a typed 409 (delete_refused, instance_protected, instance_migrating),
// 502 node_refused or 503 node_unavailable; an older panel answers 200 success:false,
// which is still surfaced as an error.
//
// A 409 with reason delete_in_progress is NOT an error: a delete of this instance
// is already running (the panel retries it on its own), nothing was started or
// changed, and the caller that wants the instance gone keeps waiting for it.
func (c *Client) DeleteCSInstance(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("DeleteCSInstance: empty id")
	}
	// Sent ONCE: a 5xx does not prove the destroy never started, so it is never
	// replayed here (only the typed busy 409 answers are waited out).
	err := c.doVoidOnce(ctx, "DELETE", "/cloud-service/instances/"+url.PathEscape(id), nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.Status == http.StatusConflict && apiErr.Reason == ReasonDeleteInProgress {
			return nil
		}
		// 503 delete_dispatch_unconfirmed: accepted, the node may already be
		// deleting; the caller polls until the instance is gone or delete_state
		// is failed. Other typed refusals (409 delete_refused, instance_protected,
		// instance_migrating; 502 node_refused; 503 node_unavailable) are errors.
		if apiErr.Status == http.StatusServiceUnavailable && apiErr.Reason == ReasonDeleteDispatchUnconfirmed {
			return nil
		}
	}
	return err
}

// InstanceDeleteError is the terminal answer of an instance delete the panel
// gave up on: the instance object carries delete_state "failed" and a plain
// delete_error, and the instance is still there and usable.
type InstanceDeleteError struct {
	ID       string
	Message  string // delete_error, the panel's plain sentence
	Reason   string // delete_reason, when present
	Attempts int    // delete_attempts, when present
}

func (e *InstanceDeleteError) Error() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "instance %s delete failed: %s", e.ID, e.Message)
	if e.Reason != "" {
		fmt.Fprintf(&sb, " (reason: %s)", e.Reason)
	}
	if e.Attempts > 0 {
		fmt.Fprintf(&sb, " after %d attempts", e.Attempts)
	}
	sb.WriteString(". The instance still exists and keeps running. Sending the delete again starts a new attempt (run terraform apply or destroy again).")
	return sb.String()
}

// InstanceDeleteFailure inspects a GetInstance object: it returns an
// *InstanceDeleteError when delete_state is "failed", nil for null or
// "deleting" (keep waiting) and for an instance without the field.
func InstanceDeleteFailure(id string, obj map[string]any) error {
	if state, _ := obj["delete_state"].(string); state != "failed" {
		return nil
	}
	e := &InstanceDeleteError{ID: id}
	e.Message, _ = obj["delete_error"].(string)
	if e.Message == "" {
		e.Message = "the platform reported no reason"
	}
	e.Reason, _ = obj["delete_reason"].(string)
	switch n := obj["delete_attempts"].(type) {
	case float64:
		e.Attempts = int(n)
	case json.Number:
		v, _ := n.Int64()
		e.Attempts = int(v)
	}
	return e
}
