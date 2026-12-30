package provider

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// These drive the provider's tfprotov6.ProviderServer RPCs directly, because
// `terraform plan` against an empty config (no resources/data sources) never
// calls ValidateProviderConfig or ConfigureProvider at all — Terraform prunes
// a provider that nothing in the graph references. That makes "terraform
// plan succeeds" alone a weak signal for Phase 1: it would pass even with
// broken auth wiring. Exercising the RPCs directly is what actually proves
// ConfigValidators and Configure behave correctly.

// testLucidityDashboardURL is a valid lucidity_dashboard_url value for tests that
// aren't specifically exercising deployment-selection behavior.
const testLucidityDashboardURL = "https://www.web.lucidity.dev/dashboard"

func providerConfigType() tftypes.Object {
	return tftypes.Object{
		AttributeTypes: map[string]tftypes.Type{
			"refresh_token":                    tftypes.String,
			"refresh_token_file":               tftypes.String,
			"refresh_token_command":            tftypes.String,
			"client_id":                        tftypes.String,
			"client_secret":                    tftypes.String,
			"client_secret_file":               tftypes.String,
			"client_secret_command":            tftypes.String,
			"lucidity_dashboard_url":           tftypes.String,
			"max_parallel_requests":            tftypes.Number,
			"proactive_refresh_buffer_minutes": tftypes.Number,
			"lucidity_dashboard_account_name":  tftypes.String,
		},
	}
}

func newTestProviderServer(t *testing.T) tfprotov6.ProviderServer {
	t.Helper()
	return providerserver.NewProtocol6(New("test")())()
}

func strVal(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }

func numVal(n int64) tftypes.Value { return tftypes.NewValue(tftypes.Number, n) }

func configValue(t *testing.T, set map[string]tftypes.Value) *tfprotov6.DynamicValue {
	t.Helper()
	objType := providerConfigType()
	full := map[string]tftypes.Value{}
	for name, ty := range objType.AttributeTypes {
		if v, ok := set[name]; ok {
			full[name] = v
		} else {
			full[name] = tftypes.NewValue(ty, nil)
		}
	}
	dv, err := tfprotov6.NewDynamicValue(objType, tftypes.NewValue(objType, full))
	if err != nil {
		t.Fatalf("NewDynamicValue: %v", err)
	}
	return &dv
}

func hasErrorDiagnostic(diags []*tfprotov6.Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			return true
		}
	}
	return false
}

func TestProviderRPC_ValidateConfig_RejectsConflictingTokenSources(t *testing.T) {
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":                   strVal("direct-token"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
		"refresh_token_file":              strVal("token.txt"),
	})

	resp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ValidateProviderConfig: %v", err)
	}
	if !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected an error diagnostic for conflicting refresh-token sources, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_ValidateConfig_AllowsExactlyOneTokenSource(t *testing.T) {
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":                   strVal("direct-token"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
		"lucidity_dashboard_url":          strVal(testLucidityDashboardURL),
	})

	resp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ValidateProviderConfig: %v", err)
	}
	if hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected no error diagnostic, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_ValidateConfig_RejectsUnknownLucidityDashboardURL(t *testing.T) {
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":                   strVal("direct-token"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
		"lucidity_dashboard_url":          strVal("https://not-a-real-lucidity-deployment.example.com"),
	})

	resp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ValidateProviderConfig: %v", err)
	}
	if !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected an error diagnostic for an unrecognized lucidity_dashboard_url, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_ValidateConfig_RejectsMissingLucidityDashboardURL(t *testing.T) {
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":                   strVal("direct-token"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
	})

	resp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ValidateProviderConfig: %v", err)
	}
	if !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected an error diagnostic for a missing (required) lucidity_dashboard_url, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_Configure_ErrorsWithNoTokenSource(t *testing.T) {
	clearCredentialEnv(t)
	srv := newTestProviderServer(t)
	cfg := configValue(t, nil)

	resp, err := srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ConfigureProvider: %v", err)
	}
	if !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected an error diagnostic for a missing refresh token, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_Configure_SucceedsWithDirectToken(t *testing.T) {
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":                   strVal("dummy-token"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
		"lucidity_dashboard_url":          strVal(testLucidityDashboardURL),
	})

	resp, err := srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ConfigureProvider: %v", err)
	}
	if hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected no error diagnostic, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_Configure_MapsEveryKnownLucidityDashboardURL(t *testing.T) {
	for _, d := range knownDeployments {
		d := d
		t.Run(d.lucidityDashboardURL, func(t *testing.T) {
			srv := newTestProviderServer(t)
			cfg := configValue(t, map[string]tftypes.Value{
				"refresh_token":                   strVal("dummy-token"),
				"lucidity_dashboard_account_name": strVal("Test Account"),
				"lucidity_dashboard_url":          strVal(d.lucidityDashboardURL),
			})

			resp, err := srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: cfg})
			if err != nil {
				t.Fatalf("ConfigureProvider: %v", err)
			}
			if hasErrorDiagnostic(resp.Diagnostics) {
				t.Fatalf("expected no error diagnostic for a known deployment, got: %+v", resp.Diagnostics)
			}
		})
	}
}

func TestProviderRPC_ValidateConfig_AcceptsInRangeProactiveRefreshBuffer(t *testing.T) {
	for _, minutes := range []int64{1, 7, 14} {
		minutes := minutes
		t.Run(fmt.Sprintf("%d", minutes), func(t *testing.T) {
			srv := newTestProviderServer(t)
			cfg := configValue(t, map[string]tftypes.Value{
				"refresh_token":                    strVal("direct-token"),
				"lucidity_dashboard_account_name":  strVal("Test Account"),
				"lucidity_dashboard_url":           strVal(testLucidityDashboardURL),
				"proactive_refresh_buffer_minutes": numVal(minutes),
			})

			resp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
			if err != nil {
				t.Fatalf("ValidateProviderConfig: %v", err)
			}
			if hasErrorDiagnostic(resp.Diagnostics) {
				t.Fatalf("expected no error diagnostic for %d minutes, got: %+v", minutes, resp.Diagnostics)
			}
		})
	}
}

func TestProviderRPC_ValidateConfig_RejectsOutOfRangeProactiveRefreshBuffer(t *testing.T) {
	for _, minutes := range []int64{0, 15, -1} {
		minutes := minutes
		t.Run(fmt.Sprintf("%d", minutes), func(t *testing.T) {
			srv := newTestProviderServer(t)
			cfg := configValue(t, map[string]tftypes.Value{
				"refresh_token":                    strVal("direct-token"),
				"lucidity_dashboard_account_name":  strVal("Test Account"),
				"lucidity_dashboard_url":           strVal(testLucidityDashboardURL),
				"proactive_refresh_buffer_minutes": numVal(minutes),
			})

			resp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
			if err != nil {
				t.Fatalf("ValidateProviderConfig: %v", err)
			}
			if !hasErrorDiagnostic(resp.Diagnostics) {
				t.Fatalf("expected an error diagnostic for %d minutes (must be 1-14), got: %+v", minutes, resp.Diagnostics)
			}
		})
	}
}

func TestProviderRPC_Configure_SucceedsWithProactiveRefreshBufferUnset(t *testing.T) {
	// Regression guard: leaving the new attribute unset must still configure
	// cleanly, using client.DefaultProactiveRefreshAge.
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":                   strVal("dummy-token"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
		"lucidity_dashboard_url":          strVal(testLucidityDashboardURL),
	})

	resp, err := srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ConfigureProvider: %v", err)
	}
	if hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected no error diagnostic, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_ValidateConfig_RejectsZeroMaxParallelRequests(t *testing.T) {
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":                   strVal("direct-token"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
		"lucidity_dashboard_url":          strVal(testLucidityDashboardURL),
		"max_parallel_requests":           numVal(0),
	})

	resp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ValidateProviderConfig: %v", err)
	}
	if !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected an error diagnostic for max_parallel_requests=0, got: %+v", resp.Diagnostics)
	}
}

func TestProviderRPC_ValidateConfig_RejectsRefreshTokenWithClientCredentials(t *testing.T) {
	for name, set := range map[string]map[string]tftypes.Value{
		"refresh_token + client_secret":  {"refresh_token": strVal("t"), "client_secret": strVal("s")},
		"refresh_token_file + client_id": {"refresh_token_file": strVal("token.txt"), "client_id": strVal("svc-1")},
		"two client secret sources":      {"client_id": strVal("svc-1"), "client_secret": strVal("s"), "client_secret_command": strVal("echo s")},
	} {
		set["lucidity_dashboard_url"] = strVal(testLucidityDashboardURL)
		set["lucidity_dashboard_account_name"] = strVal("Test Account")
		resp, err := newTestProviderServer(t).ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: configValue(t, set)})
		if err != nil {
			t.Fatalf("%s: ValidateProviderConfig: %v", name, err)
		}
		if !hasErrorDiagnostic(resp.Diagnostics) {
			t.Errorf("%s: expected an error diagnostic, got: %+v", name, resp.Diagnostics)
		}
	}
}

func TestProviderRPC_Configure_SucceedsWithServiceAccount(t *testing.T) {
	clearCredentialEnv(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"client_id":                       strVal("svc-1"),
		"client_secret":                   strVal("s3cret"),
		"lucidity_dashboard_account_name": strVal("Test Account"),
		"lucidity_dashboard_url":          strVal(testLucidityDashboardURL),
	})
	resp, err := newTestProviderServer(t).ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ConfigureProvider: %v", err)
	}
	if hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected no error diagnostic, got: %+v", resp.Diagnostics)
	}
}

// lucidity_dashboard_account_name is optional: nothing in the API takes or
// checks it.
func TestProviderRPC_Configure_SucceedsWithoutAccountName(t *testing.T) {
	srv := newTestProviderServer(t)
	cfg := configValue(t, map[string]tftypes.Value{
		"refresh_token":          strVal("dummy-token"),
		"lucidity_dashboard_url": strVal(testLucidityDashboardURL),
	})

	vresp, err := srv.ValidateProviderConfig(context.Background(), &tfprotov6.ValidateProviderConfigRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ValidateProviderConfig: %v", err)
	}
	if hasErrorDiagnostic(vresp.Diagnostics) {
		t.Fatalf("expected no validate error without lucidity_dashboard_account_name, got: %+v", vresp.Diagnostics)
	}
	resp, err := srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: cfg})
	if err != nil {
		t.Fatalf("ConfigureProvider: %v", err)
	}
	if hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("expected no configure error without lucidity_dashboard_account_name, got: %+v", resp.Diagnostics)
	}
}

func TestProvider_RegisteredTypes(t *testing.T) {
	ctx := context.Background()
	resp, err := providerserver.NewProtocol6(New("test")())().GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}
	var res, ds []string
	for name := range resp.ResourceSchemas {
		res = append(res, name)
	}
	for name := range resp.DataSourceSchemas {
		ds = append(ds, name)
	}
	sort.Strings(res)
	sort.Strings(ds)
	wantRes := []string{"lucidity_service_account", "lucidity_service_account_credential", "lucidity_tenant", "lucidity_user"}
	wantDS := []string{"lucidity_roles", "lucidity_service_accounts", "lucidity_tenants", "lucidity_users"}
	if !slices.Equal(res, wantRes) || !slices.Equal(ds, wantDS) {
		t.Fatalf("resources = %v, data sources = %v; want %v and %v", res, ds, wantRes, wantDS)
	}
}

func TestUserAgent(t *testing.T) {
	for _, tc := range []struct{ version, tf, want string }{
		{"0.2.0", "1.9.0", "terraform-provider-lucidity/0.2.0 (+https://registry.terraform.io/providers/Devaansh/lucidity) Terraform/1.9.0"},
		{"dev", "", "terraform-provider-lucidity/dev (+https://registry.terraform.io/providers/Devaansh/lucidity)"},
	} {
		if got := userAgent(tc.version, tc.tf); got != tc.want {
			t.Errorf("userAgent(%q, %q) = %q, want %q", tc.version, tc.tf, got, tc.want)
		}
	}
}

// As in v0.1.x, a credential that isn't known until apply doesn't stop the
// plan when the environment has one: both belong to the customer's one
// Lucidity account. Without one, the error names the setting.
func TestProviderRPC_Configure_UnknownCredential(t *testing.T) {
	configure := func(t *testing.T, attr string) []*tfprotov6.Diagnostic {
		t.Helper()
		set := map[string]tftypes.Value{"lucidity_dashboard_url": strVal(testLucidityDashboardURL)}
		set[attr] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
		resp, err := newTestProviderServer(t).ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: configValue(t, set)})
		if err != nil {
			t.Fatalf("ConfigureProvider: %v", err)
		}
		return resp.Diagnostics
	}
	for _, attr := range []string{
		"refresh_token", "refresh_token_file", "refresh_token_command",
		"client_id", "client_secret", "client_secret_file", "client_secret_command",
	} {
		t.Run(attr, func(t *testing.T) {
			clearCredentialEnv(t)
			if d := configure(t, attr); len(d) != 1 || !strings.Contains(d[0].Detail, attr+" is not known until apply") {
				t.Fatalf("without the environment: got %+v, want one error naming %s", d, attr)
			}
			t.Setenv("LUCIDITY_REFRESH_TOKEN", "env-token")
			if d := configure(t, attr); len(d) != 0 {
				t.Fatalf("with the environment: got %+v, want none", d)
			}
		})
	}
	t.Run("lucidity_dashboard_url", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("LUCIDITY_REFRESH_TOKEN", "env-token")
		if d := configure(t, "lucidity_dashboard_url"); len(d) != 1 || !strings.Contains(d[0].Detail, "lucidity_dashboard_url is not known until apply") {
			t.Fatalf("got %+v", d)
		}
	})
}

// The two tuning settings fall back to their defaults while unknown.
func TestProviderRPC_Configure_AcceptsUnknownTuning(t *testing.T) {
	unknown := tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	resp, err := newTestProviderServer(t).ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: configValue(t, map[string]tftypes.Value{
		"refresh_token": strVal("x"), "lucidity_dashboard_url": strVal(testLucidityDashboardURL),
		"max_parallel_requests": unknown, "proactive_refresh_buffer_minutes": unknown,
	})})
	if err != nil || hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("got %v / %+v", err, resp.Diagnostics)
	}
}
