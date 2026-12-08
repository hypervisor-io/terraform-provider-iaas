package client

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// ListDeletedDatabaseBackups lists the backups of managed databases the account
// deleted without deleting their backups (GET /deleted-database-backups). A
// non-empty databaseID narrows the list to one deleted database. The endpoint
// paginates; doList follows the pages.
func (c *Client) ListDeletedDatabaseBackups(ctx context.Context, databaseID string) ([]map[string]any, error) {
	path := "/deleted-database-backups"
	if strings.TrimSpace(databaseID) != "" {
		path += "?database_id=" + url.QueryEscape(databaseID)
	}
	return c.doList(ctx, "GET", path, nil)
}

// DeleteDeletedDatabaseBackup deletes one backup of a deleted database and its
// object (DELETE /deleted-database-backups/{id}); a full takes its dependent
// incrementals with it.
func (c *Client) DeleteDeletedDatabaseBackup(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("DeleteDeletedDatabaseBackup: empty id")
	}
	return c.doVoid(ctx, "DELETE", "/deleted-database-backups/"+url.PathEscape(id), nil)
}

// RestoreDeletedDatabaseBackupToNew restores a backup of a deleted database into
// a NEW database (POST /deleted-database-backups/{id}/restore-to-new). The body
// carries only optional name, db_plan_id, vpc_id and vpc_subnet_id. It submits
// once, like RestoreManagedDatabaseToNew, and keeps the returned IDs on a 503.
func (c *Client) RestoreDeletedDatabaseBackupToNew(ctx context.Context, id string, body map[string]any) (ManagedDatabaseRestoreToNewResult, error) {
	return c.restoreToNew(ctx, "/deleted-database-backups/"+url.PathEscape(id)+"/restore-to-new", id, body)
}
