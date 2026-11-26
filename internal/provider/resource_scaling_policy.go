package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

var (
	_ resource.Resource                   = &scalingPolicyResource{}
	_ resource.ResourceWithConfigure      = &scalingPolicyResource{}
	_ resource.ResourceWithImportState    = &scalingPolicyResource{}
	_ resource.ResourceWithValidateConfig = &scalingPolicyResource{}
)

func newScalingPolicyResource() resource.Resource {
	return &scalingPolicyResource{}
}

type scalingPolicyResource struct {
	client *client.Client
}

type scalingPolicyResourceModel struct {
	ID                    types.String `tfsdk:"id"`
	Name                  types.String `tfsdk:"name"`
	Capacity              types.Object `tfsdk:"capacity"`
	Performance           types.Object `tfsdk:"performance"`
	AttachedInstanceCount types.Int64  `tfsdk:"attached_instance_count"`
	TenantID              types.String `tfsdk:"tenant_id"`
}

// policyCapacityModel and policyPerformanceModel mirror policy.capacity and
// policy.performance (and the dashboard's Capacity and Performance
// sections). Units are in the names, as in the API.
type policyCapacityModel struct {
	DesiredUtilizationPercent types.Int64 `tfsdk:"desired_utilization_percent"`
	MaxDiskPoolSizeGiB        types.Int64 `tfsdk:"max_disk_pool_size_gib"`
	MinBufferSizeGiB          types.Int64 `tfsdk:"min_buffer_size_gib"`
	MaxBufferSizeGiB          types.Int64 `tfsdk:"max_buffer_size_gib"`
}

type policyPerformanceModel struct {
	MinDiskSizeGiB            types.Int64 `tfsdk:"min_disk_size_gib"`
	MaxDiskSizeGiB            types.Int64 `tfsdk:"max_disk_size_gib"`
	ProvisionedIops           types.Int64 `tfsdk:"provisioned_iops"`
	ProvisionedThroughputMbps types.Int64 `tfsdk:"provisioned_throughput_mbps"`
}

var policyCapacityAttrTypes = map[string]attr.Type{
	"desired_utilization_percent": types.Int64Type,
	"max_disk_pool_size_gib":      types.Int64Type,
	"min_buffer_size_gib":         types.Int64Type,
	"max_buffer_size_gib":         types.Int64Type,
}

var policyPerformanceAttrTypes = map[string]attr.Type{
	"min_disk_size_gib":           types.Int64Type,
	"max_disk_size_gib":           types.Int64Type,
	"provisioned_iops":            types.Int64Type,
	"provisioned_throughput_mbps": types.Int64Type,
}

// Descriptions shared with the data sources.
const (
	descDesiredUtilization = "Target disk utilization, 1 to 100 percent. Actual usage may vary by about 5%."
	descMaxDiskPool        = "Maximum DiskPool size, in GiB. Must be greater than min_buffer_size_gib and at least max_buffer_size_gib. Unset: no cap."
	descMinBuffer          = "Minimum free space (buffer) to keep, in GiB. At most max_buffer_size_gib; Lucidity's minimum is 20 by default (an account-level limit)."
	descMaxBuffer          = "Maximum free space (buffer) to keep, in GiB. Lucidity's minimum is 250 by default (an account-level limit). Unset: Lucidity's default (250), also after removing it from the configuration."
	descMinDiskSize        = "Smallest disk (SKU) size Lucidity uses, in GiB. At most max_disk_size_gib."
	descMaxDiskSize        = "Largest disk (SKU) size Lucidity uses, in GiB. Lucidity's maximum is 65536 by default (an account-level limit)."
	descProvisionedIops    = "Provisioned IOPS for the disks Lucidity creates."
	descProvisionedTput    = "Provisioned throughput for the disks Lucidity creates, in MB/s."
)

func (r *scalingPolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_scaling_policy"
}

func (r *scalingPolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	clients, ok := req.ProviderData.(*LucidityClients)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *provider.LucidityClients, got: %T. Report this issue to the provider maintainers.", req.ProviderData),
		)
		return
	}
	r.client = clients.Client
}

func (r *scalingPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	positive := []validator.Int64{int64validator.AtLeast(1)}
	optional := func(desc string) schema.Int64Attribute {
		return schema.Int64Attribute{Optional: true, Description: desc, Validators: positive}
	}
	resp.Schema = schema.Schema{
		Description: "A Lucidity autoscaler scaling policy: the capacity (buffer) and performance (disk size, IOPS, throughput) settings Lucidity applies to the disks of the instances it's attached to. " +
			"Attach it to instances with lucidity_scaling_policy_attachment. Only name and capacity.desired_utilization_percent are required; everything is updatable in place. " +
			"Lower limits (e.g. the 20 GiB minimum buffer) are account-level settings in Lucidity, so the provider doesn't check them; Lucidity rejects values outside them with a clear message.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "Lucidity's numeric ID for the policy. Also the import ID.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "Policy name. Must be unique within the Lucidity account.",
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"capacity": schema.SingleNestedAttribute{
				Required:    true,
				Description: "Buffer and size settings (the dashboard's Capacity section).",
				Attributes: map[string]schema.Attribute{
					"desired_utilization_percent": schema.Int64Attribute{
						Required:    true,
						Description: descDesiredUtilization,
						Validators:  []validator.Int64{int64validator.Between(1, 100)},
					},
					"max_disk_pool_size_gib": optional(descMaxDiskPool),
					"min_buffer_size_gib":    optional(descMinBuffer),
					// Optional + Computed: Lucidity fills in 250 when it's
					// unset. No UseStateForUnknown, because a PUT without it
					// resets it to 250, so "unset" must plan as unknown.
					"max_buffer_size_gib": schema.Int64Attribute{
						Optional:    true,
						Computed:    true,
						Description: descMaxBuffer,
						Validators:  positive,
					},
				},
			},
			"performance": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "Disk size and provisioned performance (the dashboard's Performance section). Unset: none of these limits.",
				Attributes: map[string]schema.Attribute{
					"min_disk_size_gib":           optional(descMinDiskSize),
					"max_disk_size_gib":           optional(descMaxDiskSize),
					"provisioned_iops":            optional(descProvisionedIops),
					"provisioned_throughput_mbps": optional(descProvisionedTput),
				},
			},
			"attached_instance_count": schema.Int64Attribute{
				Computed:    true,
				Description: "How many running instances the policy is attached to (stopped instances aren't counted). The lucidity_scaling_policy data source lists them.",
			},
			"tenant_id": tenantIDResourceAttribute(),
		},
	}
}

// ValidateConfig checks the relations between settings at plan time,
// instead of leaving them to the API. Only the documented relations: the
// lower limits are account-level and checked by Lucidity.
func (r *scalingPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg scalingPolicyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if c, ok, d := capacityOf(ctx, cfg.Capacity); ok {
		resp.Diagnostics.Append(d...)
		capPath := path.Root("capacity")
		checkMinNotAboveMax(&resp.Diagnostics, capPath, "min_buffer_size_gib", c.MinBufferSizeGiB, "max_buffer_size_gib", c.MaxBufferSizeGiB)
		if isSet(c.MaxDiskPoolSizeGiB) && isSet(c.MinBufferSizeGiB) && c.MaxDiskPoolSizeGiB.ValueInt64() <= c.MinBufferSizeGiB.ValueInt64() {
			resp.Diagnostics.AddAttributeError(capPath.AtName("max_disk_pool_size_gib"), "max_disk_pool_size_gib must be greater than min_buffer_size_gib",
				fmt.Sprintf("max_disk_pool_size_gib (%d) must be greater than min_buffer_size_gib (%d).", c.MaxDiskPoolSizeGiB.ValueInt64(), c.MinBufferSizeGiB.ValueInt64()))
		}
		if isSet(c.MaxDiskPoolSizeGiB) && isSet(c.MaxBufferSizeGiB) && c.MaxDiskPoolSizeGiB.ValueInt64() < c.MaxBufferSizeGiB.ValueInt64() {
			resp.Diagnostics.AddAttributeError(capPath.AtName("max_disk_pool_size_gib"), "max_disk_pool_size_gib is less than max_buffer_size_gib",
				fmt.Sprintf("max_disk_pool_size_gib (%d) must be at least max_buffer_size_gib (%d).", c.MaxDiskPoolSizeGiB.ValueInt64(), c.MaxBufferSizeGiB.ValueInt64()))
		}
	}
	if p, ok, d := performanceOf(ctx, cfg.Performance); ok {
		resp.Diagnostics.Append(d...)
		perfPath := path.Root("performance")
		checkMinNotAboveMax(&resp.Diagnostics, perfPath, "min_disk_size_gib", p.MinDiskSizeGiB, "max_disk_size_gib", p.MaxDiskSizeGiB)
		// An empty performance block would read back as unset and show as a
		// change on every plan.
		if p.MinDiskSizeGiB.IsNull() && p.MaxDiskSizeGiB.IsNull() && p.ProvisionedIops.IsNull() && p.ProvisionedThroughputMbps.IsNull() {
			resp.Diagnostics.AddAttributeError(perfPath, "Empty performance block",
				"Set at least one performance setting, or remove performance.")
		}
	}
}

func isSet(v types.Int64) bool { return !v.IsNull() && !v.IsUnknown() }

// checkMinNotAboveMax skips values not known yet (e.g. from a variable
// computed at apply time); Terraform validates again once they are.
func checkMinNotAboveMax(diags *diag.Diagnostics, parent path.Path, minName string, minVal types.Int64, maxName string, maxVal types.Int64) {
	if !isSet(minVal) || !isSet(maxVal) {
		return
	}
	if minVal.ValueInt64() > maxVal.ValueInt64() {
		diags.AddAttributeError(parent.AtName(minName), fmt.Sprintf("%s is greater than %s", minName, maxName),
			fmt.Sprintf("%s (%d) must not be greater than %s (%d).", minName, minVal.ValueInt64(), maxName, maxVal.ValueInt64()))
	}
}

// capacityOf and performanceOf read the nested objects; ok is false when the
// object is null or not known yet.
func capacityOf(ctx context.Context, o types.Object) (policyCapacityModel, bool, diag.Diagnostics) {
	var c policyCapacityModel
	if o.IsNull() || o.IsUnknown() {
		return c, false, nil
	}
	d := o.As(ctx, &c, basetypes.ObjectAsOptions{})
	return c, !d.HasError(), d
}

func performanceOf(ctx context.Context, o types.Object) (policyPerformanceModel, bool, diag.Diagnostics) {
	var p policyPerformanceModel
	if o.IsNull() || o.IsUnknown() {
		return p, false, nil
	}
	d := o.As(ctx, &p, basetypes.ObjectAsOptions{})
	return p, !d.HasError(), d
}

func int64Ptr(v types.Int64) *int64 {
	if !isSet(v) {
		return nil
	}
	n := v.ValueInt64()
	return &n
}

func int64Val(p *int64) types.Int64 {
	if p == nil {
		return types.Int64Null()
	}
	return types.Int64Value(*p)
}

// settingsFromModel builds the full request body: PUT clears anything left
// out, so every set value is sent. An unknown max_buffer_size_gib (unset in
// config) is left out, so Lucidity applies its default.
func settingsFromModel(ctx context.Context, m scalingPolicyResourceModel) (client.ScalingPolicySettings, diag.Diagnostics) {
	var diags diag.Diagnostics
	s := client.ScalingPolicySettings{Name: m.Name.ValueString()}
	c, _, d := capacityOf(ctx, m.Capacity)
	diags.Append(d...)
	s.Policy.Capacity = client.ScalingPolicyCapacity{
		DesiredUtilisationPercentage: c.DesiredUtilizationPercent.ValueInt64(),
		MaxDiskPoolSizeGiB:           int64Ptr(c.MaxDiskPoolSizeGiB),
		MinBufferSizeGiB:             int64Ptr(c.MinBufferSizeGiB),
		MaxBufferSizeGiB:             int64Ptr(c.MaxBufferSizeGiB),
	}
	if p, ok, d := performanceOf(ctx, m.Performance); ok {
		diags.Append(d...)
		perf := &client.ScalingPolicyPerformance{
			MinDiskSizeGiB:        int64Ptr(p.MinDiskSizeGiB),
			MaxDiskSizeGiB:        int64Ptr(p.MaxDiskSizeGiB),
			ProvisionedIops:       int64Ptr(p.ProvisionedIops),
			ProvisionedThroughput: int64Ptr(p.ProvisionedThroughputMbps),
		}
		if !perf.IsEmpty() {
			s.Policy.Performance = perf
		}
	}
	return s, diags
}

func capacityObject(c client.ScalingPolicyCapacity) (types.Object, diag.Diagnostics) {
	return types.ObjectValue(policyCapacityAttrTypes, map[string]attr.Value{
		"desired_utilization_percent": types.Int64Value(c.DesiredUtilisationPercentage),
		"max_disk_pool_size_gib":      int64Val(c.MaxDiskPoolSizeGiB),
		"min_buffer_size_gib":         int64Val(c.MinBufferSizeGiB),
		"max_buffer_size_gib":         int64Val(c.MaxBufferSizeGiB),
	})
}

// performanceObject returns null for no performance settings when
// nullIfEmpty (the resource, matching an unset block); the data sources
// always return an object.
func performanceObject(p *client.ScalingPolicyPerformance, nullIfEmpty bool) (types.Object, diag.Diagnostics) {
	if p.IsEmpty() {
		if nullIfEmpty {
			return types.ObjectNull(policyPerformanceAttrTypes), nil
		}
		p = &client.ScalingPolicyPerformance{}
	}
	return types.ObjectValue(policyPerformanceAttrTypes, map[string]attr.Value{
		"min_disk_size_gib":           int64Val(p.MinDiskSizeGiB),
		"max_disk_size_gib":           int64Val(p.MaxDiskSizeGiB),
		"provisioned_iops":            int64Val(p.ProvisionedIops),
		"provisioned_throughput_mbps": int64Val(p.ProvisionedThroughput),
	})
}

// applyScalingPolicy copies the API's view into the model. The API returns
// every setting (unset ones as null), so Read detects drift on all of them.
func applyScalingPolicy(m *scalingPolicyResourceModel, p *client.ScalingPolicy) diag.Diagnostics {
	var diags diag.Diagnostics
	m.ID = types.StringValue(strconv.FormatInt(p.ID, 10))
	m.Name = types.StringValue(p.Name)
	var d diag.Diagnostics
	m.Capacity, d = capacityObject(p.Policy.Capacity)
	diags.Append(d...)
	m.Performance, d = performanceObject(p.Policy.Performance, true)
	diags.Append(d...)
	m.AttachedInstanceCount = types.Int64Value(p.AttachedInstanceCount)
	return diags
}

// errDefaultPolicy explains why policy 0 can't be managed.
var errDefaultPolicy = errors.New("scaling policy 0 is the account's Default policy: Lucidity manages it and it can't be changed, deleted or attached. " +
	"Read it with the lucidity_scaling_policy data source; an instance with no attachment is on the Default policy")

// parsePolicyID parses a custom policy's ID (not 0, the Default policy).
func parsePolicyID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id < 0 {
		return 0, fmt.Errorf("expected a numeric scaling policy ID, got %q", s)
	}
	if id == client.DefaultScalingPolicyID {
		return 0, errDefaultPolicy
	}
	return id, nil
}

func (r *scalingPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := parsePolicyID(req.ID); err != nil {
		resp.Diagnostics.AddError("Unexpected import ID format", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

func (r *scalingPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan scalingPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx = withTenant(ctx, plan.TenantID)
	settings, diags := settingsFromModel(ctx, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := r.client.CreateScalingPolicy(ctx, settings)
	if err != nil {
		if !client.IsOutcomeUnknown(ctx, err) {
			r.handleCreateError(ctx, &resp.Diagnostics, err, settings.Name)
			return
		}
		// A 5xx or lost response may still have created it. Names are unique
		// per account, so look it up by name rather than re-POSTing.
		policies, listErr := r.client.ListScalingPolicies(ctx)
		if listErr != nil {
			resp.Diagnostics.AddError("Unable to create Lucidity scaling policy", fmt.Sprintf("%s; checking whether it was created anyway also failed: %s", err, listErr))
			return
		}
		found, ok := client.FindScalingPolicyByName(policies, settings.Name)
		if !ok {
			resp.Diagnostics.AddError("Unable to create Lucidity scaling policy", fmt.Sprintf("%s. No policy named %q exists, so nothing was created; re-apply to try again.", err, settings.Name))
			return
		}
		resp.Diagnostics.AddWarning("Lucidity scaling policy created despite an error",
			fmt.Sprintf("Creating %q returned %s, but the policy exists (id %d); it has been adopted into state.", settings.Name, err, found.ID))
		created = &found
	}

	// Read the stored policy back, so state holds exactly what Lucidity
	// applied (e.g. its default max_buffer_size_gib).
	stored, err := r.client.GetScalingPolicy(ctx, created.ID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read Lucidity scaling policy after create", fmt.Sprintf("Policy %d was created, but reading it back failed: %s. Run terraform import lucidity_scaling_policy.<name> %d.", created.ID, err, created.ID))
		return
	}
	resp.Diagnostics.Append(applyScalingPolicy(&plan, stored)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *scalingPolicyResource) handleCreateError(ctx context.Context, diags *diag.Diagnostics, err error, name string) {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusConflict {
		detail := fmt.Sprintf("A scaling policy named %q already exists in this Lucidity account (%s). Names must be unique: choose another name, or manage the existing policy with `terraform import`.", name, apiErr.Error())
		if policies, listErr := r.client.ListScalingPolicies(ctx); listErr == nil {
			if existing, ok := client.FindScalingPolicyByName(policies, name); ok {
				detail = fmt.Sprintf("A scaling policy named %q already exists in this Lucidity account (id %d). Choose another name, or manage it here with `terraform import lucidity_scaling_policy.<name> %d`.", name, existing.ID, existing.ID)
			}
		}
		diags.AddError("Scaling policy name already in use", detail)
		return
	}
	diags.AddError("Unable to create Lucidity scaling policy", err.Error())
}

func (r *scalingPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state scalingPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx = withTenant(ctx, state.TenantID)
	id, err := parsePolicyID(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid scaling policy ID in state", err.Error())
		return
	}

	policy, err := r.client.GetScalingPolicy(ctx, id)
	if err != nil {
		if isNotFound(err) {
			resp.Diagnostics.AddWarning("Lucidity scaling policy no longer found",
				fmt.Sprintf("Scaling policy %d no longer exists in this Lucidity account. Removing it from Terraform state; the next apply creates it again if it's still in your configuration.", id))
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read Lucidity scaling policy", err.Error())
		return
	}
	resp.Diagnostics.Append(applyScalingPolicy(&state, policy)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *scalingPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state scalingPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx = withTenant(ctx, plan.TenantID)
	id, err := parsePolicyID(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid scaling policy ID in state", err.Error())
		return
	}

	// PUT replaces the whole policy: send every set value.
	settings, diags := settingsFromModel(ctx, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	updated, err := r.client.UpdateScalingPolicy(ctx, id, settings)
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusConflict {
			resp.Diagnostics.AddError("Scaling policy name already in use", fmt.Sprintf("Another scaling policy in this Lucidity account is already named %q (%s).", plan.Name.ValueString(), apiErr.Error()))
			return
		}
		resp.Diagnostics.AddError("Unable to update Lucidity scaling policy", err.Error())
		return
	}
	resp.Diagnostics.Append(applyScalingPolicy(&plan, updated)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *scalingPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state scalingPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx = withTenant(ctx, state.TenantID)
	id, err := parsePolicyID(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid scaling policy ID in state", err.Error())
		return
	}
	if err := r.client.DeleteScalingPolicy(ctx, id); err != nil && !isNotFound(err) {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusConflict {
			resp.Diagnostics.AddError("Scaling policy is in use by a temporary buffer",
				fmt.Sprintf("%s. A live temporary buffer restores this policy when it's revoked, or the policy belongs to a temporary buffer that isn't ACTIVE yet. Revoke or wait for the temporary buffer, then destroy again.", apiErr.Error()))
			return
		}
		resp.Diagnostics.AddError("Unable to delete Lucidity scaling policy", err.Error())
	}
}

func isNotFound(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusNotFound
}
