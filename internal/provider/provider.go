// Package provider implements the Lucidity Terraform provider: Phase 1's
// authentication layer, plus Phase 2's lucidity_tenant resource and
// lucidity_tenants data source.
package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/providervalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

const defaultMaxParallelRequests = 10

var (
	_ provider.Provider                     = &LucidityProvider{}
	_ provider.ProviderWithConfigValidators = &LucidityProvider{}
)

// LucidityProvider is the top-level Terraform provider implementation.
type LucidityProvider struct {
	// version is injected by main.go, set at build time by GoReleaser.
	version string

	// baseURLOverride points the client at a mock server. Set only by tests;
	// lucidity_dashboard_url stays a closed set for users.
	baseURLOverride string
}

type lucidityProviderModel struct {
	RefreshToken                 types.String `tfsdk:"refresh_token"`
	RefreshTokenFile             types.String `tfsdk:"refresh_token_file"`
	RefreshTokenCommand          types.String `tfsdk:"refresh_token_command"`
	ClientID                     types.String `tfsdk:"client_id"`
	ClientSecret                 types.String `tfsdk:"client_secret"`
	ClientSecretFile             types.String `tfsdk:"client_secret_file"`
	ClientSecretCommand          types.String `tfsdk:"client_secret_command"`
	LucidityDashboardURL         types.String `tfsdk:"lucidity_dashboard_url"`
	MaxParallelRequests          types.Int64  `tfsdk:"max_parallel_requests"`
	ProactiveRefreshBufferMins   types.Int64  `tfsdk:"proactive_refresh_buffer_minutes"`
	LucidityDashboardAccountName types.String `tfsdk:"lucidity_dashboard_account_name"`
}

// LucidityClients bundles the API client made available to resources and
// data sources via their Configure methods. Only Client exists in Phase 1.
type LucidityClients struct {
	Client *client.Client
}

// New returns a provider.Provider factory, suitable for
// providerserver.ServeOpts. version should be injected by GoReleaser at
// build time; main.go defaults it to "dev" for local builds.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &LucidityProvider{version: version}
	}
}

func (p *LucidityProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "lucidity"
	resp.Version = p.version
}

func (p *LucidityProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Interact with the Lucidity cloud storage optimization platform.",
		Attributes: map[string]schema.Attribute{
			"refresh_token": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "Long-lived Lucidity refresh token for a user, supplied directly (format <accessKey>.<secretKey>, generated in the dashboard). Discouraged: the value ends up in your .tf config or, if fed from a data source, in Terraform state. Prefer refresh_token_file, refresh_token_command, or the LUCIDITY_REFRESH_TOKEN environment variable. At most one of refresh_token, refresh_token_file, or refresh_token_command may be set, and not together with service account credentials (client_id / client_secret*).",
			},
			"refresh_token_file": schema.StringAttribute{
				Optional:    true,
				Description: "Path to a local file containing only the Lucidity refresh token; its contents are trimmed of surrounding whitespace. Never sent anywhere but read into memory. At most one of refresh_token, refresh_token_file, or refresh_token_command may be set.",
			},
			"refresh_token_command": schema.StringAttribute{
				Optional:    true,
				Description: "Shell command whose trimmed stdout is used as the Lucidity refresh token, e.g. `vault kv get -field=token secret/lucidity`. Runs via the platform shell with a 30s timeout; stdout is never logged, including at TF_LOG=DEBUG. At most one of refresh_token, refresh_token_file, or refresh_token_command may be set.",
			},
			"client_id": schema.StringAttribute{
				Optional:    true,
				Description: "Client ID of a Lucidity service account credential, for authenticating as a service account instead of a user. Can also be set with the LUCIDITY_CLIENT_ID environment variable. Requires a client secret (client_secret, client_secret_file, client_secret_command, or LUCIDITY_CLIENT_SECRET). Can't be combined with a refresh token.",
			},
			"client_secret": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "Client secret of a Lucidity service account credential, supplied directly. Discouraged for the same reason as refresh_token; prefer client_secret_file, client_secret_command, or the LUCIDITY_CLIENT_SECRET environment variable. At most one of client_secret, client_secret_file, or client_secret_command may be set.",
			},
			"client_secret_file": schema.StringAttribute{
				Optional:    true,
				Description: "Path to a local file containing only the service account client secret; its contents are trimmed of surrounding whitespace. At most one of client_secret, client_secret_file, or client_secret_command may be set.",
			},
			"client_secret_command": schema.StringAttribute{
				Optional:    true,
				Description: "Shell command whose trimmed stdout is used as the service account client secret, e.g. `aws secretsmanager get-secret-value --secret-id lucidity/client-secret --query SecretString --output text`. Runs via the platform shell with a 30s timeout; stdout is never logged. At most one of client_secret, client_secret_file, or client_secret_command may be set.",
			},
			"lucidity_dashboard_url": schema.StringAttribute{
				Required:    true,
				Description: fmt.Sprintf("The URL you use to log in to the Lucidity dashboard. Determines the API base URL the provider talks to — there is no separate base-URL setting. Must be exactly one of: %s.", strings.Join(validLucidityDashboardURLs(), ", ")),
				Validators: []validator.String{
					stringvalidator.OneOf(validLucidityDashboardURLs()...),
				},
			},
			"max_parallel_requests": schema.Int64Attribute{
				Optional:    true,
				Description: fmt.Sprintf("Maximum number of concurrent Lucidity API requests. Defaults to %d.", defaultMaxParallelRequests),
				Validators: []validator.Int64{
					int64validator.AtLeast(1),
				},
			},
			"proactive_refresh_buffer_minutes": schema.Int64Attribute{
				Optional: true,
				Description: fmt.Sprintf(
					"How many minutes before the %d-minute access-token expiry to proactively renew it. Defaults to %d. Must be between 1 and %d.",
					int(client.AccessTokenTTL.Minutes()),
					int((client.AccessTokenTTL - client.DefaultProactiveRefreshAge).Minutes()),
					int(client.AccessTokenTTL.Minutes())-1,
				),
				Validators: []validator.Int64{
					int64validator.Between(1, int64(client.AccessTokenTTL.Minutes())-1),
				},
			},
			"lucidity_dashboard_account_name": schema.StringAttribute{
				// Optional: no Lucidity API takes it or can check it against the
				// token, so requiring it added a value with no effect. Kept so
				// existing configs that set it still work; it becomes a real
				// check if Lucidity ever exposes the token's account.
				Optional:    true,
				Description: "Optional and not used yet. The Lucidity dashboard account the credentials are expected to belong to. No Lucidity API currently reveals which account a token belongs to, so the provider cannot check it; it is accepted so a future release can verify it without a configuration change.",
			},
		},
	}
}

// ConfigValidators enforce one credential type with one source, at
// validate time, naming every attribute that was set:
//   - at most one secret source overall: a refresh token source or a client
//     secret source, never two (zero is valid — it means "use the
//     environment variables");
//   - client_id never alongside a refresh token source.
func (p *LucidityProvider) ConfigValidators(_ context.Context) []provider.ConfigValidator {
	return []provider.ConfigValidator{
		providervalidator.Conflicting(
			path.MatchRoot("refresh_token"),
			path.MatchRoot("refresh_token_file"),
			path.MatchRoot("refresh_token_command"),
			path.MatchRoot("client_secret"),
			path.MatchRoot("client_secret_file"),
			path.MatchRoot("client_secret_command"),
		),
		providervalidator.Conflicting(
			path.MatchRoot("client_id"),
			path.MatchRoot("refresh_token"),
			path.MatchRoot("refresh_token_file"),
			path.MatchRoot("refresh_token_command"),
		),
	}
}

func (p *LucidityProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var data lucidityProviderModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if data.LucidityDashboardURL.IsUnknown() {
		resp.Diagnostics.AddAttributeError(path.Root("lucidity_dashboard_url"), "Dashboard URL not known yet",
			"lucidity_dashboard_url is not known until apply. Set it from a value known at plan time, such as a variable.")
		return
	}

	credentials, err := resolveCredentials(ctx, credentialSources{
		RefreshToken:        data.RefreshToken.ValueString(),
		RefreshTokenFile:    data.RefreshTokenFile.ValueString(),
		RefreshTokenCommand: data.RefreshTokenCommand.ValueString(),
		ClientID:            data.ClientID.ValueString(),
		ClientSecret:        data.ClientSecret.ValueString(),
		ClientSecretFile:    data.ClientSecretFile.ValueString(),
		ClientSecretCommand: data.ClientSecretCommand.ValueString(),
	})
	if err != nil {
		detail := err.Error()
		// An unknown setting reads as unset, so the environment variables are
		// used until apply. If they don't help, unset isn't the real cause.
		for _, a := range []struct {
			name  string
			value types.String
		}{
			{"refresh_token", data.RefreshToken},
			{"refresh_token_file", data.RefreshTokenFile},
			{"refresh_token_command", data.RefreshTokenCommand},
			{"client_id", data.ClientID},
			{"client_secret", data.ClientSecret},
			{"client_secret_file", data.ClientSecretFile},
			{"client_secret_command", data.ClientSecretCommand},
		} {
			if a.value.IsUnknown() {
				detail += fmt.Sprintf("\n\n%s is not known until apply, so the plan can't use it. Set it from a value known at plan time, or set the environment variable as well.", a.name)
			}
		}
		resp.Diagnostics.AddError("Unable to resolve Lucidity credentials", detail)
		return
	}

	baseURL, ok := apiBaseURLFor(data.LucidityDashboardURL.ValueString())
	if p.baseURLOverride != "" {
		baseURL, ok = p.baseURLOverride, true
	}
	if !ok {
		// Unreachable in practice: the OneOf validator already rejects any
		// value not in knownDeployments before Configure runs. Kept as a
		// defensive check in case the validator and that table ever drift.
		resp.Diagnostics.AddAttributeError(
			path.Root("lucidity_dashboard_url"),
			"Unknown lucidity_dashboard_url",
			fmt.Sprintf("%q is not a recognized Lucidity dashboard login URL.", data.LucidityDashboardURL.ValueString()),
		)
		return
	}

	maxParallel := defaultMaxParallelRequests
	if !data.MaxParallelRequests.IsNull() && !data.MaxParallelRequests.IsUnknown() {
		maxParallel = int(data.MaxParallelRequests.ValueInt64())
	}

	proactiveRefreshAge := client.DefaultProactiveRefreshAge
	if !data.ProactiveRefreshBufferMins.IsNull() && !data.ProactiveRefreshBufferMins.IsUnknown() {
		bufferMinutes := data.ProactiveRefreshBufferMins.ValueInt64()
		proactiveRefreshAge = client.AccessTokenTTL - time.Duration(bufferMinutes)*time.Minute
	}

	apiClient := client.NewClient(baseURL, credentials,
		client.WithMaxParallelRequests(maxParallel),
		client.WithProactiveRefreshAge(proactiveRefreshAge),
		client.WithUserAgent(userAgent(p.version, req.TerraformVersion)),
	)
	apiClient.DebugLog = func(ctx context.Context, msg string, fields map[string]any) {
		tflog.Debug(ctx, msg, fields)
	}

	clients := &LucidityClients{Client: apiClient}
	resp.DataSourceData = clients
	resp.ResourceData = clients
}

// userAgent names the provider and Terraform versions, in the form
// HashiCorp's own providers use.
func userAgent(version, terraformVersion string) string {
	ua := fmt.Sprintf("terraform-provider-lucidity/%s (+https://registry.terraform.io/providers/Devaansh/lucidity)", version)
	if terraformVersion != "" {
		ua += " Terraform/" + terraformVersion
	}
	return ua
}

func (p *LucidityProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		newTenantResource,
		newServiceAccountResource,
		newServiceAccountCredentialResource,
		newUserResource,
	}
}

func (p *LucidityProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		newTenantsDataSource,
		newServiceAccountsDataSource,
		newUsersDataSource,
		newRolesDataSource,
	}
}
