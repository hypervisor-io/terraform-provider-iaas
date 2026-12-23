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
// are done; a failed resize puts the previous plan and price back. The SHOW
// payload has no pending flag, so ResizeManagedDatabaseAndWait follows the tasks.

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
	ReasonCacheTopologyNotSupported   = "cache_topology_not_supported"
	ReasonReplicaNeedsPersistence     = "replica_needs_persistence"
	ReasonReplicaTLSNotSupported      = "replica_tls_not_supported"
	ReasonNodeUpgradeRequired         = "node_upgrade_required"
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
// message, which says when the whole server is restarted or started.
func (c *Client) RestartManagedDatabaseWithMessage(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("RestartManagedDatabase: empty id")
	}
	top, err := c.doItem(ctx, "POST", "/database/"+url.PathEscape(id)+"/restart", nil, "")
	if err != nil {
		return "", err
	}
	message, _ := top["message"].(string)
	return message, nil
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
}

func (e *ResizeFailedError) Error() string {
	return fmt.Sprintf("resize of managed database %s to plan %s failed: the previous plan and price are back; see the database's last_error", e.DatabaseID, e.RequestedPlan)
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
// size is proven. While an earlier change is still pending (task_running,
// resize_pending, restart_pending) the request is sent again every interval. ctx
// bounds the whole call.
//
// The outcome comes from the tasks the resize created. When they cannot be read (a
// token without task access) the database must be idle for twelve intervals.
func (c *Client) ResizeManagedDatabaseAndWait(ctx context.Context, id, planID string, interval time.Duration) (ManagedDatabaseResize, error) {
	var out ManagedDatabaseResize
	if id == "" {
		return out, fmt.Errorf("ResizeManagedDatabase: empty id")
	}
	// Only names the instance whose tasks are followed, so a failed read never
	// stops the resize: the PATCH gives the answer that matters.
	current, _ := c.GetManagedDatabase(ctx, id)
	instanceID, _ := current["instance_id"].(string)
	before, readable := c.resizeTasks(ctx, instanceID)

	var top map[string]any
	var err error
	for {
		top, err = c.doItem(ctx, "PATCH", "/database/"+url.PathEscape(id)+"/resize", map[string]any{"db_plan_id": planID}, "")
		if err == nil {
			break
		}
		if !isPendingChange(err) {
			return out, err
		}
		if waitErr := sleepContext(ctx, interval); waitErr != nil {
			return out, fmt.Errorf("another change of the database did not finish in time, nothing was resized: %w", err)
		}
	}
	out.Message, _ = top["message"].(string)
	restart, _ := top["restart_required"].(bool)

	unconfirmed := func(cause error) (ManagedDatabaseResize, error) {
		return out, &ResizeUnconfirmedError{DatabaseID: id, RequestedPlan: planID, Cause: cause}
	}
	failed := &ResizeFailedError{DatabaseID: id, RequestedPlan: planID}
	quiet, readErrors := 0, 0
	for {
		db, err := c.GetManagedDatabase(ctx, id)
		if err != nil {
			if readErrors++; readErrors > 3 || IsNotFound(err) {
				return unconfirmed(err)
			}
		} else {
			readErrors = 0
			if plan, _ := db["db_plan_id"].(string); plan != "" && plan != planID {
				return out, failed
			}
			open, seen := false, false
			if readable {
				tasks, ok := c.resizeTasks(ctx, instanceID)
				for taskID, status := range tasks {
					if _, old := before[taskID]; old || !ok {
						continue
					}
					seen = true
					switch status {
					case "failed", "cancelled", "canceled":
						return out, failed
					case "done", "completed":
					default:
						open = true
					}
				}
			}
			instance, _ := db["instance"].(map[string]any)
			switch {
			case seen && !open:
				quiet = 12
			case seen || truthy(instance["task_running"]):
				quiet = 0
			default:
				quiet++
			}
			if quiet >= 12 {
				out.Database = db
				out.RestartRequired = restart || ManagedDatabaseRestartRequired(db)
				return out, nil
			}
		}
		if err := sleepContext(ctx, interval); err != nil {
			return unconfirmed(err)
		}
	}
}

// resizeTasks maps the id of every resize task of the database's instance to its
// status. ok is false when the tasks cannot be read.
func (c *Client) resizeTasks(ctx context.Context, instanceID string) (map[string]string, bool) {
	if instanceID == "" {
		return nil, false
	}
	q := url.Values{"instance_id": {instanceID}, "per_page": {"100"}}
	resp, raw, err := c.do(ctx, "GET", "/tasks?"+q.Encode(), nil)
	if err != nil || responseError(resp, raw) != nil {
		return nil, false
	}
	var page struct {
		Data []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &page) != nil {
		return nil, false
	}
	tasks := map[string]string{}
	for _, t := range page.Data {
		if t.Name == "Resizing managed database" || strings.HasPrefix(t.Name, "Modify Disk - ") {
			tasks[t.ID] = t.Status
		}
	}
	return tasks, true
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
