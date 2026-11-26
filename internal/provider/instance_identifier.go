package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// policyInstanceModel is an instance as the Autoscaler APIs identify it,
// shared by attachments, onboardings and the lucidity_instance data source.
type policyInstanceModel struct {
	CloudProvider          types.String `tfsdk:"cloud_provider"`
	CloudProviderAccountID types.String `tfsdk:"cloud_provider_account_id"`
	ResourceGroup          types.String `tfsdk:"resource_group"`
	InstanceID             types.String `tfsdk:"instance_id"`
}

// instanceIdentifierAttribute is the instance_identifier schema. Every
// field forces replacement: a different instance is a different object.
func instanceIdentifierAttribute(description string) schema.SingleNestedAttribute {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	return schema.SingleNestedAttribute{
		Required:    true,
		Description: description,
		Attributes: map[string]schema.Attribute{
			"cloud_provider": schema.StringAttribute{
				Required:      true,
				Description:   "AWS, AZURE, or GCP.",
				Validators:    []validator.String{stringvalidator.OneOf("AWS", "AZURE", "GCP")},
				PlanModifiers: replace,
			},
			"cloud_provider_account_id": schema.StringAttribute{
				Required:      true,
				Description:   "The AWS account ID (12 digits), Azure subscription ID, or GCP project ID.",
				PlanModifiers: replace,
			},
			"resource_group": schema.StringAttribute{
				Optional:      true,
				Description:   "AZURE only, and required there: the VM's resource group.",
				PlanModifiers: replace,
			},
			"instance_id": schema.StringAttribute{
				Required:      true,
				Description:   "The instance ID (the VM name in Azure and GCP).",
				PlanModifiers: replace,
			},
		},
	}
}

// validateInstanceIdentifier checks instance_identifier in a resource
// config. The whole object can be unknown at validate time (built from
// another resource's output), so it's read as an Object first and the
// checks wait until it's known.
func validateInstanceIdentifier(ctx context.Context, cfg tfsdk.Config, diags *diag.Diagnostics) {
	var obj types.Object
	diags.Append(cfg.GetAttribute(ctx, path.Root("instance_identifier"), &obj)...)
	if diags.HasError() || obj.IsNull() || obj.IsUnknown() {
		return
	}
	var id policyInstanceModel
	diags.Append(obj.As(ctx, &id, basetypes.ObjectAsOptions{})...)
	if diags.HasError() || id.CloudProvider.IsUnknown() || id.CloudProvider.IsNull() {
		return
	}
	rg := path.Root("instance_identifier").AtName("resource_group")
	switch id.CloudProvider.ValueString() {
	case "AZURE":
		if isMissingRequiredString(id.ResourceGroup) {
			diags.AddAttributeError(rg, "Missing resource_group for Azure", "instance_identifier.resource_group is required when cloud_provider is \"AZURE\".")
		}
	default:
		if !id.ResourceGroup.IsNull() && !id.ResourceGroup.IsUnknown() {
			diags.AddAttributeError(rg, "resource_group is Azure-only", fmt.Sprintf("instance_identifier.resource_group only applies when cloud_provider is \"AZURE\", got %q. Remove it.", id.CloudProvider.ValueString()))
		}
	}
	if id.CloudProvider.ValueString() == "AWS" {
		if acct := id.CloudProviderAccountID; !acct.IsUnknown() && !awsAccountIDPattern.MatchString(acct.ValueString()) {
			diags.AddAttributeError(path.Root("instance_identifier").AtName("cloud_provider_account_id"), "Invalid AWS account ID format",
				fmt.Sprintf("instance_identifier.cloud_provider_account_id must be exactly 12 digits for cloud_provider = \"AWS\", got: %q.", acct.ValueString()))
		}
	}
}

func instanceFromModel(i *policyInstanceModel) client.PolicyInstanceIdentifier {
	return client.PolicyInstanceIdentifier{
		CloudProvider:          i.CloudProvider.ValueString(),
		CloudProviderAccountID: i.CloudProviderAccountID.ValueString(),
		ResourceGroup:          i.ResourceGroup.ValueString(),
		InstanceID:             i.InstanceID.ValueString(),
	}
}

// instanceKey is "<cloud>/<account>/<instance_id>", with "/<resource_group>"
// before the instance ID for Azure.
func instanceKey(i *policyInstanceModel) string {
	parts := []string{i.CloudProvider.ValueString(), i.CloudProviderAccountID.ValueString()}
	if i.CloudProvider.ValueString() == "AZURE" {
		parts = append(parts, i.ResourceGroup.ValueString())
	}
	return strings.Join(append(parts, i.InstanceID.ValueString()), "/")
}

// parseInstanceKey reads instanceKey's format back.
func parseInstanceKey(s string) (*policyInstanceModel, error) {
	parts := strings.Split(s, "/")
	want := 3
	if len(parts) > 0 && parts[0] == "AZURE" {
		want = 4
	}
	if len(parts) != want {
		return nil, fmt.Errorf("expected \"<cloud_provider>/<cloud_provider_account_id>/<instance_id>\" (Azure: \"AZURE/<subscription_id>/<resource_group>/<vm_name>\"), got %q", s)
	}
	m := &policyInstanceModel{
		CloudProvider:          types.StringValue(parts[0]),
		CloudProviderAccountID: types.StringValue(parts[1]),
		ResourceGroup:          types.StringNull(),
		InstanceID:             types.StringValue(parts[want-1]),
	}
	if want == 4 {
		m.ResourceGroup = types.StringValue(parts[2])
	}
	return m, nil
}
