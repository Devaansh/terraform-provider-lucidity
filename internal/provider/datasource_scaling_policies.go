package provider

import (
	"context"
	"fmt"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

var (
	_ datasource.DataSource              = &scalingPoliciesDataSource{}
	_ datasource.DataSourceWithConfigure = &scalingPoliciesDataSource{}
	_ datasource.DataSource              = &scalingPolicyDataSource{}
	_ datasource.DataSourceWithConfigure = &scalingPolicyDataSource{}
)

// policyDataSourceAttributes are a policy's settings, as read-only
// attributes. capacity and performance are always objects here (unset
// settings are null inside them).
func policyDataSourceAttributes() map[string]schema.Attribute {
	num := func(desc string) schema.Int64Attribute {
		return schema.Int64Attribute{Computed: true, Description: desc}
	}
	return map[string]schema.Attribute{
		"name": schema.StringAttribute{Computed: true, Description: "Policy name."},
		"capacity": schema.SingleNestedAttribute{
			Computed:    true,
			Description: "Buffer and size settings. Unset settings are null.",
			Attributes: map[string]schema.Attribute{
				"desired_utilization_percent": num(descDesiredUtilization),
				"max_disk_pool_size_gib":      num(descMaxDiskPool),
				"min_buffer_size_gib":         num(descMinBuffer),
				"max_buffer_size_gib":         num(descMaxBuffer),
			},
		},
		"performance": schema.SingleNestedAttribute{
			Computed:    true,
			Description: "Disk size and provisioned performance. Unset settings are null.",
			Attributes: map[string]schema.Attribute{
				"min_disk_size_gib":           num(descMinDiskSize),
				"max_disk_size_gib":           num(descMaxDiskSize),
				"provisioned_iops":            num(descProvisionedIops),
				"provisioned_throughput_mbps": num(descProvisionedTput),
			},
		},
		"attached_instance_count": num("How many running instances use the policy (stopped instances aren't counted)."),
	}
}

// policyDataSourceModel is a policy's read-only view.
type policyDataSourceModel struct {
	ID                    types.String `tfsdk:"id"`
	Name                  types.String `tfsdk:"name"`
	Capacity              types.Object `tfsdk:"capacity"`
	Performance           types.Object `tfsdk:"performance"`
	AttachedInstanceCount types.Int64  `tfsdk:"attached_instance_count"`
}

func policyToDataSourceModel(p *client.ScalingPolicy) (policyDataSourceModel, error) {
	m := policyDataSourceModel{
		ID:                    types.StringValue(strconv.FormatInt(p.ID, 10)),
		Name:                  types.StringValue(p.Name),
		AttachedInstanceCount: types.Int64Value(p.AttachedInstanceCount),
	}
	var diags diag.Diagnostics
	m.Capacity, diags = capacityObject(p.Policy.Capacity)
	if diags.HasError() {
		return m, fmt.Errorf("capacity: %v", diags)
	}
	m.Performance, diags = performanceObject(p.Policy.Performance, false)
	if diags.HasError() {
		return m, fmt.Errorf("performance: %v", diags)
	}
	return m, nil
}

// ---- lucidity_scaling_policies ----

func newScalingPoliciesDataSource() datasource.DataSource {
	return &scalingPoliciesDataSource{}
}

type scalingPoliciesDataSource struct {
	client *client.Client
}

type scalingPoliciesDataSourceModel struct {
	TenantID types.String            `tfsdk:"tenant_id"`
	Policies []policyDataSourceModel `tfsdk:"policies"`
}

func (d *scalingPoliciesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_scaling_policies"
}

func (d *scalingPoliciesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = dataSourceClient(req, resp)
}

func (d *scalingPoliciesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	item := policyDataSourceAttributes()
	item["id"] = schema.StringAttribute{Computed: true, Description: "Lucidity's numeric ID for the policy. 0 is the Default policy."}
	resp.Schema = schema.Schema{
		Description: "Lists every scaling policy in the caller's Lucidity account. The first is always the Default policy (id 0), which applies to every managed instance without another policy.",
		Attributes: map[string]schema.Attribute{
			"tenant_id": tenantIDDataSourceAttribute(),
			"policies": schema.ListNestedAttribute{
				Computed:     true,
				Description:  "Every scaling policy in the account, the Default policy first.",
				NestedObject: schema.NestedAttributeObject{Attributes: item},
			},
		},
	}
}

func (d *scalingPoliciesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var tenantID types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("tenant_id"), &tenantID)...)
	if resp.Diagnostics.HasError() {
		return
	}
	policies, err := d.client.ListScalingPolicies(withTenant(ctx, tenantID))
	if err != nil {
		resp.Diagnostics.AddError("Unable to list Lucidity scaling policies", err.Error())
		return
	}
	state := scalingPoliciesDataSourceModel{TenantID: tenantID, Policies: make([]policyDataSourceModel, 0, len(policies))}
	for i := range policies {
		m, err := policyToDataSourceModel(&policies[i])
		if err != nil {
			resp.Diagnostics.AddError("Unable to read Lucidity scaling policy", err.Error())
			return
		}
		state.Policies = append(state.Policies, m)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// ---- lucidity_scaling_policy ----

func newScalingPolicyDataSource() datasource.DataSource {
	return &scalingPolicyDataSource{}
}

type scalingPolicyDataSource struct {
	client *client.Client
}

type attachedInstanceModel struct {
	CloudProvider          types.String `tfsdk:"cloud_provider"`
	CloudProviderAccountID types.String `tfsdk:"cloud_provider_account_id"`
	ResourceGroup          types.String `tfsdk:"resource_group"`
	InstanceID             types.String `tfsdk:"instance_id"`
}

type scalingPolicyDataSourceModel struct {
	ID                    types.String            `tfsdk:"id"`
	TenantID              types.String            `tfsdk:"tenant_id"`
	Name                  types.String            `tfsdk:"name"`
	Capacity              types.Object            `tfsdk:"capacity"`
	Performance           types.Object            `tfsdk:"performance"`
	AttachedInstanceCount types.Int64             `tfsdk:"attached_instance_count"`
	AttachedInstances     []attachedInstanceModel `tfsdk:"attached_instances"`
}

func (d *scalingPolicyDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_scaling_policy"
}

func (d *scalingPolicyDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = dataSourceClient(req, resp)
}

func (d *scalingPolicyDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	attrs := policyDataSourceAttributes()
	attrs["id"] = schema.StringAttribute{
		Required:    true,
		Description: "The policy's numeric ID. \"0\" is the Default policy: its attached_instances are the running instances with no other policy.",
	}
	attrs["tenant_id"] = tenantIDDataSourceAttribute()
	attrs["attached_instances"] = schema.ListNestedAttribute{
		Computed: true,
		Description: "The running instances on this policy, in the same form as lucidity_scaling_policy_attachment's instance_identifier. " +
			"Stopped instances are left out (they keep the policy). Azure scale-set instances, and instances without a resource group or a matching tenant, are counted in attached_instance_count but not listed.",
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"cloud_provider":            schema.StringAttribute{Computed: true, Description: "AWS, AZURE or GCP."},
			"cloud_provider_account_id": schema.StringAttribute{Computed: true, Description: "AWS account ID, Azure subscription ID or GCP project ID."},
			"resource_group":            schema.StringAttribute{Computed: true, Description: "Azure only: the VM's resource group."},
			"instance_id":               schema.StringAttribute{Computed: true, Description: "Instance ID (the VM name in Azure)."},
		}},
	}
	resp.Schema = schema.Schema{
		Description: "One scaling policy, with the instances it's attached to. Use id \"0\" for the Default policy.",
		Attributes:  attrs,
	}
}

func (d *scalingPolicyDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg scalingPolicyDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := strconv.ParseInt(cfg.ID.ValueString(), 10, 64)
	if err != nil || id < 0 {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Invalid scaling policy ID", fmt.Sprintf("expected a numeric scaling policy ID (0 for the Default policy), got %q", cfg.ID.ValueString()))
		return
	}
	p, err := d.client.GetScalingPolicy(withTenant(ctx, cfg.TenantID), id)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read Lucidity scaling policy", err.Error())
		return
	}
	m, err := policyToDataSourceModel(p)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read Lucidity scaling policy", err.Error())
		return
	}
	state := scalingPolicyDataSourceModel{
		ID: cfg.ID, TenantID: cfg.TenantID, Name: m.Name, Capacity: m.Capacity, Performance: m.Performance,
		AttachedInstanceCount: m.AttachedInstanceCount, AttachedInstances: make([]attachedInstanceModel, 0, len(p.AttachedInstances)),
	}
	for _, i := range p.AttachedInstances {
		rg := types.StringNull()
		if i.ResourceGroup != "" {
			rg = types.StringValue(i.ResourceGroup)
		}
		state.AttachedInstances = append(state.AttachedInstances, attachedInstanceModel{
			CloudProvider: types.StringValue(i.CloudProvider), CloudProviderAccountID: types.StringValue(i.CloudProviderAccountID),
			ResourceGroup: rg, InstanceID: types.StringValue(i.InstanceID),
		})
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// dataSourceClient extracts the API client from the provider data.
func dataSourceClient(req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) *client.Client {
	if req.ProviderData == nil {
		return nil
	}
	clients, ok := req.ProviderData.(*LucidityClients)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Data Source Configure Type",
			fmt.Sprintf("Expected *provider.LucidityClients, got: %T. Report this issue to the provider maintainers.", req.ProviderData),
		)
		return nil
	}
	return clients.Client
}
