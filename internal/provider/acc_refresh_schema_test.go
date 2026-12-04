package provider

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/client"
)

// accDeptFilePath is the CSV file with the extra dept column, as the server
// sees it (testacc/fixtures/data is mounted at /opt/midpoint/var/data).
const accDeptFilePath = "/opt/midpoint/var/data/accounts-dept.csv"

// accCSVRefreshConfig is accCSVResourceConfig with refresh_schema =
// "on_connector_change" and, when filePath is set, the fixture's
// configurationProperties with filePath replaced.
func accCSVRefreshConfig(fixtures accCSV, name, schemaHandling, filePath string) string {
	cc := fmt.Sprintf("yamldecode(file(%q))", filepath.Join(fixtures.dir, "connector-configuration.yaml"))
	if filePath != "" {
		cc = fmt.Sprintf("{ configurationProperties = merge(%s.configurationProperties, { filePath = %q }) }", cc, filePath)
	}
	return fmt.Sprintf(`
resource "midpoint_resource" "csv" {
  name        = %q
  description = "Acceptance CSV resource"
  connector {
    type    = %q
    version = %q
  }
  connector_configuration = %s
  schema_handling         = yamldecode(file(%q))
  refresh_schema          = "on_connector_change"
}
`, name, accCSVConnectorType, fixtures.connectorVersion, cc, filepath.Join(fixtures.dir, schemaHandling))
}

// accRawResource reads resources/oid with noFetch, as midPoint returns it
// (not canonicalized, so the cached schema/definition is there).
func accRawResource(c *client.Client, oid string) (map[string]any, error) {
	obj, err := c.Get(context.Background(), "resources", oid, client.GetOptions{Options: []string{"noFetch"}, Exclude: readExcludes})
	if err != nil {
		return nil, err
	}
	return obj.Body, nil
}

// accCachedSchemaHasDept checks whether the schema midPoint cached for addr
// holds the dept column.
func accCachedSchemaHasDept(c *client.Client, addr string, want bool) resource.TestCheckFunc {
	return func(st *terraform.State) error {
		oid, err := accResourceOID(st, addr)
		if err != nil {
			return err
		}
		body, err := accRawResource(c, oid)
		if err != nil {
			return err
		}
		schema, _ := body["schema"].(map[string]any)
		definition := fmt.Sprint(schema["definition"])
		if schema["definition"] == nil {
			return fmt.Errorf("resource %s has no cached schema", oid)
		}
		if got := strings.Contains(definition, "dept"); got != want {
			return fmt.Errorf("cached schema holds dept: %v, want %v", got, want)
		}
		return nil
	}
}

// TestAccResource_refreshSchemaOnConnectorChange: one apply switches the CSV
// file to one with an extra column and maps that column; with refresh_schema
// = "on_connector_change" midPoint holds the new column in its cached schema
// afterwards, and the re-plan is empty. The filePath change also goes through
// the namespace-qualified property path.
func TestAccResource_refreshSchemaOnConnectorChange(t *testing.T) {
	testAccPreCheck(t)
	c := accClient(t)
	fixtures := accCSVFixtures(t, c)
	name := acctest.RandomWithPrefix("tf-acc-csv-refresh")
	const addr = "midpoint_resource.csv"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             accResourceGone(c),
		Steps: []resource.TestStep{
			{
				Config: accCSVRefreshConfig(fixtures, name, "schema-handling.yaml", ""),
				Check: resource.ComposeTestCheckFunc(
					// Cache the schema of accounts.csv, as a first use of the
					// resource would.
					func(st *terraform.State) error {
						oid, err := accResourceOID(st, addr)
						if err != nil {
							return err
						}
						result, err := c.TestResource(context.Background(), oid)
						if err != nil {
							return err
						}
						if !result.Passed() {
							return fmt.Errorf("connection test: %s: %s", result.Status, result.Message)
						}
						return nil
					},
					accCachedSchemaHasDept(c, addr, false),
				),
			},
			{
				Config: accCSVRefreshConfig(fixtures, name, "schema-handling-dept.yaml", accDeptFilePath),
				Check: resource.ComposeTestCheckFunc(
					accCachedSchemaHasDept(c, addr, true),
					func(st *terraform.State) error {
						oid, err := accResourceOID(st, addr)
						if err != nil {
							return err
						}
						body, err := accRawResource(c, oid)
						if err != nil {
							return err
						}
						cc, _ := body["connectorConfiguration"].(map[string]any)
						cp, _ := cc["configurationProperties"].(map[string]any)
						if cp["filePath"] != accDeptFilePath {
							return fmt.Errorf("stored filePath = %v, want %s", cp["filePath"], accDeptFilePath)
						}
						if !strings.Contains(fmt.Sprint(body["schemaHandling"]), "ri:dept") {
							return fmt.Errorf("schemaHandling has no ri:dept attribute: %v", body["schemaHandling"])
						}
						return nil
					},
				),
			},
		},
	})
}
