package resources

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestS3BandwidthMetered(t *testing.T) {
	server := func(m map[string]any) map[string]any { return map[string]any{"s3_server": m} }
	cases := map[string]struct {
		bucket map[string]any
		want   types.Bool
	}{
		"metered":                {server(map[string]any{"bandwidth_metered": true}), types.BoolValue(true)},
		"unmetered":              {server(map[string]any{"bandwidth_metered": false}), types.BoolValue(false)},
		"older panel, no field":  {server(map[string]any{"id": "srv-1"}), types.BoolNull()},
		"older panel, no server": {map[string]any{}, types.BoolNull()},
	}
	for name, tc := range cases {
		if got := s3BandwidthMetered(tc.bucket); !got.Equal(tc.want) {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}
