package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// tenant_id: the Lucidity tenant a resource's or data source's API calls act
// on, sent as the X-tenant header. A tenant is one onboarded AWS account
// (Azure: subscription) under the caller's Lucidity account; its ID is the
// tenantId from GET /v1/tenants, "<account name>_<cloud account ID>"
// (lucidity_tenant.<name>.tenant_id). Service accounts hold roles per
// tenant, so their calls name one.
//
// It's set per resource/data source only, never on the provider: one
// workspace can act on several tenants. Unset, no header is sent.
//
// It only selects the tenant context of the calls, so changing it never
// replaces anything: the next apply just stores the new value.
const tenantIDDescription = "Lucidity tenant ID to act on, sent as the X-tenant header: lucidity_tenant.<name>.tenant_id, or a tenant_id from the lucidity_tenants data source " +
	"(`<Lucidity account name>_<cloud account ID>`, e.g. `acme_123456789012`). Matched exactly. " +
	"Set it when the provider authenticates as a service account, whose roles are granted per tenant. Unset: no X-tenant header is sent."

func tenantIDResourceAttribute() rschema.StringAttribute {
	return rschema.StringAttribute{
		Optional:    true,
		Description: tenantIDDescription,
		Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
	}
}

func tenantIDDataSourceAttribute() dsschema.StringAttribute {
	return dsschema.StringAttribute{
		Optional:    true,
		Description: tenantIDDescription,
		Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
	}
}

// withTenant scopes ctx's API calls to tenantID when it's set.
func withTenant(ctx context.Context, tenantID types.String) context.Context {
	if tenantID.IsNull() || tenantID.IsUnknown() {
		return ctx
	}
	return client.WithTenant(ctx, tenantID.ValueString())
}
