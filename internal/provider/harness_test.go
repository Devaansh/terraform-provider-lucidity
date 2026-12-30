package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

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

func TestHarness_UserApplyPlanImport(t *testing.T) {
	c, m := newMockUserServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: mockFactories(t, c),
		Steps: []resource.TestStep{
			{
				Config: mockProviderConfig + `
resource "lucidity_user" "jane" {
  email = "jane@acme.com"
  name  = "Jane Doe"
  role_assignments = [
    { cloud_provider_account_id = "111111111111", role = "Viewer" },
    { cloud_provider_account_id = "222222222222", role = "Editor" },
  ]
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrSet("lucidity_user.jane", "id"),
					resource.TestCheckResourceAttr("lucidity_user.jane", "status", "ACTIVE"),
				),
			},
			{
				ResourceName:      "lucidity_user.jane",
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
	if len(m.users) != 0 {
		t.Fatalf("destroy left %d users on the mock", len(m.users))
	}
}

// A failure after the service account exists must not taint it: Terraform
// would delete and recreate it, and a deleted name can never be reused. The
// next apply finishes the setup in place instead.
func TestHarness_ServiceAccountPartialCreateIsNeverReplaced(t *testing.T) {
	const cfg = mockProviderConfig + `
resource "lucidity_service_account" "ci" {
  name        = "ci-pipeline"
  enabled     = false
  permissions = { "acme_123456789012" = ["Viewer"] }
}
`
	for name, reject := range map[string]func(m *mockSAServer, on bool){
		"roles rejected":   func(m *mockSAServer, on bool) { m.rejectPerms = on },
		"enabled rejected": func(m *mockSAServer, on bool) { m.rejectPatch = on },
	} {
		t.Run(name, func(t *testing.T) {
			c, m := newMockSAServer(t)
			set := func(on bool) func() {
				return func() { m.mu.Lock(); defer m.mu.Unlock(); reject(m, on) }
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: mockFactories(t, c),
				Steps: []resource.TestStep{
					{
						PreConfig:          set(true),
						Config:             cfg,
						ExpectNonEmptyPlan: true,
						Check:              resource.TestCheckResourceAttr("lucidity_service_account.ci", "id", "sa-1"),
					},
					{
						PreConfig: set(false),
						Config:    cfg,
						ConfigPlanChecks: resource.ConfigPlanChecks{
							PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction("lucidity_service_account.ci", plancheck.ResourceActionUpdate)},
							PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
						},
						Check: func(*terraform.State) error {
							m.mu.Lock()
							defer m.mu.Unlock()
							if m.sawCall("DELETE ") {
								return fmt.Errorf("the service account was deleted: %v", m.calls)
							}
							a := m.accounts["sa-1"]
							if a == nil || a.Enabled || len(m.perms["sa-1"]["acme_123456789012"]) != 1 {
								return fmt.Errorf("setup not finished: account %+v, roles %v", a, m.perms["sa-1"])
							}
							return nil
						},
					},
				},
			})
		})
	}
}

// A refresh token computed by another resource, with one in the environment
// too: the plan uses the environment's and the apply the configured one, as
// in v0.1.x.
func TestHarness_UnknownCredentialUsesTheEnvironmentUntilApply(t *testing.T) {
	c, _ := newMockSAServer(t)
	target, err := url.Parse(c.BaseURL())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	var tokens []string // refresh tokens exchanged, in order, without repeats
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/oauth2/token" {
			var body struct{ RefreshToken string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if len(tokens) == 0 || tokens[len(tokens)-1] != body.RefreshToken {
				tokens = append(tokens, body.RefreshToken)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()

	factories := mockFactories(t, client.NewClient(srv.URL, client.Credentials{RefreshToken: "unused"}))
	t.Setenv("LUCIDITY_REFRESH_TOKEN", "env-token")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: `
resource "terraform_data" "token" {
  input = "computed"
}
provider "lucidity" {
  refresh_token          = terraform_data.token.id
  lucidity_dashboard_url = "https://www.web.lucidity.dev/dashboard"
}
data "lucidity_service_accounts" "all" {}
resource "lucidity_service_account" "ci" {
  name = "ci-pipeline"
}
`,
			Check: resource.TestCheckResourceAttrSet("lucidity_service_account.ci", "id"),
		}},
	})
	mu.Lock()
	defer mu.Unlock()
	if len(tokens) != 2 || tokens[0] != "env-token" || tokens[1] == "" {
		t.Fatalf("got tokens %q, want env-token for the plan, then the configured one", tokens)
	}
}
