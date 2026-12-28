package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// Terraform-level tests: terraform-plugin-testing drives the real Terraform
// CLI (plan, apply, refresh, import) against the provider, with the API
// client pointed at one of the package's httptest mock servers.

// mockProviderConfig is the provider block used by every harness test. The
// dashboard URL must pass the OneOf validator; the base URL comes from the
// mock instead.
const mockProviderConfig = `
provider "lucidity" {
  refresh_token          = "mock-access-key.mock-secret-key"
  lucidity_dashboard_url = "https://www.web.lucidity.dev/dashboard"
}
`

// mockFactories returns provider factories whose client talks to the mock
// behind c. Credential env vars are cleared so a developer's real token
// can't reach the mock or mix with the configured one.
func mockFactories(t *testing.T, c *client.Client) map[string]func() (tfprotov6.ProviderServer, error) {
	t.Helper()
	for _, env := range []string{"LUCIDITY_REFRESH_TOKEN", "LUCIDITY_CLIENT_ID", "LUCIDITY_CLIENT_SECRET"} {
		t.Setenv(env, "")
	}
	return map[string]func() (tfprotov6.ProviderServer, error){
		"lucidity": providerserver.NewProtocol6WithError(&LucidityProvider{version: "test", baseURLOverride: c.BaseURL()}),
	}
}

// TestHarness_ServiceAccountApplyPlanImport proves the harness end to end:
// apply, an empty second plan, import by ID, and destroy, through Terraform.
func TestHarness_ServiceAccountApplyPlanImport(t *testing.T) {
	c, m := newMockSAServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: mockFactories(t, c),
		Steps: []resource.TestStep{
			{
				Config: mockProviderConfig + `
resource "lucidity_service_account" "ci" {
  name        = "ci-pipeline"
  description = "Terraform pipeline"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrSet("lucidity_service_account.ci", "id"),
					resource.TestCheckResourceAttr("lucidity_service_account.ci", "name", "ci-pipeline"),
				),
			},
			{
				ResourceName:      "lucidity_service_account.ci",
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
	if len(m.accounts) != 0 {
		t.Fatalf("destroy left %d service accounts on the mock", len(m.accounts))
	}
}
