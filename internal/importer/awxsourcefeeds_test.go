package importer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// TestAWXSourceRefreshesTheInventoryTemplatesTarget pins where an imported source writes. In AWX a
// source refreshes the inventory it belongs to, and job templates name that inventory. Each source
// used to get a new "(dynamic)" inventory while templates kept the original, so a migrated template
// targeted the export's snapshot of hosts forever. A sole source now refreshes its own inventory.
// Two sources cannot share one here, since a refresh replaces the content whole, so they keep
// inventories of their own and the report says templates are not refreshed.
func TestAWXSourceRefreshesTheInventoryTemplatesTarget(t *testing.T) {
	t.Parallel()
	const fleet = `{"name": "fleet", "variables": "", "hosts": [{"name": "web1"}]}`
	template := `"job_templates": [{"name": "deploy", "playbook": "site.yml", "inventory": "fleet"}]`
	tests := []struct {
		Doc string
		// WantOnFleet names the sources that refresh the inventory the template targets.
		WantOnFleet []string
		// WantDynamic names the "(dynamic)" inventories the plan creates.
		WantDynamic []string
		WantWarning []string
	}{{ // Test 0: A sole top-level source refreshes the inventory it names.
		Doc: `{"inventories": [` + fleet + `], "inventory_sources": [{"name": "ec2", ` +
			`"source": "ec2", "inventory": "fleet"}], ` + template + `}`,
		WantOnFleet: []string{"ec2"},
		WantWarning: []string{`inventory source "ec2" refreshes inventory "fleet"`, "dropped then"},
	}, { // Test 1: A nested source that does not name its inventory feeds the one it sits under.
		Doc: `{"inventories": [{"name": "fleet", "hosts": [{"name": "web1"}], "related": ` +
			`{"inventory_sources": [{"name": "ec2", "source": "ec2"}]}}], ` + template + `}`,
		WantOnFleet: []string{"ec2"},
		WantWarning: []string{`inventory source "ec2" refreshes inventory "fleet"`},
	}, { // Test 2: The same source listed nested and at the top level imports once.
		Doc: `{"inventories": [{"name": "fleet", "hosts": [{"name": "web1"}], "related": ` +
			`{"inventory_sources": [{"name": "ec2", "source": "ec2"}]}}], "inventory_sources": ` +
			`[{"name": "ec2", "source": "ec2", "inventory": "fleet"}], ` + template + `}`,
		WantOnFleet: []string{"ec2"},
	}, { // Test 3: Two sources on one inventory each keep an inventory of their own.
		Doc: `{"inventories": [` + fleet + `], "inventory_sources": [{"name": "ec2", ` +
			`"source": "ec2", "inventory": "fleet"}, {"name": "gcp", "source": "gcp_compute", ` +
			`"inventory": "fleet"}], ` + template + `}`,
		WantDynamic: []string{"ec2 (dynamic)", "gcp (dynamic)"},
		WantWarning: []string{`inventory "fleet" is fed by 2 sources in AWX`,
			`Templates that target "fleet" keep the hosts imported with it`},
	}, { // Test 4: A source naming an inventory the import did not create keeps its own.
		Doc: `{"inventories": [` + fleet + `], "inventory_sources": [{"name": "ec2", ` +
			`"source": "ec2", "inventory": "elsewhere"}], ` + template + `}`,
		WantDynamic: []string{"ec2 (dynamic)"},
		WantWarning: []string{`inventory source "ec2" feeds inventory`, "which this import did not create"},
	}, { // Test 5: A source naming no inventory keeps its own, as before.
		Doc:         `{"inventory_sources": [{"name": "ec2", "source": "ec2"}]}`,
		WantDynamic: []string{"ec2 (dynamic)"},
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			plan, err := FromAWX([]byte(test.Doc), importNow)
			if err != nil {
				t.Fatalf("FromAWX() error = %v", err)
			}
			fleetID, dynamic := "", []string{}
			for _, inv := range plan.Inventories {
				switch {
				case inv.Name == "fleet":
					fleetID = inv.ID
				case strings.HasSuffix(inv.Name, " (dynamic)"):
					dynamic = append(dynamic, inv.Name)
				}
			}
			onFleet := []string{}
			for _, src := range plan.Sources {
				if fleetID != "" && src.InventoryID == fleetID {
					onFleet = append(onFleet, src.Name)
				}
			}
			if diff := cmp.Diff(test.WantOnFleet, onFleet, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("sources on the template's inventory mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(test.WantDynamic, dynamic, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("dynamic inventories mismatch (-want +got):\n%s", diff)
			}
			for _, tpl := range plan.Templates {
				if fleetID != "" && tpl.InventoryID != fleetID {
					t.Errorf("template %q targets %q, want the fleet inventory %q", tpl.Name,
						tpl.InventoryID, fleetID)
				}
			}
			if len(test.WantWarning) > 0 {
				if _, ok := warningContaining(t, plan.Warnings, test.WantWarning...); !ok {
					t.Errorf("missing warning %q.\nwarnings: %v", test.WantWarning, plan.Warnings)
				}
			}
		})
	}
}
