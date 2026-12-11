package resources

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestPendingRestartFromAPI(t *testing.T) {
	cases := []struct {
		name  string
		obj   map[string]any
		prior types.Bool
		want  types.Bool
	}{
		{"older panel, unknown prior", map[string]any{}, types.BoolUnknown(), types.BoolValue(false)},
		{"older panel, null prior", map[string]any{}, types.BoolNull(), types.BoolValue(false)},
		{"older panel keeps a known prior", map[string]any{}, types.BoolValue(true), types.BoolValue(true)},
		{"null in the answer, unknown prior", map[string]any{"pending_restart": nil}, types.BoolUnknown(), types.BoolValue(false)},
		{"true", map[string]any{"pending_restart": true}, types.BoolUnknown(), types.BoolValue(true)},
		{"false", map[string]any{"pending_restart": false}, types.BoolValue(true), types.BoolValue(false)},
	}
	for _, c := range cases {
		if got := pendingRestartFromAPI(c.obj, c.prior); !got.Equal(c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
