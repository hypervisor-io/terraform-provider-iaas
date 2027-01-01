# Changelog

All notable changes to this provider are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/).

## Unreleased

### Added / Changed

- The `iaas_plan` data source has a computed `dedicated_cpu`: whether the plan reserves whole CPU cores for an instance. It is null on a panel that does not report the setting. Synced the vendored `api-manifest.json` and its guard to panel 3.5.8.
- Virtual Desktop (Beta): the new `iaas_desktop` resource manages desktop access for one server - enable with managed or existing Windows credentials, the clipboard setting, the assigned desktop user, the retry, end-session and one-time-password actions, and disable. Enable, retry and set-user are asynchronous (the resource polls until state is `ready`; `attention` fails with the platform's notice and stays in state for a `retry_setup`). The generated portal password is returned exactly once, stored in a sensitive attribute, and never logged. New data sources: `iaas_desktop` (one server's desktop), `iaas_desktops` and `iaas_desktop_users` (the account's lists, with filters). While the desktop feature is off every endpoint answers 404 with no hint.
- `iaas_instance` has an optional `security_group_ids` (at most 10 security-group UUIDs of the account) attached at create time before the server is deployed or booted. The field is create-only (a change forces a new server; in-place management lives on `iaas_security_group.instance_ids`) and write-only (the API does not return it on read). Create refusals are typed: 422 `security_group_not_attachable` and 422 `max_security_groups_exceeded`, with nothing created.
- Synced the vendored `api-manifest.json` and its guard to panel 3.5.5. Managed database backups: an incremental backup of a MySQL or MariaDB database is taken as a full backup when the newest full backup cannot be built on, and the answer says so. The docs and client comments describe this.
- `iaas_db_backup_policy` has a computed `pitr_warning`: the panel's note about what point-in-time recovery cannot do with these settings (today: `pitr_enabled` with `incremental_frequency = "none"`, where a MySQL or MariaDB database can be restored only up to its last full backup). It is null otherwise and on an older panel; upgrading the provider plans no change. The `pitr_enabled` description now says when each engine sends its logs.
- Deleting an `iaas_s3_access_key` or `iaas_s3_bucket` that backups of deleted databases still need is refused by the panel with 409 `needed_by_backups`: the error shows the panel's message and how to clear it, and the resource stays in state. A point-in-time restore of a time that cannot be restored (also a time between two restorable spans) answers 422 `target_time_out_of_range`; the panel's message with the nearest times is passed through. The client has `ReasonNeededByBackups` and `ReasonTargetTimeOutOfRange`.
- `iaas_managed_database` sync fixes for VirtConsole 3.5.5:
  - Added computed `effective_persistence_mode` (the server's actual persistence mode). `persistence_mode` now replaces only when changed in configuration; parameter-group or panel changes never force a replacement, an unset value follows the server, and an imported cache whose server value differs from configuration reports an error instead of replacing.
  - Engine version upgrades now follow `task_id` via `GET /task/{id}` together with `engine_version`, fall back to `engine_version` and `status` when the task cannot be read (403/404 or absent), never fail on non-`[upgrade]` `last_error` text, and detect timeouts only via `context.DeadlineExceeded`.
  - Engine version upgrades use a dedicated 6-hour default timeout (override with `timeouts.update`), log progress with `tflog`, explain on timeout that the upgrade continues in the background, and wait on 409 `upgrade_in_progress` (reporting clearly if another version finishes).
  - Changing `engine_version` and `parameter_group_id` together sends `parameter_group_id` on `POST /database/{id}/upgrade` and then applies the group with restart consent; parameter group apply and password reset wait out 409 `task_running` after an upgrade.
  - Changing only `parameter_group_restart` sends nothing unless moving from `"later"` to `"now"` while `parameter_status` is `"restart_pending"`. Applying a group waits until `parameter_status` leaves `"applying"`, fails without saving `"failed"` as applied, and reads JSON `null` as null (only an absent key preserves the prior value). Plan warnings announce restarts when `"now"` applies and surface `changes_waiting` / `restart_pending`.
  - Removing a previously configured `parameter_group_id` now plans `null` and returns the database to platform settings (with the same restart consent); databases that never had a group in configuration are left alone. An empty string is rejected with guidance to omit or set `null`.
  - `iaas_db_parameter_group` documentation now matches `iaas_managed_database.parameter_group_id`, and updating `parameters` warns that no database changes automatically (`databases_waiting`). Open gap: parameter group `engine_version` is not yet modelled.
  - `iaas_db_backup_policy` checks `confirm_restart = true` before creating a PITR policy with `database_ids`, saves the exact attached databases with `untaint` recovery guidance if a later attach fails, and on destroy with `confirm_restart = true` detaches `database_ids` before deleting (without it, a PITR policy with attached databases fails before sending any delete). A policy whose read-back after create fails is kept in state (tainted) instead of being left behind untracked.
  - Client: added `GetTask`, `UpgradeManagedDatabaseWithOptions`, `ManagedDatabaseUpgradeResult`, and `UpdateDBParameterGroupWithResult`. Database/cache/policy non-idempotent mutations (`RestartManagedDatabase`, `RestartManagedDatabaseWithMessage`, `RetryManagedDatabase`, `ResetManagedDatabasePassword`, `ResyncManagedDatabaseReplicas`, `PromoteManagedDatabase`, `DeleteManagedDatabase`, `DeleteManagedDatabaseWithBackups`, `CreateDBBackupPolicy`, `DeleteDBBackupPolicy`, `CreateDBParameterGroup`, `DeleteDBParameterGroup`) now send a single attempt, and transport errors on single-attempt create/upgrade/restore advise checking the panel before retrying.
- `iaas_managed_database` supports the managed cache engines `valkey` and `redis`, with the optional create-only arguments `cache_topology` (`standalone`), `persistence_mode` (`rdb`, `rdb+aof`, `none`) and `tls_mode` (`optional`, `required`). `port` is 6380 for a cache that requires TLS. `iaas_db_parameter_group` accepts both engines. Needs VirtConsole 3.5.5.
- A change of `db_plan_id`, on `iaas_managed_database` and `iaas_db_replica`, now waits for the resize to finish (`timeouts.update`), following `resize_pending`. A resize the panel takes back is an error and the previous plan stays in state; a resize or restart already in progress is waited for, and a refresh keeps the earlier plan while a resize is unproven. The new computed `restart_required` says that the new size waits for a restart, and the apply warns about it.
- The client has `ResizeManagedDatabaseAndWait`, `RestartManagedDatabaseWithMessage`, `ManagedDatabaseConnectionPort` and constants for the typed refusals of restart, resize and the cache engines.
- `iaas_s3_bucket` has a computed `bandwidth_metered` (false: the storage server measures no traffic, so bandwidth is not enforced; null on an older panel). `endpoint` is the customer address of the storage server, which an administrator can change. The vendored API manifest is synced to VirtConsole 3.5.5.
- `iaas_static_ip.ip_id` is deprecated (removal planned in a release after 1 March 2027, the sunset date of the list route) and now optional and computed: leave it out and the platform reserves a free address of the location (`address` shows it); a configuration that still sets it keeps working and gets a deprecation warning. The panel answers `GET /api/static-ips/available` with `Deprecation` and `Sunset` (1 March 2027) headers and a `POST /api/static-ips/allocate` that carries `ip_id` with a `Deprecation` header; a named `ip_id` must be an address the list would offer.
- A VPC create refused with 503 `vpc_network_unavailable` (the location cannot take the network, for example several EVPN controllers on a Proxmox cluster) is no longer replayed: retrying will not help, and the error says to contact support. A 503 `vpc_sdn_sync_failed` (a transient network sync failure, the VPC was not kept) is replayed within the existing four attempts and waits the `Retry-After` the panel names (10 seconds, also the cap per wait). The vendored API manifest is synced.
- Location catalogs expose customer-visible slugs: `iaas_location.slug`, `iaas_kubernetes_region.slug` and `iaas_microvm_catalog.locations[].slug`; Kubernetes regions also report `is_available`. `iaas_location` preserves `name = "nyc"` for exact slug or UUID selection. Existing `name = "New York"` configurations continue to match an unambiguous exact display name, with a deprecation warning for display-only matches to use a location id (UUID), slug or the explicit `lookup_name` selector. Use `lookup_name` for exact name or display name lookup; set exactly one selector. A UUID, slug or display name matching different locations is ambiguous and fails, preventing existing configurations from moving to another location silently. Generated schema documentation is refreshed.

- `iaas_managed_database` has an optional `delete_backups` boolean (default false, used only when the resource is destroyed): true also deletes the database's backups once it is gone; false keeps them for restore. The client has `DeleteManagedDatabaseWithBackups` and list, delete and restore-to-new calls for the backups of deleted databases (`/deleted-database-backups`); those three endpoints are imperative and marked excluded for the provider. The vendored API manifest is synced to the 3.4.3 panel.
- The wait for a 409 `idempotency_in_progress` (a keyed create whose first request is still running) is now up to 620 seconds, because the panel's processing lock on a key lasts 10 minutes (it was 180 seconds, and the provider stopped after 200). The same key is sent again, so nothing is created twice. The vendored API manifest is synced to the final 3.4.0 panel: Idempotency-Key on admin creates, typed failures on customer delete, reinstall and password reset, and `state_freshness` on admin instance reads. None of these endpoints is modelled by the provider (all excluded), so no schema, resource or data source changes.
- Destroying an `iaas_instance` (and `DeleteCSInstance`) now sends the DELETE once: a 5xx is never replayed, because it may already be running. The panel's new typed answers are handled: 503 `delete_dispatch_unconfirmed` counts as accepted and the destroy keeps polling until the instance is gone (404) or `delete_state` is `failed`; 409 `delete_refused`, `instance_protected` and `instance_migrating`, 502 `node_refused` and 503 `node_unavailable` fail at once with the panel's message, with no polling. An older panel's 200 `success:false` still errors. The vendored manifest is not synced by this change.
- `iaas_static_ip` create: the panel now refuses an allocation with HTTP 422 and a typed reason (`credit_limit_reached`, `insufficient_credit`, `allocation_refused`; the quota stays 429) instead of 200 with `success:false`. The error shows the panel's message with a hint ("credit limit reached, pay the open invoice or ask for a higher limit" or "not enough credit, top up"), is not retried, and an older panel's 200 `success:false` still fails with its message. The vendored API manifest is synced.
- An account on hold after a gateway chargeback (typed reason `account_locked`: HTTP 403 on any user API call, 422 on a billed create, and `error_code` `account_locked` on the sandbox key auth) now reports "The account is on hold. Open a support ticket." instead of the IP-lock and scope hint. Retrying never helps; only an administrator lifts the hold. `APIError.Reason` is `account_locked` in every case. No schema, resource or data source change. The vendored API manifest is synced (new `account_lock_contract`; the admin-only 409 `subuser_has_resources` on sub-user promotion is on an excluded endpoint).
- New data source `iaas_billing_account` (read only singleton): the billing mode of the account (prepaid or postpaid), credit balance, credit limit, exposure, headroom, billing state, open invoices and the next invoice date, from `GET /billing/account`. A plan can use `headroom` in a `check` to refuse to start when little is left under the credit limit. The invoices, current usage and PDF endpoints are documents and reads, not infrastructure state, and are marked excluded. The vendored API manifest is synced.
- `iaas_instance` has an optional and computed `firmware` attribute (`bios` or `uefi`), sent with the deploy and read back from the API. Setting it to the value the instance already has (for example after an import) is no change; a different value, or a change made in the panel, is an in-place update through the Set Firmware API (it takes effect at the next stop and start, on Proxmox at the next deploy or rebuild), never a replacement. `iaas_image` exposes `boot_mode` (`bios`, `uefi`, `uefi_bios`, null when unknown). An image that cannot start the chosen firmware is refused by the panel with 422 `firmware_unsupported_by_image`. The vendored API manifest is synced to the panel build that adds this.
- The vendored API manifest is synced to the panel build that adds instance firmware (BIOS or UEFI, with Secure Boot only under UEFI). The new firmware endpoints are imperative actions and are marked excluded; no schema, resource or data source changes.
- The vendored API manifest is synced to VirtConsole 3.3.9.2. No schema, resource or data source changes. Customer responses from the panel are leaner (node and storage detail fields the provider never read are omitted), and two new 422 reasons, `vm_snapshots_unavailable` and `vm_tags_unavailable`, answer snapshot and tag requests on instances that cannot have them.
- Every create and delete now waits out the panel's two "another request is in progress" answers: HTTP 409 with reason `address_reservation_busy` or `concurrent_update_retry` and a `Retry-After` header. The request is sent again up to four more times, honouring `Retry-After` (each wait capped at 10 seconds, 30 seconds in total, with a little jitter). The panel guarantees that nothing was created, changed or deleted on such an answer, so the repeat is safe. No other 409 is repeated, and a 409 `database_busy` WITHOUT a `Retry-After` header (the managed database backup and restore refusal "another operation is running on this database") is a real conflict and is reported at once: a real conflict (for example `plan_in_use`, `load_balancer_destroy_failed`, `vpc_delete_incomplete`) is reported at once. When the retries are used up the error shows the panel's own message, its reason and a note that the same command can be run again. A 500 with reason `database_error` shows the panel's fixed sentence and a hint; it keeps the existing short, bounded retry for server errors (four attempts, about four seconds in all) and is never retried for the single-attempt actions.
- Where the provider waits on a task (instance deploy, rescue mode, and anything built on the shared waiter), a failed task now reports the panel's own `message` and its `failure_reason` in the error instead of only the state name.
- Destroying an `iaas_instance` now follows the panel's bounded delete. A delete repeated while one is running (HTTP 409, reason `delete_in_progress`) counts as accepted and the destroy keeps waiting for the instance to disappear. If the panel gives up after its own retries, the instance reports `delete_state` `failed`: the destroy stops at once (not after the delete timeout) with the panel's `delete_error`, its reason and the number of attempts, says that the instance still exists and keeps running, and leaves it in state; running destroy again starts a new attempt. A delete refused with 409 `public_ip_operation_in_flight` (a public address change is still being applied) is sent again after the wait the panel names (up to two minutes each time), within the delete timeout. No schema change: `delete_state` is not an attribute, because it is empty except while a delete is running or after it failed, when the destroy reports it. Client: `DeleteCSInstance` accepts the 409, `InstanceDeleteFailure` and `InstanceDeleteError` read the failed state. The vendored API manifest is synced (contract notes of the delete, instance, task, volume and disk endpoints).
- `iaas_instance` follows the panel's 3.3.8.8 input checks. The `hostname` is judged at plan time by the panel's own rule (a host name per RFC 1123: letters, digits and hyphens, dots between parts, each part 1-63 characters without a hyphen at either end, 253 in all; upper case and a single part are accepted; an underscore, a space or any other character is not) when the instance is created or the hostname changes. A hostname the platform already stores is never re-judged, exactly as the panel accepts it, so an older instance keeps planning clean; changing it to another invalid value is refused by the panel as well. The one difference: a trailing dot, which the panel accepts and strips, is refused at plan time because the stored value would never match the configured one. A 422 from the panel on `hostname` or `cloudcfg` (create, deploy or update) and a deploy task that fails with `failure_reason` `invalid_cloud_config` now show on that attribute with the panel's sentence (the key or line is named) and a note that the instance record was created and is replaced on the next apply. `cloudcfg` is still not checked by the provider (the panel parses it). `hostname` and `display_name` now keep their stored value in the plan when omitted, and an omitted value is never sent in the update request (the panel refuses an empty one). An invalid SSH key is a 422 with `public_key` named, shown as the usual error.
- Client: `WithBusyRetry(attempts, perWait, total)` sets the bounds of that retry for callers that want a shorter budget (the MCP server uses 3 tries and about 6 seconds).
- Client: `AdminGetEmailLogByStatus` lists the panel email log limited to `sent` or `failed` rows (used by the MCP server).
- A volume attach or detach that the node could not complete now names the panel's reason in the error: the failed task's message and its `failure_reason` are read after the failure (best effort). `detach_not_confirmed` means the guest never released the volume: the error says it is still attached, and `iaas_volume` keeps it in state as attached (an update that moves it to another instance stops after the failed detach and sends no attach; a destroy keeps the resource), so a later run finishes the job once the instance is shut down. The vendored API manifest is synced (contract notes of the create and delete endpoints, tasks, volume detach, disk actions, email log, system update).

- `iaas_vpc` gains a `timeouts { delete }` block (default 10 minutes). Destroy now repeats the DELETE while the panel answers 409 `vpc_delete_pending` (a NAT gateway of the VPC is still being removed on its node) or `vpc_delete_incomplete`, with a capped backoff, until the VPC is gone; when the timeout passes the error names the NAT gateways still pending and the VPC stays in state (status `deleting`), so a later destroy finishes it. A create in a VPC that is being deleted fails with a clear message for the panel's 409 `vpc_deleting` and is not retried. The error type of the client carries `PendingNatGateways`. The vendored API manifest is synced (contract notes of the VPC delete and the create endpoints).

- `iaas_microvm` gains `security_group_ids` (a set, optional and computed): security groups owned by the account that apply to the whole sandbox and are in force before it can receive traffic. Changing the set attaches and detaches groups in place; the set is read back from the API. The per-NIC attribute still works, but groups are per sandbox: every network entry must name the same set (a different set is a 422 `security_groups_differ_per_nic`). `iaas_security_group` gains `sandbox_ids` (attach and detach sandboxes in place). Needs a Master with the sandbox security group attach routes.

- `iaas_microvm_catalog` gains optional `image_id` and `image_version_id`: each location then lists only the plans whose disk holds that kit's image. Kits (in this data source and `iaas_microvm_images`) gain the computed `required_disk_gib` (null when unknown; unknown or 2 GiB or less excludes no plan, matching the node). `iaas_microvm.plan_id` documents the Master's early refusal of a plan that is too small (HTTP 422, reason `plan_disk_too_small`; nothing is created) and that an omitted plan is now the smallest one that holds the kit.
- New resource `iaas_sandbox_volume` and data source `iaas_sandbox_volumes`: persistent data volumes for sandboxes (`name`,
  `size_gib` 1-1024, `location_id`). A volume keeps its data when a sandbox stops, pauses or is deleted, lives on one node
  of its location and is billed per GiB-hour of its size. Every argument forces a new volume. Destroy waits until the
  volume is gone and fails with a hint while a sandbox still holds it (`volume_in_use`). A refresh drops a volume that is
  deleting and warns on `error`. Import by UUID reads everything. The resource is `POST /storage/volumes` with
  `for = "sandbox"`; `iaas_volume` stays the KVM block volume.
- `iaas_microvm` gains `volumes` (list of `volume_id`, `mount_path`, `read_only`, `noexec`, `delete_on_sandbox_delete`):
  the volumes the sandbox starts with, placed on the node that holds them. Create-time only: changing the list forces a
  new MicroVM, because a volume can be attached or detached only while the sandbox is stopped (the attach and detach
  endpoints are therefore excluded in the manifest). Read back from the platform: a platform default (no path chosen,
  flags off) never shows as a change; a volume attached or detached outside OpenTofu shows as a change of the list (use
  `lifecycle { ignore_changes = [volumes] }` to manage attachments yourself). Import reads every field.
- Client: `CreateSandboxVolume`, `DeleteSandboxVolume`, `ListSandboxVolumes`, `ListMicrovmVolumes`, `AttachMicrovmVolume`,
  `DetachMicrovmVolume`. The vendored API manifest is synced (three volume endpoints, four notes).
- `iaas_microvm.fast_start` (`allow`, `require`, `cold_only`): how a sandbox should start. `allow` (the platform default) takes the
  fastest start the location offers and otherwise starts normally, `cold_only` always starts normally, `require` never
  starts normally and fails with HTTP 429 reason `fast_start_unavailable` when the fast start cannot be had; nothing is
  created then, so the apply can be repeated. Create-time only: it is not read back, changing it forces a new MicroVM and
  an imported MicroVM carries none.
- New resource `iaas_microvm_snapshot` and data source `iaas_microvm_snapshots`: sandbox disk snapshots. Create takes
  the snapshot (`sandbox_id`, `name`, optional `description` and `consistency`), waits until it is `ready` and fails
  with the platform's `failure_reason` if it fails; it reports `paused_ms` and `capture_method` (how long the
  sandbox was paused and how the disk was copied), `used_bytes`, `billable_gib` and `price_gib_hour`. Every argument
  forces a new snapshot. A snapshot survives the deletion of its sandbox (`sandbox_id` is kept, no drift). A refresh
  drops a `failed` or `deleting` snapshot from state and warns on `unavailable`. Delete waits until the snapshot is
  gone and retries while a sandbox is still being created from it. Import by UUID.
- `iaas_microvm_snapshot` create: a refusal the location can name before taking the snapshot (it would pause a running sandbox
  longer than allowed, file systems cannot be quiesced, not enough free disk) now arrives immediately as the create
  error with its reason (for example `snapshot_requires_pause`, with the estimated pause and the limit); nothing is
  created, so applying again after pausing the sandbox works. No schema change. When the location cannot answer in time
  the snapshot is requested as before and the same reasons surface through the failed-snapshot error.
- `iaas_microvm` gains `snapshot_id` (start from a snapshot instead of an image: boots cold from a copy of the saved
  disk, in the snapshot's location) and `inherit_env`. Exactly one of `image_id` and `snapshot_id`; `image_id` is
  now Optional+Computed and the location may be omitted with `snapshot_id`. `snapshot_id` is read back from the
  platform (`source_snapshot_id`), so import shows no diff, and it stays set after the snapshot is destroyed.
- Client: `CreateMicrovmSnapshot`, `GetMicrovmSnapshot`, `ListMicrovmSnapshots`, `DeleteMicrovmSnapshot`. The vendored
  API manifest is synced (four snapshot endpoints, all covered).
- Client only: `MintMicrovmAccess` and `MintMicrovmPreview` mint the short-lived run API token and the preview
  link of a sandbox (`POST /microvm/vm/{id}/access` and `/preview`). Both answer a credential that expires, not
  declarative state, so there is no resource or data source and nothing is stored in state; the methods exist for
  the MCP server, which mints a token inside one tool call and then calls the node itself. The vendored API
  manifest marks both endpoints as excluded for OpenTofu with that reason.
- Client only: `ListMicrovmEgressPresets` lists the platform's ready-made outbound policies
  (`GET /microvm/egress/presets`). A preset is a starting document: copy its rules into `egress_policy` on
  `iaas_microvm`, where they stay visible in the plan. There is no data source on purpose: expanding the
  platform's list at plan time would change a plan whenever the platform edits a preset. The method exists for
  the MCP server. The vendored API manifest marks the endpoint as excluded for OpenTofu with that reason.
- Client only: `GetMicrovmEgressLog` reads a sandbox's outbound refusal log (`GET /microvm/vm/{id}/egress/log`:
  what the policy refused, with filters and paging). The log is operational data that changes every minute, not
  declarative state, so it has no resource or data source; the method exists for the MCP server, which builds on
  this client. The vendored API manifest marks the endpoint as excluded for OpenTofu with that reason.
- `iaas_microvm.egress_policy_state` can read `inactive`: the sandbox is killed or errored, the stored policy is
  kept for reading and is in force nowhere (the platform used to keep reporting `applied` for it). An apply that
  is waiting for the node when the sandbox ends stops at once with a warning instead of running into its
  timeout. Needs a platform version that reports the value; older ones never send it.
- `iaas_microvm` gains `egress_policy`, the sandbox's outbound network policy: `default_action` (`allow` or
  `deny`), optional `inbound_replies`, and `rules` (`action`, `target` as a host name, `*.` wildcard, address
  or CIDR network, optional `protocol`, `ports`, `comment`, `id`). A policy configured at create is sent with
  the create request, so the sandbox never runs without it. Later changes are made in place (the whole policy
  is replaced), and removing the attribute removes the policy. The apply waits for a running or paused sandbox
  until the node has confirmed the change and fails when the node refuses it or cannot enforce it; a stopped
  sandbox keeps the policy pending and starts with it. Two computed attributes, `egress_policy_state` and
  `egress_policy_generation`, show how far the node is. A policy changed outside OpenTofu is detected through
  the generation on the sandbox read and shows as a diff; values the platform only normalises (lower-cased
  names, a default protocol, assigned rule ids) do not. `terraform import` reads the stored policy in its
  shortest form. Against a platform without outbound policies a configured `egress_policy` fails the apply
  instead of leaving an unrestricted sandbox. Needs a platform version with the sandbox outbound policy API.
- `iaas_microvm` gains optional `metadata` (string map, changed in place through the new metadata endpoint). Sandbox create and kit build now send an `Idempotency-Key`, so a retried create is replayed by the platform instead of starting a second billed sandbox. The client gains `UpdateMicrovmMetadata`, `ListMicrovmsByMetadata` and `RemoveMicrovmTimeout`.
- `iaas_microvm` gains the read-only attributes `last_resume_mode` (`snapshot` or `fresh_boot`), `last_resume_reason` and `last_resumed_at`. A `fresh_boot` resume means the sandbox was restarted from disk and its in-memory state was not kept. All three are null until the first resume.
- `iaas_s3_bucket` destroy now waits for the asynchronous bucket delete (the API answers 202 `deleting`): it polls until the bucket is gone, fails with the platform's `delete_error` when the delete failed (the bucket still exists; run destroy again), and honours a new `timeouts { delete = ... }` block (default 10 minutes). A 409 `delete_in_progress` is treated as accepted.
- `iaas_s3_access_key` is now deleted server-side on `terraform destroy` (it was a state-only removal with a warning). The platform removes the key's credentials from its storage servers first and keeps the key, answering HTTP 502, when a storage server cannot be reached; destroy can then simply be repeated. A key that is already gone counts as deleted.

- `iaas_s3_bucket.name` is validated at plan time against the AWS S3 bucket naming rules the API now enforces (3-63 characters; lowercase letters, digits, dots, hyphens; begin and end with a letter or digit; no adjacent dots; not an IP address; no `xn--`, `sthree-` or `amzn-s3-demo-` prefix; no `-s3alias`, `--ol-s3`, `.mrap`, `--x-s3` or `--table-s3` suffix). Names are unique across the whole platform, deleted buckets included; a taken name is refused by the API at apply time. The naming check runs only when a bucket is created or its name changes (a replacement); an existing bucket whose accepted name no longer meets the rules, such as `sthree-assets`, keeps planning clean while its name is unchanged.
- `iaas_managed_database` gains optional `parameter_group_id` (a parameter group of the account with the
  same engine), sent on create and changed in place through the apply-parameter-group endpoint. The API
  cannot detach a group, so removing the argument leaves the applied group in place.
- `iaas_autoscaling_group` gains optional `user_scripts` (user script ids owned by the account, run via
  cloud-init on every new instance). Create-only like `ssh_keys`: changing it forces a new group.
- `iaas_alert_rule` documentation names the monitoring catalog ids (`cpu`, `memory`, `disk`, ...) as the
  canonical `metric` values and the legacy `cpu_pct`, `mem_pct`, `memory_pct`, `disk_pct` as accepted
  aliases. The stored value is unchanged, so existing configurations stay stable.
- `iaas_security_group`: a rule add that the API answers with success plus the warning
  `config_push_failed` (rule saved, node push failed) is shown as a warning, not an error; the rule is
  tracked and is not posted again. Refusals (HTTP 422) are errors with the API message.
- New resource `iaas_vpn_ipsec_connection`: an IPsec site-to-site connection (IKEv2, or IKEv1 with the
  compat preset; pre-shared key) of a VPN gateway, a child of `iaas_vpn_gateway` like `iaas_vpn_peer`
  (import `<gateway_id>/<connection_id>`). The pre-shared key `psk` is Sensitive and write-only (the
  API never returns it): changing it updates the key in place and never replaces the connection, a key
  changed outside Terraform is detected through the platform's key version and shows as an in-place
  update back to the configured value, and after an import the next apply sends it. Writes are applied
  to the gateway asynchronously, so create and update wait until `apply_state` is `applied` (a gateway
  that reports `failed` fails the apply with its code), delete waits until the gateway has confirmed the
  removal (a removed connection keeps its networks reserved until then, so a replacement with the same
  `remote_ts` needs it), and the live tunnel (`sa_state`) is exposed but never waited for. Create is sent
  in exactly one attempt; an uncertain answer (5xx, transport error) is never replayed and is never
  adopted either (the API has no request token, so a same-name connection could belong to another
  writer): the error names the connection that now exists and gives the exact `terraform import`
  command. Delete keeps waiting for the gateway after a replayed DELETE meets 404, and the apply wait
  fails fast when the gateway's IPsec install fails. Selector lists must be canonical, non-overlapping
  and (remote) outside the reserved ranges; empty or padded optional text is refused at plan time;
  cross-field checks run only on explicitly configured values; a 409 `ipsec_installing` (the gateway is
  still installing its IPsec packages, for example for a sibling connection created in parallel) is a
  definite refusal and is waited out within the create or update timeout. Plan-time validation mirrors
  the server grammars (name, key shape without ever echoing the key, `/8` to `/32` remote networks,
  IKEv1 needs the compat preset, custom proposals, `any` identity for a responder only, child lifetime
  not above the IKE lifetime). The computed `remote_settings` attribute is the JSON document of values
  to enter on the other device (never the key). `restart` is an imperative action and is not modelled.
  The `client` package gains the IPsec calls (`ListVpnIpsecConnections`, `GetVpnIpsecConnection`,
  `CreateVpnIpsecConnection`, `UpdateVpnIpsecConnection`, `DeleteVpnIpsecConnection`,
  `RestartVpnIpsecConnection`, `GetVpnIpsecRemoteSettings`, `GetVpnIpsecRemoteSettingsText`) that the MCP server shares.

- `iaas_microvm_images` and `iaas_microvm_catalog`: each `suggested_secrets` entry now also
  exposes the computed `provider`, `placeholder`, `icon` and `role` attributes (null when the
  Master or the kit does not set them).
- `iaas_volume` attach, detach, resize and delete are now confirmed operations. The
  platform accepts these requests and the node performs them; the resource waits until
  the volume reports the new attachment, plan and size (or reads 404 after a delete)
  and no longer trusts the accepted response. A node failure, a refusal (now shown with
  its `reason` code) or a timeout fails the apply and keeps the volume in its previous
  state; after a failed update the state is refreshed from the API so the next plan
  shows exactly what is still missing. The `update` and `delete` timeouts now bound
  real waits (update defaults to 30m because an update can chain resize, detach and
  attach, and the platform enforces a short cooldown between operations on one volume,
  which the resource waits out). Destroying an attached volume detaches it first. The
  shared wait lives in the new `volumeop` package, which the MCP server uses too.
  The four volume commands are sent in exactly one attempt (a 5xx or transport error
  is resolved by reading the volume back, never by replaying the command), a busy
  refusal is waited out even before the platform publishes the pending marker, a
  refusal that raced a completion already in the requested state counts as done,
  destroy waits for pending volume work before deciding whether to detach, and the
  create timeout is one deadline for provisioning plus the optional attach.
  `client.APIError` gains a `Reason` field (the API's typed refusal code), shown in
  `Error()` and in every resource's error diagnostics.

- Volume operation gate refusals are read from their typed answer (Master 3.3.5): busy is
  HTTP 409 reason `volume_busy`, the per-volume cooldown is HTTP 429 reason
  `volume_cooldown` with a `Retry-After` header, and the account in-flight limit is HTTP
  429 reason `account_inflight_limit`. `volumeop` waits out the cooldown for the time
  `Retry-After` names (bounded to 300 seconds, and ending at once with a still-pending
  error when the wait cannot fit the deadline) and backs off on busy and in-flight
  refusals; any other typed reason is a definite refusal even when its text mentions
  "busy". Older masters' 422 `volume_operation_rejected` answers are still recognised from
  their message text. `client.APIError` gains `RetryAfter`. `iaas_volume_snapshot` create
  (and the client's volume backup create) is now sent in exactly one attempt and waits
  out the same gate refusals through the new `volumeop.Admit`; an uncertain answer (5xx,
  transport error) is resolved by one read-back on a fresh 30-second context, never by
  sending the create again, and adopts only a snapshot of that name that did not exist
  before the send (exactly one; several are reported as ambiguous). Because the platform
  does not enforce unique snapshot names per volume and the new snapshot is found by its
  name, `iaas_volume_snapshot` (and the MCP snapshot tool) now refuse a create whose name
  is already used on the volume, before anything is sent: the resource can no longer
  adopt, and later destroy, a snapshot it did not create. Empty, all-whitespace,
  leading/trailing-whitespace and literal `"0"` snapshot names are refused before any
  API read or send, with the same rule at provider plan time: the platform would trim
  or replace these names and the recorded snapshot could not be found by its configured
  name. The set of same-name snapshots seen before a send is refreshed before every
  repeated send, and the
  new snapshot's id is resolved as the single same-name snapshot not in that set, so one
  made by someone else during an admission wait is never taken for ours. Admission, id
  resolution and the readiness wait now share one create timeout instead of each getting
  a full one.

- `iaas_certificate`'s `name`, `certificate`, `private_key` and `chain` attributes are no
  longer `RequiresReplace`. Changing any of them now rotates the certificate material IN
  PLACE via `PUT /certificate/{id}`, preserving the resource's `id` (and therefore every
  `iaas_lb_frontend`'s `certificate_ids`/`ssl_certificate_id` reference to it) instead of
  destroying and recreating the resource. The computed `domain`/`san_domains`/`expires_at`/
  `fingerprint_sha256`/`status` attributes now refresh on every such update. A certificate
  issued via Let's Encrypt cannot be rotated this way (it renews automatically); attempting
  to change one now fails with a dedicated, actionable error instead of the previous
  destroy/recreate behavior. Every load balancer that references the certificate is
  best-effort re-synced server-side; a failed re-sync for an individual load balancer
  surfaces as a Terraform warning, never an error (the certificate itself is already
  updated by that point).

- MicroVM v3 network/SSH/catalog contract (spec `/spec/microvm/v3`):
  - `iaas_microvm` gains `ssh_key_ids` (list of account SSH key UUIDs, installed to
    every user's `authorized_keys` at first boot - changing it forces a new
    resource), a computed `ssh` command string for the default-route interface,
    and `location_id` (canonical replacement for `hypervisor_group_id`, same
    deprecation/`ExactlyOneOf` shape as the other resources above). The `network`
    block no longer accepts `kind = "isolated"` (public and vpc only); a public
    entry's `subnet_id` is optional (the platform auto-assigns a subnet with free
    capacity when omitted) and gains an optional `static_ip_id` (one of the
    account's allocated static IPs in the microVM's location); the computed
    `interfaces` list gains a `static_ip {id, ip}` object per entry.
  - `iaas_microvm_image` gains `location_id` (same deprecation shape) and
    computed `os_id`/`os_family`/`os_name`/`os_version`/`os_codename`/`arch`/
    `features` (a Dockerfile build's catalog base OS metadata). `base_image_id`
    is required when `source_kind = "dockerfile"` (validated at plan time via
    `ValidateConfig`, mirroring the API's `required_if` rule).
  - New `iaas_microvm_settings` resource: manages the account's default microVM
    network (used by any `iaas_microvm`/E2B create that omits `network`) via
    `GET`/`PUT /microvm/settings`. It is a per-account singleton (fixed `id =
    "default"`); destroying it clears the default (`PUT` with `default_network =
    null`).
  - Fixed a latent bug in `iaas_microvm_image`'s `Read`/`Update`: the client's
    `GetMicrovmImage` returns the bare SHOW envelope
    (`{image,versions,microvms_count}`), which was passed to the state mapper
    unwrapped - every field silently fell back to the prior state instead of
    refreshing. The resource now unwraps the `image` key first.

- The public name of a hypervisor group is now `location_id` on every resource and
  data source that previously accepted `hypervisor_group_id`
  (`iaas_image`, `iaas_kubernetes_vpc`, `iaas_kubernetes_region`,
  `iaas_autoscaling_group`, `iaas_kubernetes_cluster`, `iaas_load_balancer`,
  `iaas_managed_database`, `iaas_static_ip`, `iaas_volume`, `iaas_vpc`).
  `hypervisor_group_id` remains accepted as a deprecated alias and will be removed
  in the next release. The two are mutually exclusive - configuring both is a
  validation error - and where `hypervisor_group_id` was previously required,
  exactly one of the two must now be set. The provider always sends the
  canonical `location_id` to the API, and reads populate `location_id` from the
  API's `location_id` (falling back to `hypervisor_group_id` for hosts whose
  response has not yet been upgraded). Existing state that only has
  `hypervisor_group_id` continues to import and refresh with no diff.
