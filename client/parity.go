package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// Parity methods: additive client methods for the MCP server's coverage-parity
// tools (user API endpoints that had no client method yet). Verified against
// Master routes/user_api.php + the UserApi controllers. The OpenTofu provider
// does not call these; they exist so the MCP tool surface reaches provider
// parity (spec 17). Grouped here to keep the addition reviewable in one place.

// idemKeyOrNew returns idemKey, or a fresh UUID when empty, so an idempotent
// write is never sent without a key (mirrors the k8s create/delete pattern).
func idemKeyOrNew(idemKey string) string {
	if idemKey == "" {
		return newUUIDv4()
	}
	return idemKey
}

// namedList fetches an endpoint whose success body is {key: [ ...objects... ]}
// (a bare Eloquent collection under a named key, not a paginator) and returns
// the array. An absent/mistyped key yields an empty slice, not an error.
func (c *Client) namedList(ctx context.Context, method, path, key string) ([]map[string]any, error) {
	env, err := c.doItem(ctx, method, path, nil, "")
	if err != nil {
		return nil, err
	}
	return objSlice(env[key]), nil
}

// namedPaginatorList fetches an endpoint whose success body nests a Laravel
// paginator under a named key ({key: {data: [...], current_page, ...}}) and
// returns every page's data (GET walks all pages via listNamedPaginator).
func (c *Client) namedPaginatorList(ctx context.Context, method, path, key string) ([]map[string]any, error) {
	if method == "GET" {
		return c.listNamedPaginatorOpt(ctx, path, key, true)
	}
	env, err := c.doItem(ctx, method, path, nil, "")
	if err != nil {
		return nil, err
	}
	pag, _ := env[key].(map[string]any)
	if pag == nil {
		return []map[string]any{}, nil
	}
	return objSlice(pag["data"]), nil
}

// objSlice coerces a decoded JSON array value ([]any of maps) into
// []map[string]any, dropping non-objects.
func objSlice(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func inst(id string) string { return "/instance/" + url.PathEscape(id) }
func k8s(id string) string  { return "/kubernetes/cluster/" + url.PathEscape(id) }
func lb(id string) string   { return "/load-balancer/" + url.PathEscape(id) }
func vol(id string) string  { return "/storage/volume/" + url.PathEscape(id) }
func db(id string) string   { return "/database/" + url.PathEscape(id) }

// ── managed database actions ─────────────────────────────────────────────────

func (c *Client) BackupManagedDatabase(ctx context.Context, id string) (map[string]any, error) {
	return c.doItemOnce(ctx, "POST", db(id)+"/backup", nil, "backup")
}

// BackupManagedDatabaseOfType takes an on-demand backup of the given type ("full" or
// "incremental"). An empty type sends no body, which the server treats as a full backup.
// For MySQL and MariaDB, an incremental whose latest full backup cannot be built on is
// taken as a full backup and the message says so; any other incremental that cannot be
// taken answers 409 with a reason (nothing is started).
// Full and incremental backups also refuse with 409 backup_in_progress while a
// backup is pending/in_progress, database_busy for nonterminal source VM work,
// restore_not_activated, recovery_in_progress, or pitr_reopen_in_progress.
// Requests are sent once: transport/5xx/invalid acknowledgements can leave the
// server reservation pending. Inspect database backups/tasks before trying again.
func (c *Client) BackupManagedDatabaseOfType(ctx context.Context, id, backupType string) (map[string]any, error) {
	switch backupType {
	case "":
		return c.BackupManagedDatabase(ctx, id)
	case "full", "incremental":
	default:
		return nil, fmt.Errorf("backup_type must be full or incremental, got %q", backupType)
	}
	return c.doItemOnce(ctx, "POST", db(id)+"/backup", map[string]any{"backup_type": backupType}, "backup")
}

func (c *Client) PromoteManagedDatabase(ctx context.Context, id string) error {
	return c.doVoidOnce(ctx, "POST", db(id)+"/promote", nil)
}

func (c *Client) RestoreManagedDatabase(ctx context.Context, id string, body map[string]any) error {
	return wrapUncertainWrite("managed database restore", c.doVoidOnce(ctx, "POST", db(id)+"/restore", body))
}

func (c *Client) RestoreManagedDatabasePitr(ctx context.Context, id string, body map[string]any) error {
	return wrapUncertainWrite("managed database point-in-time restore", c.doVoidOnce(ctx, "POST", db(id)+"/restore-pitr", body))
}

func (c *Client) RetryManagedDatabasePitr(ctx context.Context, id string) error {
	return c.RetryManagedDatabasePitrWithOptions(ctx, id, false)
}

// RetryManagedDatabasePitrWithOptions retries PITR configuration on a managed
// database in a single attempt. confirm_restart is sent when true; omitting it
// causes the API to return 409 restart_confirmation_required.
func (c *Client) RetryManagedDatabasePitrWithOptions(ctx context.Context, id string, confirmRestart bool) error {
	var body any
	if confirmRestart {
		body = map[string]any{"confirm_restart": true}
	}
	return c.doVoidOnce(ctx, "POST", db(id)+"/retry-pitr", body)
}

func (c *Client) ApplyDatabaseParameterGroup(ctx context.Context, id string, body map[string]any) error {
	_, err := c.ApplyDatabaseParameterGroupWithResult(ctx, id, body)
	return err
}

// ApplyDatabaseParameterGroupWithResult applies a parameter group in a single
// attempt (never replays on 5xx/lost reply because restart="now" restarts the
// engine) and returns the response envelope (including restart_pending).
func (c *Client) ApplyDatabaseParameterGroupWithResult(ctx context.Context, id string, body map[string]any) (map[string]any, error) {
	return c.doItemOnce(ctx, "PATCH", db(id)+"/parameter-group", body, "")
}

// ── backup policy actions ────────────────────────────────────────────────────

func (c *Client) ResetInstanceBackupPolicyFailures(ctx context.Context, id string) error {
	return c.doVoid(ctx, "POST", "/backup-policy/"+url.PathEscape(id)+"/reset-failures", nil)
}

func (c *Client) ResetDBBackupPolicyFailures(ctx context.Context, id string) error {
	return c.doVoid(ctx, "POST", "/networking/db-backup-policy/"+url.PathEscape(id)+"/reset-failures", nil)
}

// TestDBBackupPolicyConnection runs a live S3 connectivity check. Returns the
// bare {success,message} envelope (200 on success, 422 on failure).
func (c *Client) TestDBBackupPolicyConnection(ctx context.Context, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", "/networking/db-backup-policies/test-connection", body, "")
}

// ── volume backup / snapshot restore (async: returns a "queue" tracker) ──────

// CreateVolumeBackup is sent in ONE attempt (a replay would start a second
// backup); wrap it in volumeop.Admit to wait out the gate's transient
// refusals (409 volume_busy, 429 volume_cooldown with Retry-After, 429
// account_inflight_limit).
func (c *Client) CreateVolumeBackup(ctx context.Context, volumeID string, body map[string]any) (map[string]any, error) {
	return c.doItemOnce(ctx, "POST", vol(volumeID)+"/backup", body, "queue")
}

func (c *Client) DeleteVolumeBackup(ctx context.Context, volumeID, backupID string) (map[string]any, error) {
	return c.doItem(ctx, "DELETE", vol(volumeID)+"/backup/"+url.PathEscape(backupID), nil, "queue")
}

func (c *Client) RestoreVolumeBackup(ctx context.Context, volumeID, backupID string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", vol(volumeID)+"/backup/"+url.PathEscape(backupID)+"/restore", body, "queue")
}

func (c *Client) RestoreVolumeSnapshot(ctx context.Context, volumeID, snapshotID string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", vol(volumeID)+"/snapshot/"+url.PathEscape(snapshotID)+"/restore", body, "queue")
}

// ── kubernetes worker / cluster actions (idempotency.user) ───────────────────

func (c *Client) idemItem(ctx context.Context, method, path string, body any, key, idemKey string) (map[string]any, error) {
	return c.doItemWithHeaders(ctx, method, path, body, key, map[string]string{"Idempotency-Key": idemKeyOrNew(idemKey)})
}

func (c *Client) AcknowledgeK8sClusterError(ctx context.Context, clusterID, idemKey string) (map[string]any, error) {
	return c.idemItem(ctx, "POST", k8s(clusterID)+"/acknowledge-error", nil, "", idemKey)
}

func (c *Client) AcknowledgeK8sKubeconfig(ctx context.Context, clusterID, idemKey string) (map[string]any, error) {
	return c.idemItem(ctx, "POST", k8s(clusterID)+"/kubeconfig/acknowledge", nil, "", idemKey)
}

func (c *Client) CancelK8sPoolPending(ctx context.Context, clusterID, poolID string, body map[string]any, idemKey string) (map[string]any, error) {
	return c.idemItem(ctx, "POST", k8s(clusterID)+"/pool/"+url.PathEscape(poolID)+"/cancel-pending", body, "vm_ref", idemKey)
}

func (c *Client) ReassignK8sPool(ctx context.Context, clusterID, poolID string, body map[string]any, idemKey string) (map[string]any, error) {
	// Response carries default_pool_id as a scalar, so return the bare envelope.
	return c.idemItem(ctx, "POST", k8s(clusterID)+"/pool/"+url.PathEscape(poolID)+"/reassign", body, "", idemKey)
}

func (c *Client) DeleteK8sWorkerNode(ctx context.Context, clusterID, nodeName, idemKey string) (map[string]any, error) {
	return c.idemItem(ctx, "DELETE", k8s(clusterID)+"/worker/"+url.PathEscape(nodeName), nil, "", idemKey)
}

func (c *Client) ToggleK8sWorkersAutoscaling(ctx context.Context, clusterID string, body map[string]any, idemKey string) (map[string]any, error) {
	return c.idemItem(ctx, "POST", k8s(clusterID)+"/workers/autoscaling", body, "cluster", idemKey)
}

func (c *Client) UpdateK8sWorkersLabels(ctx context.Context, clusterID string, body map[string]any, idemKey string) (map[string]any, error) {
	return c.idemItem(ctx, "PATCH", k8s(clusterID)+"/workers/labels", body, "", idemKey)
}

func (c *Client) ScaleK8sWorkers(ctx context.Context, clusterID string, body map[string]any, idemKey string) (map[string]any, error) {
	return c.idemItem(ctx, "POST", k8s(clusterID)+"/workers/scale", body, "", idemKey)
}

// ── load balancer actions ────────────────────────────────────────────────────

func (c *Client) ListLBSecurityGroupRules(ctx context.Context, lbID, sgID string) ([]map[string]any, error) {
	return c.namedList(ctx, "GET", lb(lbID)+"/security-group/"+url.PathEscape(sgID)+"/rules", "rules")
}

func (c *Client) AddLBSecurityGroupRule(ctx context.Context, lbID, sgID string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", lb(lbID)+"/security-group/"+url.PathEscape(sgID)+"/rules", body, "rule")
}

func (c *Client) DeleteLBSecurityGroupRule(ctx context.Context, lbID, sgID, ruleID string) error {
	return c.doVoid(ctx, "DELETE", lb(lbID)+"/security-group/"+url.PathEscape(sgID)+"/rule/"+url.PathEscape(ruleID), nil)
}

func (c *Client) SyncLoadBalancer(ctx context.Context, lbID string) error {
	return c.doVoid(ctx, "POST", lb(lbID)+"/sync", nil)
}

// ── catalog reads ────────────────────────────────────────────────────────────

func (c *Client) ListDbPlans(ctx context.Context) ([]map[string]any, error) {
	return c.namedList(ctx, "GET", "/db/plans", "plans")
}

func (c *Client) ListLbPlans(ctx context.Context) ([]map[string]any, error) {
	return c.namedList(ctx, "GET", "/load-balancer/plans", "plans")
}

func (c *Client) ListLbLocations(ctx context.Context) ([]map[string]any, error) {
	return c.namedList(ctx, "GET", "/load-balancer/locations", "locations")
}

func (c *Client) ListVpcLocations(ctx context.Context) ([]map[string]any, error) {
	return c.namedList(ctx, "GET", "/vpc/locations", "locations")
}

func (c *Client) ListVpnGwPlans(ctx context.Context) ([]map[string]any, error) {
	return c.namedList(ctx, "GET", "/vpn-gateway/plans", "plans")
}

// ListCurrencies returns the CS currencies (a bare Laravel paginator).
func (c *Client) ListCurrencies(ctx context.Context) ([]map[string]any, error) {
	return c.doList(ctx, "GET", "/cloud-service/currencies", nil)
}

// ── vpn gateway list / retry ─────────────────────────────────────────────────

func (c *Client) ListVpnGateways(ctx context.Context) ([]map[string]any, error) {
	return c.namedPaginatorList(ctx, "GET", "/vpn-gateways", "gateways")
}

// RetryVpnGateway force-redeploys a gateway stuck in "error"; returns the fresh
// gateway (in deploying state).
func (c *Client) RetryVpnGateway(ctx context.Context, id string) (map[string]any, error) {
	return c.doItem(ctx, "POST", "/vpn-gateway/"+url.PathEscape(id)+"/retry", nil, "gateway")
}

// ── tasks ────────────────────────────────────────────────────────────────────

func (c *Client) ListTasks(ctx context.Context) ([]map[string]any, error) {
	return c.doList(ctx, "GET", "/tasks", nil)
}

func (c *Client) DeleteTask(ctx context.Context, id string) error {
	return c.doVoid(ctx, "DELETE", "/task/"+url.PathEscape(id), nil)
}

// ── misc single actions ──────────────────────────────────────────────────────

func (c *Client) AcknowledgeAlertRule(ctx context.Context, id string) error {
	return c.doVoid(ctx, "POST", "/alert-rule/"+url.PathEscape(id)+"/acknowledge", nil)
}

func (c *Client) TestNotificationChannel(ctx context.Context, id string) error {
	return c.doVoid(ctx, "POST", "/notification-channel/"+url.PathEscape(id)+"/test", nil)
}

// GenerateSSHKey asks the server to generate a keypair. The response carries the
// stored ssh_key AND the private_key exactly once (never persisted).
func (c *Client) GenerateSSHKey(ctx context.Context, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", "/ssh-key/generate", body, "")
}

// GetS3BucketObjectPublicUrl returns {success,url}; the tool reads the "url".
func (c *Client) GetS3BucketObjectPublicUrl(ctx context.Context, bucketID string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", "/object-storage/bucket/"+url.PathEscape(bucketID)+"/object/public-url", body, "")
}

func dnsRec(zoneID, rsID, recID string) string {
	return "/dns-zone/" + url.PathEscape(zoneID) + "/record-set/" + url.PathEscape(rsID) + "/record/" + url.PathEscape(recID)
}

func (c *Client) SetDnsRecordHealthCheck(ctx context.Context, zoneID, rsID, recID string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", dnsRec(zoneID, rsID, recID)+"/health-check", body, "health_check")
}

func (c *Client) DeleteDnsRecordHealthCheck(ctx context.Context, zoneID, rsID, recID string) error {
	return c.doVoid(ctx, "DELETE", dnsRec(zoneID, rsID, recID)+"/health-check", nil)
}

// ToggleDnsRecord flips the record's enabled flag; returns {success,message,enabled}.
func (c *Client) ToggleDnsRecord(ctx context.Context, zoneID, rsID, recID string) (map[string]any, error) {
	return c.doItem(ctx, "POST", dnsRec(zoneID, rsID, recID)+"/toggle", nil, "")
}

// ── docker deployment control ────────────────────────────────────────────────

// Docker controls preserve typed 409 git_deployment_in_progress while source work
// is active and 403 insufficient_scope without git_apps:write on a Git source row.
// Retrying a Git source row through compose returns git_source_retry_unsupported;
// use the Git application workflow instead. These refusals are never replayed.

func (c *Client) RetryDockerDeployment(ctx context.Context, instanceID, deploymentID string) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(instanceID)+"/docker/"+url.PathEscape(deploymentID)+"/retry", nil, "")
}

func (c *Client) CheckDockerDeploymentStatus(ctx context.Context, instanceID, deploymentID string) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(instanceID)+"/docker/"+url.PathEscape(deploymentID)+"/check-status", nil, "")
}

func (c *Client) ControlDockerDeployment(ctx context.Context, instanceID, deploymentID, action string) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(instanceID)+"/docker/"+url.PathEscape(deploymentID)+"/"+url.PathEscape(action), nil, "")
}

// ── instance sub-resources ───────────────────────────────────────────────────

func (c *Client) ListInstanceBackups(ctx context.Context, id string) ([]map[string]any, error) {
	return c.doList(ctx, "GET", inst(id)+"/backups", nil)
}

func (c *Client) CreateInstanceBackup(ctx context.Context, id string, body map[string]any) error {
	return c.doVoidOnce(ctx, "POST", inst(id)+"/backups", body)
}

// MaxBulkBackupIDs is the largest number of backup ids the Master accepts in one
// POST .../backups/destroy (a bigger list is a 422). The client chunks longer lists.
const MaxBulkBackupIDs = 100

// BulkDestroyInstanceBackups queues deletion of the ids in body["backups"] (a []string or
// []any), in requests of at most MaxBulkBackupIDs ids each; every other body key is sent
// with every chunk. It stops at the first failing chunk and returns that error, so ids in
// later chunks were not sent. A failing chunk can already have queued some deletes;
// inspect backup state before retrying. Each chunk is sent only once.
func (c *Client) BulkDestroyInstanceBackups(ctx context.Context, id string, body map[string]any) error {
	ids, ok := backupIDList(body["backups"])
	if !ok || len(ids) <= MaxBulkBackupIDs {
		return c.destroyBackupChunk(ctx, id, body)
	}
	for start := 0; start < len(ids); start += MaxBulkBackupIDs {
		end := start + MaxBulkBackupIDs
		if end > len(ids) {
			end = len(ids)
		}
		chunk := make(map[string]any, len(body))
		for k, v := range body {
			chunk[k] = v
		}
		chunk["backups"] = ids[start:end]
		if err := c.destroyBackupChunk(ctx, id, chunk); err != nil {
			return fmt.Errorf("backups %d-%d of %d: %w", start+1, end, len(ids), err)
		}
	}
	return nil
}

// destroyBackupChunk never replays an uncertain dispatch. Preserve the per-backup
// typed refusal fields in the API error; the aggregate envelope has no reason.
func (c *Client) destroyBackupChunk(ctx context.Context, id string, body map[string]any) error {
	resp, raw, err := c.doWithAttempts(ctx, "POST", inst(id)+"/backups/destroy", body, nil, 1)
	if err != nil {
		return err
	}
	if err := responseError(resp, raw); err != nil {
		if apiErr, ok := err.(*APIError); ok {
			var envelope struct {
				Data struct {
					Results []struct {
						ID      string `json:"id"`
						Status  int    `json:"status"`
						Success bool   `json:"success"`
						Reason  string `json:"reason"`
					} `json:"results"`
				} `json:"data"`
			}
			if json.Unmarshal(raw, &envelope) == nil {
				for _, result := range envelope.Data.Results {
					if !result.Success && result.Reason != "" {
						apiErr.Message += fmt.Sprintf("; backup %s: %d (reason: %s)", result.ID, result.Status, result.Reason)
					}
				}
			}
		}
		return err
	}
	_, err = decodeItem(raw, "")
	return err
}

// backupIDList reads a backup id list given as []string or []any.
func backupIDList(v any) ([]string, bool) {
	switch t := v.(type) {
	case []string:
		return t, true
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

func (c *Client) DeleteInstanceBackup(ctx context.Context, id, backupID string) error {
	return c.doVoid(ctx, "DELETE", inst(id)+"/backup/"+url.PathEscape(backupID), nil)
}

func (c *Client) RestoreInstanceBackup(ctx context.Context, id, backupID string, body map[string]any) error {
	return c.doVoid(ctx, "POST", inst(id)+"/backup/"+url.PathEscape(backupID)+"/restore", body)
}

func (c *Client) ListInstanceDisks(ctx context.Context, id string) ([]map[string]any, error) {
	return c.doList(ctx, "GET", inst(id)+"/disks", nil)
}

// InstanceDiskAction runs attach|detach|delete on an instance disk. Returns the
// bare envelope (carrying task_id when the instance is running).
func (c *Client) InstanceDiskAction(ctx context.Context, id, storageID, action string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(id)+"/disk/"+url.PathEscape(storageID)+"/"+url.PathEscape(action), body, "")
}

func (c *Client) ListInstanceIPs(ctx context.Context, id string) ([]map[string]any, error) {
	return c.doList(ctx, "GET", inst(id)+"/ips", nil)
}

func (c *Client) SetInstanceIPRdns(ctx context.Context, id, ipID string, body map[string]any) error {
	return c.doVoid(ctx, "POST", inst(id)+"/ip/"+url.PathEscape(ipID)+"/rdns", body)
}

func (c *Client) EnableInstancePublicInterface(ctx context.Context, id string) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(id)+"/network/public/enable", nil, "interface")
}

// InstanceISOAction inserts or ejects an ISO on the primary/secondary device.
func (c *Client) InstanceISOAction(ctx context.Context, id, device, action string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(id)+"/iso/"+url.PathEscape(device)+"/"+url.PathEscape(action), body, "")
}

// ForgeStatus reads the instance's Forge session state
// ({active, session:{id,status,snapshot_name,disks,error,created_at,...}}) -
// GET, no side effects (NUI-V-R19-FORGE1). session falls back to the latest
// session of any status (including "failed") when none is currently
// active/transitioning, so a failed session is still readable.
func (c *Client) ForgeStatus(ctx context.Context, id string) (map[string]any, error) {
	return c.doItem(ctx, "GET", inst(id)+"/forge", nil, "data")
}

func (c *Client) ForgeEnable(ctx context.Context, id string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(id)+"/forge/enable", body, "forge")
}

func (c *Client) ForgeCommit(ctx context.Context, id string) error {
	return c.doVoid(ctx, "POST", inst(id)+"/forge/commit", nil)
}

func (c *Client) ForgeDiscard(ctx context.Context, id string) error {
	return c.doVoid(ctx, "POST", inst(id)+"/forge/discard", nil)
}

// GetInstanceDeployImages returns the distro-keyed image map the reinstall UI
// uses ({"Ubuntu":[...],"Debian":[...]}). Returned as the bare object.
func (c *Client) GetInstanceDeployImages(ctx context.Context, id string) (map[string]any, error) {
	return c.doItem(ctx, "GET", inst(id)+"/images", nil, "")
}

// SelfDeployInstance rebuilds a self-provisioned instance from its assigned
// image. Returns the bare envelope carrying the top-level task_id.
func (c *Client) SelfDeployInstance(ctx context.Context, id string, body map[string]any) (map[string]any, error) {
	return c.doItem(ctx, "POST", inst(id)+"/self-deploy", body, "")
}

// ListFailedTasks returns the newest page of the account's FAILED tasks
// (GET /tasks?status=failed[&instance_id=...]), newest first, without walking
// further pages. Each task carries a short `message` and a typed nullable
// `failure_reason` (for example detach_not_confirmed: the disk or volume is
// still attached). Callers use it to explain a failed operation, never to
// decide an outcome.
func (c *Client) ListFailedTasks(ctx context.Context, instanceID string) ([]map[string]any, error) {
	q := url.Values{}
	q.Set("status", "failed")
	if instanceID != "" {
		q.Set("instance_id", instanceID)
	}
	resp, raw, err := c.do(ctx, "GET", "/tasks?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if err := responseError(resp, raw); err != nil {
		return nil, err
	}
	return decodeList(raw)
}
