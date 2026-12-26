package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Managed cache (Valkey and Redis) and size-change behaviour of managed databases.
//
// Create takes three extra optional fields for the cache engines:
//
//	cache_topology    standalone (the only accepted value)
//	persistence_mode  rdb (default) | rdb+aof | none
//	tls_mode          optional (default) | required; a public subnet is always required
//
// A cache with tls_mode "required" listens on CacheTLSPort only, while the row's
// "port" field stays 6379: use ManagedDatabaseConnectionPort.
//
// A resize is only queued by the API. The new plan is billed when its node tasks
// are done; a failed resize puts the previous plan and price back. Every database
// response carries resize_pending: true while db_plan_id is not proven. An older
// panel does not send it.

// CacheTLSPort is the port of a cache that requires TLS.
const CacheTLSPort = 6380

// Typed 409 refusals of a managed database restart or resize, and of plan deletion.
const (
	ReasonTaskRunning            = "task_running"
	ReasonDatabaseBusy           = "database_busy"
	ReasonResizePending          = "resize_pending"
	ReasonRestartPending         = "restart_pending"
	ReasonDatabaseSuspended      = "database_suspended"
	ReasonInsufficientHostMemory = "insufficient_host_memory"
	ReasonRestartRefused         = "restart_refused"
	ReasonStartRefused           = "start_refused"
	ReasonPlanInUse              = "plan_in_use"
)

// Typed refusals of the cache engines.
const (
	ReasonCacheNotSupportedOnLocation = "cache_not_supported_on_location"
	// Kept for callers that import it; no route answers cache_topology_not_supported in 3.5.5.
	ReasonCacheTopologyNotSupported   = "cache_topology_not_supported"
	ReasonReplicaNeedsPersistence     = "replica_needs_persistence"
	ReasonReplicaTLSNotSupported      = "replica_tls_not_supported"
	ReasonNodeUpgradeRequired         = "node_upgrade_required"
	ReasonRestartConfirmationRequired = "restart_confirmation_required"
	ReasonUpgradeInProgress           = "upgrade_in_progress"
	ReasonPolicyInUse                 = "policy_in_use"
	ReasonParameterGroupInUse         = "parameter_group_in_use"
)

// IsCacheEngine reports whether engine is one of the cache engines.
func IsCacheEngine(engine string) bool { return engine == "valkey" || engine == "redis" }

// ManagedDatabaseConnectionPort is the port clients connect to: CacheTLSPort for a
// cache that requires TLS, else the row's port. ok is false when neither is known.
func ManagedDatabaseConnectionPort(db map[string]any) (int, bool) {
	engine, _ := db["engine"].(string)
	if mode, _ := db["tls_mode"].(string); mode == "required" && IsCacheEngine(engine) {
		return CacheTLSPort, true
	}
	switch p := db["port"].(type) {
	case float64:
		return int(p), true
	case int:
		return p, true
	}
	return 0, false
}

// ManagedDatabaseRestartRequired reports whether a new size waits for a restart of
// the database server (the nested instance's pending_restart).
func ManagedDatabaseRestartRequired(db map[string]any) bool {
	instance, _ := db["instance"].(map[string]any)
	return truthy(instance["pending_restart"])
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	}
	return false
}

// RestartManagedDatabaseWithMessage is RestartManagedDatabase returning the panel's
// message, which says when the whole server is restarted or started. Sent in a
// single attempt so a transient 5xx never restarts the engine multiple times.
func (c *Client) RestartManagedDatabaseWithMessage(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("RestartManagedDatabase: empty id")
	}
	top, err := c.doItemOnce(ctx, "POST", "/database/"+url.PathEscape(id)+"/restart", nil, "")
	if err != nil {
		return "", err
	}
	message, _ := top["message"].(string)
	return message, nil
}

// ManagedDatabaseResizePending reports whether the shown plan is not proven yet.
// known is false on an older panel, which does not send the field.
func ManagedDatabaseResizePending(db map[string]any) (pending, known bool) {
	v, known := db["resize_pending"]
	return truthy(v), known
}

// ManagedDatabaseResize is the outcome of a resize that finished.
type ManagedDatabaseResize struct {
	Database        map[string]any
	RestartRequired bool
	Message         string
}

// ResizeFailedError is a resize the panel accepted and then took back: the
// previous plan and price are in effect.
type ResizeFailedError struct {
	DatabaseID    string
	RequestedPlan string
	// Reason is the failed task's message, else the database's last_error.
	Reason string
}

func (e *ResizeFailedError) Error() string {
	msg := fmt.Sprintf("resize of managed database %s to plan %s failed: the previous plan and price are back", e.DatabaseID, e.RequestedPlan)
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	return msg
}

// ResizeUnconfirmedError is a resize the panel accepted whose outcome was not
// known before the wait ended.
type ResizeUnconfirmedError struct {
	DatabaseID    string
	RequestedPlan string
	Cause         error
}

func (e *ResizeUnconfirmedError) Error() string {
	return fmt.Sprintf("resize of managed database %s to plan %s was accepted but its outcome is not known yet (it may still fail and go back to the previous plan); read the database again later: %v", e.DatabaseID, e.RequestedPlan, e.Cause)
}

func (e *ResizeUnconfirmedError) Unwrap() error { return e.Cause }

// ResizeManagedDatabaseAndWait resizes a database and returns only once the new
// size is proven (resize_pending false with the requested plan). While an earlier
// change is still pending (task_running, resize_pending, restart_pending) the
// request is sent again every interval; a resize to the same plan that is already
// pending is only waited for. ctx bounds the whole call.
//
// An older panel sends no resize_pending: there the database must keep the plan
// and be idle for twelve intervals.
func (c *Client) ResizeManagedDatabaseAndWait(ctx context.Context, id, planID string, interval time.Duration) (ManagedDatabaseResize, error) {
	var out ManagedDatabaseResize
	if id == "" {
		return out, fmt.Errorf("ResizeManagedDatabase: empty id")
	}
	// A failed read never stops the resize: the PATCH gives the answer that matters.
	current, _ := c.GetManagedDatabase(ctx, id)
	instanceID, _ := current["instance_id"].(string)
	// Failures that are already there, so a reason is never taken from an old resize.
	before := c.failedResizeTasks(ctx, instanceID)

	restart := false
	if pending, _ := ManagedDatabaseResizePending(current); !pending || current["db_plan_id"] != planID {
		var top map[string]any
		var err error
		for {
			top, err = c.doItemOnce(ctx, "PATCH", "/database/"+url.PathEscape(id)+"/resize", map[string]any{"db_plan_id": planID}, "")
			if err == nil {
				break
			}
			if !isPendingChange(err) {
				return out, err
			}
			if waitErr := sleepContext(ctx, interval); waitErr != nil {
				return out, fmt.Errorf("another change of the database did not finish in time, nothing was resized (%w): %v", waitErr, err)
			}
		}
		out.Message, _ = top["message"].(string)
		restart, _ = top["restart_required"].(bool)
	}

	unconfirmed := func(cause error) (ManagedDatabaseResize, error) {
		return out, &ResizeUnconfirmedError{DatabaseID: id, RequestedPlan: planID, Cause: cause}
	}
	quiet, readErrors := 0, 0
	for {
		db, err := c.GetManagedDatabase(ctx, id)
		if err != nil {
			if readErrors++; readErrors > 3 || IsNotFound(err) {
				return unconfirmed(err)
			}
		} else {
			pending, known := ManagedDatabaseResizePending(db)
			plan, _ := db["db_plan_id"].(string)
			if plan == "" {
				if readErrors++; readErrors > 3 {
					return unconfirmed(fmt.Errorf("managed database response omitted db_plan_id"))
				}
			} else {
				readErrors = 0
				// The plan and the flag change together, so a different plan is final.
				if plan != planID && !pending {
					failed := &ResizeFailedError{DatabaseID: id, RequestedPlan: planID}
					failed.Reason, _ = db["last_error"].(string)
					for taskID, message := range c.failedResizeTasks(ctx, instanceID) {
						if _, old := before[taskID]; !old && message != "" {
							failed.Reason = message
						}
					}
					return out, failed
				}
				instance, _ := db["instance"].(map[string]any)
				switch {
				case known && !pending:
					out.Database = db
					out.RestartRequired = restart || ManagedDatabaseRestartRequired(db)
					return out, nil
				case known || truthy(instance["task_running"]):
					quiet = 0
				default:
					quiet++
				}
				// Require twelve complete idle intervals after the first idle observation.
				if quiet > 12 {
					out.Database = db
					out.RestartRequired = restart || ManagedDatabaseRestartRequired(db)
					return out, nil
				}
			}
		}
		if err := sleepContext(ctx, interval); err != nil {
			return unconfirmed(err)
		}
	}
}

// failedResizeTasks maps the id of every failed resize task of the database's
// instance to its message. Only used to say why a resize failed: a token without
// task access just gets no message from here.
func (c *Client) failedResizeTasks(ctx context.Context, instanceID string) map[string]string {
	failed := map[string]string{}
	if instanceID == "" {
		return failed
	}
	q := url.Values{"instance_id": {instanceID}, "status": {"failed"}, "per_page": {"100"}}
	resp, raw, err := c.do(ctx, "GET", "/tasks?"+q.Encode(), nil)
	if err != nil || responseError(resp, raw) != nil {
		return failed
	}
	var page struct {
		Data []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &page) != nil {
		return failed
	}
	for _, t := range page.Data {
		if t.Name == "Resizing managed database" || strings.HasPrefix(t.Name, "Modify Disk - ") {
			failed[t.ID] = t.Message
		}
	}
	return failed
}

func isPendingChange(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 409 {
		return false
	}
	switch apiErr.Reason {
	case ReasonTaskRunning, ReasonResizePending, ReasonRestartPending:
		return true
	}
	return false
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
