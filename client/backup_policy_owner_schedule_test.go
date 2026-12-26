package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The API owns timezone conversion. Subuser callers receive the account owner's
// wall-clock schedule, including the local weekday across a UTC date boundary.
func TestInstanceBackupPolicyOwnerLocalScheduleRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name, frequency, clock string
		day                    any
	}{
		{"subuser_owner_Asia_Kolkata_daily", "daily", "02:00", nil},
		{"subuser_owner_Asia_Kolkata_Monday_UTC_Sunday", "weekly", "02:00", float64(1)},
		{"owner_UTC_weekly_control", "weekly", "20:30", float64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := map[string]any{"id": "policy", "name": "schedule", "full_backup_frequency": tc.frequency,
				"full_backup_time": tc.clock, "full_backup_day": tc.day, "max_incremental_chain": 3,
				"retention_count": 7, "backup_device": "primary"}
			writes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body["full_backup_time"] != tc.clock || body["full_backup_day"] != tc.day {
						t.Errorf("owner-local schedule changed on %s: %v", r.Method, body)
					}
					writes++
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "policy": policy})
			}))
			defer srv.Close()
			c := New(srv.URL+"/api", "subuser-token-fixture", 10*time.Second, false)
			shown, err := c.GetInstanceBackupPolicy(context.Background(), "policy")
			if err != nil {
				t.Fatal(err)
			}
			if shown["full_backup_time"] != tc.clock || shown["full_backup_day"] != tc.day {
				t.Fatalf("API owner-local response changed: %v", shown)
			}
			if _, err := c.CreateInstanceBackupPolicy(context.Background(), shown); err != nil {
				t.Fatal(err)
			}
			updated, err := c.UpdateInstanceBackupPolicy(context.Background(), "policy", shown)
			if err != nil {
				t.Fatal(err)
			}
			if updated["full_backup_time"] != tc.clock || updated["full_backup_day"] != tc.day {
				t.Fatalf("update response changed: %v", updated)
			}
			if writes != 2 {
				t.Fatalf("writes=%d, want create and update", writes)
			}
		})
	}
}
