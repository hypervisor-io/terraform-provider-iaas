package resources

import (
	"testing"
	"time"
)

func TestDefaultUpgradeTimeoutIsSixHours(t *testing.T) {
	if defaultUpgradeTimeout != 6*time.Hour {
		t.Fatalf("defaultUpgradeTimeout = %s; want 6h", defaultUpgradeTimeout)
	}
}
