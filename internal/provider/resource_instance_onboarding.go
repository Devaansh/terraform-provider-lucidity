package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// Onboarding a VM is asynchronous and one-way: POST schedules a job that
// starts about six minutes later and can run for minutes to days, and there
// is no API to offboard or cancel. So, deliberately (decided with
// Swapnesh, 2026-11-26; see the caveats page shared with delivery and
// engineering):
//
//   - apply returns once the job is scheduled; wait_for_completion opts into
//     waiting, within timeouts.create. A timed-out or failed wait is a
//     warning, never an error: an error after Create makes Terraform taint
//     the resource and re-submit on the next apply.
//   - a failure, or a mount point offboarded outside Terraform, is reported
//     on refresh and never re-submitted automatically; re-onboarding is
//     `terraform apply -replace`.
//   - destroy only removes the resource from state.
//   - mount points can be added (a new job for the new ones) but not
//     removed (no offboarding).

var (
	_ resource.Resource                   = &instanceOnboardingResource{}
	_ resource.ResourceWithConfigure      = &instanceOnboardingResource{}
	_ resource.ResourceWithImportState    = &instanceOnboardingResource{}
	_ resource.ResourceWithValidateConfig = &instanceOnboardingResource{}
	_ resource.ResourceWithModifyPlan     = &instanceOnboardingResource{}
)

// onboardingPollInterval is how often waits poll. A variable so tests can
// shorten it.
var onboardingPollInterval = 30 * time.Second

const defaultOnboardingTimeout = 2 * time.Hour

// mountPointNotReported is mount_point_status for a mount point the
// Instances API doesn't list for the instance.
const mountPointNotReported = "NOT_REPORTED"

func newInstanceOnboardingResource() resource.Resource {
	return &instanceOnboardingResource{}
}

type instanceOnboardingResource struct {
	client *client.Client
}

type instanceOnboardingModel struct {
	ID                 types.String         `tfsdk:"id"`
	InstanceIdentifier *policyInstanceModel `tfsdk:"instance_identifier"`
	MountPoints        types.Set            `tfsdk:"mount_points"`
	TenantID           types.String         `tfsdk:"tenant_id"`
	WaitForReady       types.Bool           `tfsdk:"wait_for_ready"`
	WaitForCompletion  types.Bool           `tfsdk:"wait_for_completion"`
	OnboardingID       types.String         `tfsdk:"onboarding_id"`
	Status             types.String         `tfsdk:"status"`
	FailureMessage     types.String         `tfsdk:"failure_message"`
	MountPointStatus   types.Map            `tfsdk:"mount_point_status"`
	IdempotencyKey     types.String         `tfsdk:"idempotency_key"`
	Timeouts           timeouts.Value       `tfsdk:"timeouts"`
}

func (r *instanceOnboardingResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_instance_onboarding"
}

func (r *instanceOnboardingResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *instanceOnboardingResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Onboards mount points of one VM onto Lucidity's autoscaler. Onboarding is a scheduled job: it starts about six minutes after apply and can take minutes to days, " +
			"so apply returns once it's scheduled (set wait_for_completion to wait). Progress and failures show on later plans. " +
			"There is no API to offboard or cancel: destroy only removes this resource from Terraform state, and mount points can be added but not removed. " +
			"Onboarding may change the VM's disks (and some onboardings reboot it); see the provider docs for the lifecycle settings your own disk resources need.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "\"<cloud_provider>/<cloud_provider_account_id>/<instance_id>\" (Azure: \"AZURE/<subscription_id>/<resource_group>/<vm_name>\"). Also the import ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"instance_identifier": instanceIdentifierAttribute("The VM to onboard. Its cloud account must be onboarded to Lucidity (lucidity_tenant) and its Lucidity agent running."),
			"mount_points": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				Description: "Mount points to onboard, exactly as the instance reports them (e.g. \"D\" on Windows, \"/data\" on Linux; the lucidity_instance data source lists them). " +
					"Either data partitions or the root partition (\"C\" or \"/\", which needs root onboarding enabled for the tenant), never both. Partitions sharing a spanned disk must all be listed. " +
					"Adding a mount point schedules a new onboarding for it; removing one isn't possible (there is no offboarding API).",
				Validators: []validator.Set{setvalidator.SizeAtLeast(1)},
			},
			"tenant_id": tenantIDResourceAttribute(),
			"wait_for_ready": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Before submitting, wait (within timeouts.create) until Lucidity's agent reports every mount point. " +
					"Use it for a VM created in the same apply, whose agent is still starting. Defaults to false.",
			},
			"wait_for_completion": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Wait (within timeouts.create, default 2h) until the onboarding finishes. Defaults to false: apply returns once it's scheduled. " +
					"A wait that times out or ends in failure is reported as a warning, not an error, so the next apply doesn't re-submit it.",
			},
			"onboarding_id": schema.StringAttribute{
				Computed:    true,
				Description: "ID of the latest onboarding job for this resource (also visible on the dashboard's jobs page). Null when every mount point was already onboarded outside Terraform.",
			},
			"status": schema.StringAttribute{
				Computed:    true,
				Description: "Status of the latest onboarding: SCHEDULED, IN_PROGRESS, COMPLETED, FAILED, CANCELLED or UNKNOWN.",
			},
			"failure_message": schema.StringAttribute{
				Computed:    true,
				Description: "Why the latest onboarding failed, per mount point. Set only when status is FAILED.",
			},
			"mount_point_status": schema.MapAttribute{
				Computed:    true,
				ElementType: types.StringType,
				Description: "Each mount point's current status as Lucidity's agent reports it (e.g. ON_BOARDED once onboarded), or NOT_REPORTED if the agent doesn't list it.",
			},
			"idempotency_key": schema.StringAttribute{
				Computed:    true,
				Description: "The Idempotency-Key the latest onboarding was submitted with, so a retried request returns the same job instead of scheduling another.",
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{Create: true, Update: true}),
		},
	}
}

// isRootMountPoint reports whether mp is the root partition ("C" or "/").
func isRootMountPoint(mp string) bool {
	m := strings.TrimRight(strings.ToUpper(mp), `:\`)
	return mp == "/" || m == "C"
}

func (r *instanceOnboardingResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	validateInstanceIdentifier(ctx, req.Config, &resp.Diagnostics)

	var mps types.Set
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("mount_points"), &mps)...)
	if resp.Diagnostics.HasError() || mps.IsNull() || mps.IsUnknown() {
		return
	}
	var list []types.String
	resp.Diagnostics.Append(mps.ElementsAs(ctx, &list, false)...)
	for _, v := range list {
		if !v.IsUnknown() && !v.IsNull() && strings.TrimSpace(v.ValueString()) == "" {
			resp.Diagnostics.AddAttributeError(path.Root("mount_points"), "Blank mount point", "mount_points can't contain an empty string.")
		}
	}
}

// mixedRootAndData reports whether one submission would mix the root
// partition with data partitions, which the API rejects.
func mixedRootAndData(mps []string) bool {
	var root, data bool
	for _, mp := range mps {
		if isRootMountPoint(mp) {
			root = true
		} else {
			data = true
		}
	}
	return root && data
}

const mixedRootAndDataDetail = "Lucidity onboards either data partitions or the root partition (\"C\" or \"/\") in one onboarding, never both. " +
	"List the data partitions first; once they're onboarded, add the root partition to mount_points in a later apply (root onboarding must be enabled for the tenant)."

// ModifyPlan blocks removing mount points (no offboarding API) and
// submissions that mix root and data partitions, and keeps
// the job attributes as they are when no new job will be submitted, so a
// change to wait_for_completion or the timeouts doesn't show them as
// "known after apply".
func (r *instanceOnboardingResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	if req.State.Raw.IsNull() {
		var plan instanceOnboardingModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if mps, d := stringSet(ctx, plan.MountPoints); !d.HasError() && !plan.MountPoints.IsUnknown() && mixedRootAndData(sortedKeys(mps)) {
			resp.Diagnostics.AddAttributeError(path.Root("mount_points"), "Root and data partitions mixed", mixedRootAndDataDetail)
		}
		return
	}
	var state, plan instanceOnboardingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.MountPoints.IsUnknown() || plan.InstanceIdentifier == nil {
		return
	}
	if state.InstanceIdentifier == nil || instanceKey(state.InstanceIdentifier) != instanceKey(plan.InstanceIdentifier) {
		return // replacement
	}
	before, d := stringSet(ctx, state.MountPoints)
	resp.Diagnostics.Append(d...)
	after, d := stringSet(ctx, plan.MountPoints)
	resp.Diagnostics.Append(d...)
	var removed []string
	for mp := range before {
		if !after[mp] {
			removed = append(removed, mp)
		}
	}
	if len(removed) > 0 {
		sort.Strings(removed)
		resp.Diagnostics.AddAttributeError(path.Root("mount_points"), "Mount points can't be removed",
			fmt.Sprintf("Removing %s would need offboarding, which Lucidity's API doesn't offer. Put them back in mount_points. "+
				"To stop managing this instance in Terraform without offboarding it, remove the whole resource (destroy only removes it from state).", strings.Join(quoteAll(removed), ", ")))
		return
	}
	var added []string
	for mp := range after {
		if !before[mp] {
			added = append(added, mp)
		}
	}
	if mixedRootAndData(added) {
		resp.Diagnostics.AddAttributeError(path.Root("mount_points"), "Root and data partitions mixed", mixedRootAndDataDetail)
		return
	}
	if len(added) == 0 {
		plan.OnboardingID = state.OnboardingID
		plan.Status = state.Status
		plan.FailureMessage = state.FailureMessage
		plan.MountPointStatus = state.MountPointStatus
		plan.IdempotencyKey = state.IdempotencyKey
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
	}
}

func stringSet(ctx context.Context, s types.Set) (map[string]bool, diag.Diagnostics) {
	out := map[string]bool{}
	if s.IsNull() || s.IsUnknown() {
		return out, nil
	}
	var list []string
	diags := s.ElementsAs(ctx, &list, false)
	for _, v := range list {
		out[v] = true
	}
	return out, diags
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func quoteAll(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = fmt.Sprintf("%q", v)
	}
	return out
}

func newIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "terraform-" + hex.EncodeToString(b)
}

// partitionStatuses returns each mount point Lucidity reports for the
// instance: managed (onboarded) and unmanaged entries, with their status.
func partitionStatuses(d *client.InstanceDetails) (managed, unmanaged map[string]string) {
	managed, unmanaged = map[string]string{}, map[string]string{}
	for _, p := range d.ManagedPartition.PartitionEntries {
		managed[p.MountPoint] = p.Status
	}
	for _, p := range d.UnmanagedPartition.PartitionEntries {
		unmanaged[p.MountPoint] = p.Status
	}
	return managed, unmanaged
}

func (r *instanceOnboardingResource) instanceDetails(ctx context.Context, inst client.PolicyInstanceIdentifier) (*client.InstanceDetails, error) {
	details, err := r.client.GetInstances(ctx, []client.PolicyInstanceIdentifier{inst})
	if err != nil {
		return nil, err
	}
	return &details[0], nil
}

// submit onboards the mount points that aren't onboarded yet, after an
// optional wait for the agent to report them. It fills the job attributes
// of m; with nothing left to onboard it adopts the instance as it is.
func (r *instanceOnboardingResource) submit(ctx context.Context, m *instanceOnboardingModel, mountPoints []string, wait time.Duration, diags *diag.Diagnostics) {
	inst := instanceFromModel(m.InstanceIdentifier)
	deadline := time.Now().Add(wait)

	var details *client.InstanceDetails
	for {
		d, err := r.instanceDetails(ctx, inst)
		if err != nil {
			onboardingError(diags, "Unable to read the instance before onboarding", err)
			return
		}
		details = d
		if !m.WaitForReady.ValueBool() {
			break
		}
		managed, unmanaged := partitionStatuses(d)
		var missing []string
		for _, mp := range mountPoints {
			if _, ok := managed[mp]; ok {
				continue
			}
			if _, ok := unmanaged[mp]; !ok {
				missing = append(missing, mp)
			}
		}
		if len(missing) == 0 {
			break
		}
		if time.Now().Add(onboardingPollInterval).After(deadline) {
			diags.AddError("Instance not ready for onboarding",
				fmt.Sprintf("Lucidity's agent on %s still doesn't report %s after waiting. Check the agent is installed and running, and that the mount points are spelled as the instance reports them (the lucidity_instance data source lists them). Nothing was submitted.",
					inst.InstanceID, strings.Join(quoteAll(missing), ", ")))
			return
		}
		if !sleepCtx(ctx, onboardingPollInterval) {
			diags.AddError("Instance not ready for onboarding", "Interrupted while waiting for the agent to report the mount points. Nothing was submitted.")
			return
		}
	}

	managed, _ := partitionStatuses(details)
	var todo []string
	for _, mp := range mountPoints {
		if managed[mp] != client.PartitionOnboarded {
			todo = append(todo, mp)
		}
	}
	if len(todo) == 0 {
		diags.AddWarning("Mount points already onboarded",
			fmt.Sprintf("Every mount point in mount_points is already onboarded on %s (outside Terraform). Nothing was submitted; the instance is now managed here.", inst.InstanceID))
		if m.OnboardingID.IsUnknown() {
			m.OnboardingID = types.StringNull()
			m.IdempotencyKey = types.StringNull()
		}
		m.Status = types.StringValue(client.OnboardingCompleted)
		m.FailureMessage = types.StringNull()
		return
	}

	// Warn before submitting if Lucidity says onboarding reboots the VM.
	// (Whether that should need an explicit opt-in is an open question for
	// delivery.)
	reboot := map[string]bool{}
	for _, e := range details.UnmanagedPartition.PartitionEntries {
		reboot[e.MountPoint] = e.CustomRebootBasedOnboard
	}
	var rebooting []string
	for _, mp := range todo {
		if reboot[mp] {
			rebooting = append(rebooting, mp)
		}
	}
	if len(rebooting) > 0 {
		diags.AddWarning("Onboarding will reboot the instance",
			fmt.Sprintf("Lucidity reports that onboarding %s on %s involves a reboot. It starts about six minutes from now.", strings.Join(quoteAll(rebooting), ", "), inst.InstanceID))
	}

	key := newIdempotencyKey()
	job, err := r.client.CreateOnboarding(ctx, key, []client.OnboardingInstance{{PolicyInstanceIdentifier: inst, MountPoints: todo}})
	if err != nil {
		onboardingError(diags, "Unable to schedule onboarding", err)
		return
	}
	m.OnboardingID = types.StringValue(job.ID)
	m.IdempotencyKey = types.StringValue(key)
	applyJobStatus(m, job)

	if !m.WaitForCompletion.ValueBool() {
		return
	}
	for !client.IsOnboardingFinished(m.Status.ValueString()) {
		if time.Now().Add(onboardingPollInterval).After(deadline) {
			diags.AddWarning("Onboarding still running",
				fmt.Sprintf("Onboarding %s for %s is %s after waiting as long as timeouts allow. It keeps running in Lucidity; later plans show its progress.", job.ID, inst.InstanceID, m.Status.ValueString()))
			return
		}
		if !sleepCtx(ctx, onboardingPollInterval) {
			diags.AddWarning("Onboarding still running", fmt.Sprintf("Stopped waiting for onboarding %s. It keeps running in Lucidity; later plans show its progress.", job.ID))
			return
		}
		latest, err := r.client.GetOnboarding(ctx, job.ID)
		if err != nil {
			diags.AddWarning("Unable to check onboarding progress", fmt.Sprintf("Onboarding %s was scheduled, but reading its status failed: %s. Later plans show its progress.", job.ID, err))
			return
		}
		applyJobStatus(m, latest)
	}
	if m.Status.ValueString() == client.OnboardingFailed {
		diags.AddWarning("Onboarding failed", failureDetail(m, job.ID))
	}
}

func failureDetail(m *instanceOnboardingModel, jobID string) string {
	return fmt.Sprintf("Onboarding %s for %s failed: %s. Fix the cause, then re-submit with `terraform apply -replace=<this resource address>`; it isn't retried automatically.",
		jobID, m.InstanceIdentifier.InstanceID.ValueString(), m.FailureMessage.ValueString())
}

// applyJobStatus copies the job's status for this resource's instance.
func applyJobStatus(m *instanceOnboardingModel, job *client.Onboarding) {
	want := instanceFromModel(m.InstanceIdentifier)
	for _, i := range job.Instances {
		if i.InstanceID == want.InstanceID && i.CloudProvider == want.CloudProvider && i.CloudProviderAccountID == want.CloudProviderAccountID {
			m.Status = types.StringValue(i.Status)
			m.FailureMessage = types.StringNull()
			if i.FailureMessage != "" {
				m.FailureMessage = types.StringValue(i.FailureMessage)
			}
			return
		}
	}
	m.Status = types.StringValue(client.OnboardingUnknown)
}

// refreshMountPointStatus sets mount_point_status from the Instances API.
func (r *instanceOnboardingResource) refreshMountPointStatus(ctx context.Context, m *instanceOnboardingModel, details *client.InstanceDetails) diag.Diagnostics {
	mps, diags := stringSet(ctx, m.MountPoints)
	managed, unmanaged := partitionStatuses(details)
	out := map[string]string{}
	for mp := range mps {
		switch {
		case managed[mp] != "":
			out[mp] = managed[mp]
		case unmanaged[mp] != "":
			out[mp] = unmanaged[mp]
		default:
			out[mp] = mountPointNotReported
		}
	}
	v, d := types.MapValueFrom(ctx, types.StringType, out)
	diags.Append(d...)
	m.MountPointStatus = v
	return diags
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// onboardingError explains the errors with a known cause.
func onboardingError(diags *diag.Diagnostics, summary string, err error) {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.HTTPStatus {
		case http.StatusConflict:
			diags.AddError(summary, fmt.Sprintf("%s. A mount point is already onboarded or being onboarded (check the onboarding ID in the message on the dashboard's jobs page), or isn't eligible. Nothing was scheduled. "+
				"If it's already onboarded, import this resource instead; if another onboarding is running, wait for it to finish and apply again.", apiErr.Error()))
			return
		case http.StatusForbidden:
			diags.AddError(summary, fmt.Sprintf("%s. The instance's cloud account must be onboarded to this Lucidity account (lucidity_tenant), and the credentials need a role that can onboard. "+
				"With a service account, set tenant_id to the tenant that holds the instance.", apiErr.Error()))
			return
		case http.StatusBadRequest:
			diags.AddError(summary, fmt.Sprintf("%s. Common causes: the agent doesn't report the instance or mount point yet (set wait_for_ready = true for a new VM), a spanned disk with only some of its partitions listed, "+
				"more than one mount point on an instance that takes one at a time, or root onboarding not enabled for the tenant.", apiErr.Error()))
			return
		}
	}
	diags.AddError(summary, err.Error())
}

func (r *instanceOnboardingResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan instanceOnboardingModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	wait, d := plan.Timeouts.Create(ctx, defaultOnboardingTimeout)
	resp.Diagnostics.Append(d...)
	mps, d := stringSet(ctx, plan.MountPoints)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx = withTenant(ctx, plan.TenantID)
	plan.ID = types.StringValue(instanceKey(plan.InstanceIdentifier))

	r.submit(ctx, &plan, sortedKeys(mps), wait, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.finishState(ctx, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// finishState fills mount_point_status and any attribute still unknown.
// A failed read here only warns: the onboarding was already submitted.
func (r *instanceOnboardingResource) finishState(ctx context.Context, m *instanceOnboardingModel, diags *diag.Diagnostics) {
	if details, err := r.instanceDetails(ctx, instanceFromModel(m.InstanceIdentifier)); err == nil {
		diags.Append(r.refreshMountPointStatus(ctx, m, details)...)
	} else {
		diags.AddWarning("Unable to read mount point status", err.Error())
	}
	if m.MountPointStatus.IsUnknown() {
		m.MountPointStatus = types.MapNull(types.StringType)
	}
	for _, v := range []*types.String{&m.OnboardingID, &m.Status, &m.FailureMessage, &m.IdempotencyKey} {
		if v.IsUnknown() {
			*v = types.StringNull()
		}
	}
}

func (r *instanceOnboardingResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state instanceOnboardingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx = withTenant(ctx, state.TenantID)
	inst := instanceFromModel(state.InstanceIdentifier)

	// The job first, then the instance: a job that has just completed is
	// then checked against the instance's state after it, not before.
	if id := state.OnboardingID.ValueString(); id != "" {
		job, err := r.client.GetOnboarding(ctx, id)
		switch {
		case err == nil:
			applyJobStatus(&state, job)
		case isNotFound(err):
			// Jobs may not be kept forever; the instance itself is the
			// source of truth, so keep the last known status.
		default:
			resp.Diagnostics.AddError("Unable to read Lucidity onboarding", err.Error())
			return
		}
	}
	details, err := r.instanceDetails(ctx, inst)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the instance from Lucidity", err.Error())
		return
	}
	managed, unmanaged := partitionStatuses(details)

	// After import: take the onboarded mount points as the managed set.
	if state.MountPoints.IsNull() {
		var onboarded []string
		for mp, st := range managed {
			if st == client.PartitionOnboarded {
				onboarded = append(onboarded, mp)
			}
		}
		if len(onboarded) == 0 {
			resp.Diagnostics.AddWarning("No onboarded mount points", fmt.Sprintf("Lucidity reports no onboarded mount points on %s, so there is nothing to import.", inst.InstanceID))
			resp.State.RemoveResource(ctx)
			return
		}
		sort.Strings(onboarded)
		state.MountPoints, _ = types.SetValueFrom(ctx, types.StringType, onboarded)
		state.Status = types.StringValue(client.OnboardingCompleted)
	}
	if state.WaitForReady.IsNull() {
		state.WaitForReady = types.BoolValue(false)
	}
	if state.WaitForCompletion.IsNull() {
		state.WaitForCompletion = types.BoolValue(false)
	}

	resp.Diagnostics.Append(r.refreshMountPointStatus(ctx, &state, details)...)

	if details.AgentVersion == nil && len(managed) == 0 && len(unmanaged) == 0 {
		resp.Diagnostics.AddWarning("Instance unknown to Lucidity",
			fmt.Sprintf("Lucidity has no record of %s (terminated, or its agent was removed?). Its onboarding can't be checked. Remove this resource if the instance is gone.", inst.InstanceID))
	}
	switch state.Status.ValueString() {
	case client.OnboardingFailed:
		resp.Diagnostics.AddWarning("Onboarding failed", failureDetail(&state, state.OnboardingID.ValueString()))
	case client.OnboardingCompleted:
		// Positively not onboarded any more: listed as unmanaged again.
		mps, _ := stringSet(ctx, state.MountPoints)
		var offboarded []string
		for mp := range mps {
			if _, ok := unmanaged[mp]; ok && managed[mp] == "" {
				offboarded = append(offboarded, mp)
			}
		}
		if len(offboarded) > 0 {
			sort.Strings(offboarded)
			resp.Diagnostics.AddWarning("Mount points no longer onboarded",
				fmt.Sprintf("%s on %s %s no longer onboarded (offboarded outside Terraform?). They aren't re-onboarded automatically; to onboard them again, run `terraform apply -replace=<this resource address>`.",
					strings.Join(quoteAll(offboarded), ", "), inst.InstanceID, map[bool]string{true: "is", false: "are"}[len(offboarded) == 1]))
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *instanceOnboardingResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state instanceOnboardingModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	before, d := stringSet(ctx, state.MountPoints)
	resp.Diagnostics.Append(d...)
	after, d := stringSet(ctx, plan.MountPoints)
	resp.Diagnostics.Append(d...)
	wait, d := plan.Timeouts.Update(ctx, defaultOnboardingTimeout)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx = withTenant(ctx, plan.TenantID)

	var added []string
	for mp := range after {
		if !before[mp] {
			added = append(added, mp)
		}
	}
	if len(added) == 0 {
		// Only provider-side settings changed (waits, timeouts, tenant_id).
		plan.OnboardingID, plan.Status, plan.FailureMessage = state.OnboardingID, state.Status, state.FailureMessage
		plan.MountPointStatus, plan.IdempotencyKey = state.MountPointStatus, state.IdempotencyKey
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	sort.Strings(added)
	r.submit(ctx, &plan, added, wait, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.finishState(ctx, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete only removes the resource from state: Lucidity has no API to
// offboard or cancel, so the mount points stay onboarded (and a scheduled
// or running onboarding carries on).
func (r *instanceOnboardingResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state instanceOnboardingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	detail := fmt.Sprintf("Removed %s from Terraform state only. Lucidity has no API to offboard, so its mount points stay onboarded; offboarding is done through Lucidity support.", state.InstanceIdentifier.InstanceID.ValueString())
	if st := state.Status.ValueString(); st == client.OnboardingScheduled || st == client.OnboardingInProgress {
		detail += fmt.Sprintf(" Onboarding %s is %s and will carry on: it can't be cancelled through the API.", state.OnboardingID.ValueString(), st)
	}
	resp.Diagnostics.AddWarning("Instance not offboarded", detail)
}

// ImportState takes the instance ("<cloud>/<account>/<instance_id>"); the
// Read that follows takes its onboarded mount points as mount_points.
func (r *instanceOnboardingResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	inst, err := parseInstanceKey(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Unexpected import ID format", err.Error())
		return
	}
	m := instanceOnboardingModel{
		ID:                 types.StringValue(instanceKey(inst)),
		InstanceIdentifier: inst,
		MountPoints:        types.SetNull(types.StringType),
		TenantID:           types.StringNull(),
		WaitForReady:       types.BoolValue(false),
		WaitForCompletion:  types.BoolValue(false),
		OnboardingID:       types.StringNull(),
		Status:             types.StringNull(),
		FailureMessage:     types.StringNull(),
		MountPointStatus:   types.MapNull(types.StringType),
		IdempotencyKey:     types.StringNull(),
		Timeouts:           timeouts.Value{Object: types.ObjectNull(map[string]attr.Type{"create": types.StringType, "update": types.StringType})},
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
	resp.Diagnostics.AddWarning("Imported from the instance's current state",
		"mount_points is set to the mount points Lucidity reports as onboarded. If your configuration lists others, the next plan adds them (a new onboarding), and listing fewer fails at plan.")
}
