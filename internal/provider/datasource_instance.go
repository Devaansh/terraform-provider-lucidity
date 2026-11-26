package provider

import (
	"context"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

var (
	_ datasource.DataSource              = &instanceDataSource{}
	_ datasource.DataSourceWithConfigure = &instanceDataSource{}
)

func newInstanceDataSource() datasource.DataSource {
	return &instanceDataSource{}
}

type instanceDataSource struct {
	client *client.Client
}

type instanceMountPointModel struct {
	MountPoint         types.String `tfsdk:"mount_point"`
	Status             types.String `tfsdk:"status"`
	Onboarded          types.Bool   `tfsdk:"onboarded"`
	RebootBasedOnboard types.Bool   `tfsdk:"reboot_based_onboard"`
}

type instanceDataSourceModel struct {
	CloudProvider          types.String              `tfsdk:"cloud_provider"`
	CloudProviderAccountID types.String              `tfsdk:"cloud_provider_account_id"`
	ResourceGroup          types.String              `tfsdk:"resource_group"`
	InstanceID             types.String              `tfsdk:"instance_id"`
	TenantID               types.String              `tfsdk:"tenant_id"`
	Known                  types.Bool                `tfsdk:"known"`
	InstanceState          types.String              `tfsdk:"instance_state"`
	AgentVersion           types.String              `tfsdk:"agent_version"`
	AgentHealth            types.String              `tfsdk:"agent_health"`
	LastAgentUpTime        types.String              `tfsdk:"last_agent_up_time"`
	ScalingPolicyID        types.String              `tfsdk:"scaling_policy_id"`
	MountPoints            []instanceMountPointModel `tfsdk:"mount_points"`
}

func (d *instanceDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_instance"
}

func (d *instanceDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = dataSourceClient(req, resp)
}

func (d *instanceDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	str := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, Description: desc}
	}
	resp.Schema = schema.Schema{
		Description: "One VM as Lucidity sees it: agent health, and each mount point with its onboarding status. Use it to find the mount points to put in lucidity_instance_onboarding, and to check the agent is up first.",
		Attributes: map[string]schema.Attribute{
			"cloud_provider": schema.StringAttribute{
				Required:    true,
				Description: "AWS, AZURE, or GCP.",
				Validators:  []validator.String{stringvalidator.OneOf("AWS", "AZURE", "GCP")},
			},
			"cloud_provider_account_id": schema.StringAttribute{Required: true, Description: "AWS account ID, Azure subscription ID, or GCP project ID."},
			"resource_group":            schema.StringAttribute{Optional: true, Description: "AZURE only, and required there: the VM's resource group."},
			"instance_id":               schema.StringAttribute{Required: true, Description: "The instance ID (the VM name in Azure and GCP)."},
			"tenant_id":                 tenantIDDataSourceAttribute(),
			"known":                     schema.BoolAttribute{Computed: true, Description: "Whether Lucidity has any record of the instance (agent or partitions)."},
			"instance_state":            str("The instance's state, e.g. running."),
			"agent_version":             str("Lucidity agent version, null without an agent."),
			"agent_health":              str("Agent health, e.g. UP."),
			"last_agent_up_time":        str("When the agent was last seen up (RFC 3339)."),
			"scaling_policy_id":         str("ID of the scaling policy on the onboarded partitions, null when none is reported."),
			"mount_points": schema.ListNestedAttribute{
				Computed:    true,
				Description: "Every mount point Lucidity reports for the instance, sorted.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"mount_point":          str("As the instance reports it, e.g. D or /data."),
					"status":               str("Lucidity's status for it, e.g. ON_BOARDED, or Ready to Onboard."),
					"onboarded":            schema.BoolAttribute{Computed: true, Description: "Whether the mount point is onboarded (managed by Lucidity)."},
					"reboot_based_onboard": schema.BoolAttribute{Computed: true, Description: "Whether onboarding this mount point involves a reboot."},
				}},
			},
		},
	}
}

func optString(p *string) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(*p)
}

func (d *instanceDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg instanceDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	inst := client.PolicyInstanceIdentifier{
		CloudProvider: cfg.CloudProvider.ValueString(), CloudProviderAccountID: cfg.CloudProviderAccountID.ValueString(),
		ResourceGroup: cfg.ResourceGroup.ValueString(), InstanceID: cfg.InstanceID.ValueString(),
	}
	details, err := d.client.GetInstances(withTenant(ctx, cfg.TenantID), []client.PolicyInstanceIdentifier{inst})
	if err != nil {
		resp.Diagnostics.AddError("Unable to read Lucidity instance", err.Error())
		return
	}
	det := details[0]
	cfg.AgentVersion, cfg.AgentHealth, cfg.LastAgentUpTime = optString(det.AgentVersion), optString(det.AgentHealth), optString(det.LastAgentUpTime)
	cfg.InstanceState = optString(det.ManagedPartition.InstanceState)
	if cfg.InstanceState.IsNull() {
		cfg.InstanceState = optString(det.UnmanagedPartition.InstanceState)
	}
	cfg.ScalingPolicyID = types.StringNull()
	if p := det.ManagedPartition.ScalingPolicy; p != nil {
		cfg.ScalingPolicyID = types.StringValue(types.Int64Value(p.ScalingPolicyID).String())
	}
	cfg.MountPoints = []instanceMountPointModel{}
	add := func(entries []client.PartitionEntry, onboarded bool) {
		for _, e := range entries {
			cfg.MountPoints = append(cfg.MountPoints, instanceMountPointModel{
				MountPoint: types.StringValue(e.MountPoint), Status: types.StringValue(e.Status),
				Onboarded: types.BoolValue(onboarded && e.Status == client.PartitionOnboarded), RebootBasedOnboard: types.BoolValue(e.CustomRebootBasedOnboard),
			})
		}
	}
	add(det.ManagedPartition.PartitionEntries, true)
	add(det.UnmanagedPartition.PartitionEntries, false)
	sort.Slice(cfg.MountPoints, func(i, j int) bool {
		return cfg.MountPoints[i].MountPoint.ValueString() < cfg.MountPoints[j].MountPoint.ValueString()
	})
	cfg.Known = types.BoolValue(det.AgentVersion != nil || len(cfg.MountPoints) > 0)
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
