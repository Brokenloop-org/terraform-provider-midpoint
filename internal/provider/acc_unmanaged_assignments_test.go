package provider

import (
	"context"
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/client"
	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/normalize"
)

// accFocusAssignments checks that the live object at addr holds the wanted
// assignments and no others, in any order.
func accFocusAssignments(c *client.Client, addr string, want ...map[string]any) resource.TestCheckFunc {
	return func(st *terraform.State) error {
		rs, ok := st.RootModule().Resources[addr]
		if !ok {
			return fmt.Errorf("%s not in state", addr)
		}
		body, err := accGet(c, focusRestTypes[rs.Type], rs.Primary.Attributes["oid"])
		if err != nil {
			return err
		}
		if body == nil {
			return fmt.Errorf("%s does not exist in midPoint", addr)
		}
		got, _ := stripIDs(body["assignment"]).([]any)
		if len(got) != len(want) {
			return fmt.Errorf("%s holds %d assignments, want %d: %v", addr, len(got), len(want), got)
		}
		for _, w := range want {
			found := false
			for _, g := range got {
				if normalize.Equal(g, w) {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("%s holds no assignment equal to %v; it holds %v", addr, w, got)
			}
		}
		return nil
	}
}

// TestAccService_keepsOperatorAssignment is the case unmanaged_assignments =
// "keep" exists for: an operator places a service on an org in the GUI (an
// assignment of a role with orgRef), and a later change made through
// Terraform leaves the placement alone and plans no drift for it.
func TestAccService_keepsOperatorAssignment(t *testing.T) {
	testAccPreCheck(t)
	c := accClient(t)
	name := acctest.RandomWithPrefix("tf-acc-keep")
	cfg := func(desc string) string {
		return fmt.Sprintf(`
resource "midpoint_role" "member" {
  name = "%[1]s / member"
}

resource "midpoint_org" "soc" {
  name = "%[1]s / soc"
}

resource "midpoint_service" "app" {
  name                  = %[1]q
  description           = %[2]q
  archetype             = %[3]q
  unmanaged_assignments = "keep"

  # The operator's placement points at these; destroy the service first.
  depends_on = [midpoint_role.member, midpoint_org.soc]
}
`, name, desc, accApplicationArchetype)
	}
	archetype := map[string]any{"targetRef": map[string]any{
		"oid": accApplicationArchetype, "type": "ArchetypeType", "relation": "org:default",
	}}
	var serviceOID, roleOID, orgOID string
	var placement map[string]any
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             accFocusGone(c),
		Steps: []resource.TestStep{
			{
				Config: cfg("first"),
				Check: resource.ComposeAggregateTestCheckFunc(
					func(st *terraform.State) (err error) {
						if serviceOID, err = stateOID(st, "midpoint_service.app"); err != nil {
							return err
						}
						if roleOID, err = stateOID(st, "midpoint_role.member"); err != nil {
							return err
						}
						orgOID, err = stateOID(st, "midpoint_org.soc")
						return err
					},
					resource.TestCheckResourceAttr("midpoint_service.app", "unmanaged_assignments", "keep"),
					accFocusAssignments(c, "midpoint_service.app", archetype),
				),
			},
			{
				// An operator assigns the role with orgRef in the GUI. Terraform
				// then changes the description.
				PreConfig: func() {
					err := c.Modify(context.Background(), "services", serviceOID, []client.ItemDelta{{
						ModificationType: "add", Path: "assignment",
						Value: []any{map[string]any{
							"targetRef": map[string]any{"oid": roleOID, "type": "RoleType"},
							"orgRef":    map[string]any{"oid": orgOID, "type": "OrgType"},
						}},
					}}, nil)
					if err != nil {
						t.Fatal(err)
					}
					placement = map[string]any{
						"targetRef": map[string]any{"oid": roleOID, "type": "RoleType", "relation": "org:default"},
						"orgRef":    map[string]any{"oid": orgOID, "type": "OrgType", "relation": "org:default"},
					}
				},
				Config: cfg("second"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("midpoint_service.app", plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					accFocusItem(c, "midpoint_service.app", "description", "second"),
					// placement is set by PreConfig, so the check is built when it runs.
					func(st *terraform.State) error {
						return accFocusAssignments(c, "midpoint_service.app", archetype, placement)(st)
					},
					// The placement never entered state.
					resource.TestCheckResourceAttr("midpoint_service.app", "assignment.#", "0"),
				),
			},
			emptyPlanAfterRefresh(),
		},
	})
}
