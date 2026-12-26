package provider_test

import (
	"os"
	"strings"
	"testing"
)

// This content regression runs on a source snapshot without git or a generator.
// CI's make docs step additionally checks the entire generated reference.
func TestLocationDocsAndChangelog(t *testing.T) {
	checks := map[string][]string{
		"docs/data-sources/location.md":          {"`slug` (String)", "`lookup_name` (String)", "UUID or exact location slug", "deprecation warning", "Set exactly one"},
		"docs/data-sources/kubernetes_region.md": {"`slug` (String)", "`is_available` (Boolean)"},
		"docs/data-sources/microvm_catalog.md":   {"`slug` (String)"},
		"CHANGELOG.md":                           {"iaas_location.slug", "iaas_kubernetes_region.slug", "iaas_microvm_catalog.locations[].slug", "is_available", "lookup_name", "ambiguous"},
	}
	for path, want := range checks {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile("../../" + path)
			if err != nil {
				t.Fatal(err)
			}
			for _, text := range want {
				if !strings.Contains(string(data), text) {
					t.Errorf("%s missing %q", path, text)
				}
			}
		})
	}
}
