package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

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

var (
	_ resource.Resource                   = &userResource{}
	_ resource.ResourceWithConfigure      = &userResource{}
	_ resource.ResourceWithImportState    = &userResource{}
	_ resource.ResourceWithValidateConfig = &userResource{}
	_ resource.ResourceWithModifyPlan     = &userResource{}
)

// userDeleteRetries and userDeleteRetryDelay bound how long Delete waits
// for a just-deactivated user to be deletable (DELETE answers 409 while the
// user still counts as active). Variables so tests can shorten them.
var (
	userDeleteRetries    = 3
	userDeleteRetryDelay = 2 * time.Second
)

func newUserResource() resource.Resource {
	return &userResource{}
}

type userResource struct {
	client *client.Client
}

type userResourceModel struct {
	ID              types.String `tfsdk:"id"`
	Email           types.String `tfsdk:"email"`
	Name            types.String `tfsdk:"name"`
	Roles           types.Set    `tfsdk:"roles"`
	RoleAssignments types.Set    `tfsdk:"role_assignments"`
	IsAccountAdmin  types.Bool   `tfsdk:"is_account_admin"`
	Status          types.String `tfsdk:"status"`
}

type userRoleAssignmentModel struct {
	CloudProviderAccountID types.String `tfsdk:"cloud_provider_account_id"`
	Roles                  types.Set    `tfsdk:"roles"`
}

var userRoleAssignmentType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"cloud_provider_account_id": types.StringType,
	"roles":                     rolesSetType,
}}

func (r *userResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_user"
}

func (r *userResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *userResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A user on the Lucidity account: invited by email, with roles on every cloud account or per cloud account, or as an account admin. " +
			"Managing users needs an account admin's refresh token, and nobody can change their own user through the API. " +
			"Destroying a user is permanent: Lucidity deactivates and then deletes it, and the same email can never be invited again. " +
			"Use lifecycle { prevent_destroy = true } to guard against removing a user by accident.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The user's ID (userId), a UUID that never changes. Also the import ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"email": schema.StringAttribute{
				Required: true,
				Description: "Email address the invitation goes to. Changing it replaces the user: the old user is deactivated and deleted (permanently; " +
					"that email can't be invited again) and the new email is invited. Case-only changes are ignored.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
						resp.RequiresReplace = !strings.EqualFold(req.StateValue.ValueString(), req.PlanValue.ValueString())
					}, "Changing the email (other than its case) replaces the user.", "Changing the email (other than its case) replaces the user."),
				},
			},
			"name": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Full name, set when the user is invited. It can't be changed afterwards (the API rejects it, and the user can't be re-created " +
					"with the same email), so a change fails at plan. Unset: whatever Lucidity records.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"roles": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "Role names granted on every cloud account (`Viewer`, `Editor`; see the lucidity_roles data source). Set this or role_assignments, not both. " +
					"Lucidity reports roles per cloud account, so these count as matching when every cloud account the user has roles on has exactly these roles.",
				Validators: []validator.Set{
					setvalidator.SizeAtLeast(1),
					setvalidator.ConflictsWith(path.MatchRoot("role_assignments")),
				},
			},
			"role_assignments": schema.SetNestedAttribute{
				Optional: true,
				Description: "Roles per cloud account. This is the complete set: a cloud account left out has no roles. Set this or roles, not both. " +
					"Leave both unset for a user with no roles.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"cloud_provider_account_id": schema.StringAttribute{
							Required:    true,
							Description: "The cloud account: AWS account ID, Azure subscription ID or GCP project ID, as the lucidity_tenants data source lists it.",
						},
						"roles": schema.SetAttribute{
							Required:    true,
							ElementType: types.StringType,
							Description: "Role names on this cloud account, e.g. `Viewer`.",
							Validators:  []validator.Set{setvalidator.SizeAtLeast(1)},
						},
					},
				},
				Validators: []validator.Set{setvalidator.SizeAtLeast(1)},
			},
			"is_account_admin": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Defaults to false. true makes the user an account admin, with every permission on every cloud account (so roles and role_assignments must be unset). " +
					"Admin can't be revoked through the API, so changing true back to false fails at plan.",
			},
			"status": schema.StringAttribute{
				Computed:      true,
				Description:   "`ACTIVE`, or `INACTIVE` once deactivated. A deactivated user can't be changed or reactivated through the API.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// ValidateConfig rejects roles on an admin: admins hold every permission and
// Lucidity reports their role assignments as empty, so configured roles
// would show as drift on every plan.
func (r *userResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg userResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.IsAccountAdmin.ValueBool() && (!cfg.Roles.IsNull() || !cfg.RoleAssignments.IsNull()) {
		resp.Diagnostics.AddAttributeError(path.Root("is_account_admin"), "Roles can't be set on an account admin",
			"An account admin holds every permission on every cloud account, so roles and role_assignments must be unset when is_account_admin = true.")
	}
}

// ModifyPlan blocks the two changes the API can't make, at plan time rather
// than half-way through an apply: renaming a user, and revoking admin.
// Neither can be worked around by replacing the user either, because the
// same email can never be invited again.
func (r *userResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var state, plan userResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A replacement (new email) invites a new user, so neither rule applies.
	if !strings.EqualFold(state.Email.ValueString(), plan.Email.ValueString()) {
		return
	}
	if !plan.Name.IsUnknown() && !plan.Name.IsNull() && !state.Name.IsNull() && plan.Name.ValueString() != state.Name.ValueString() {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "A user's name can't be changed",
			fmt.Sprintf("Lucidity doesn't allow changing a user's name after the invite (current: %q). Set name back to %q, or remove it from the configuration. "+
				"Replacing the user isn't an option either: the same email can't be invited again.", state.Name.ValueString(), state.Name.ValueString()))
	}
	if state.IsAccountAdmin.ValueBool() && !plan.IsAccountAdmin.IsUnknown() && !plan.IsAccountAdmin.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("is_account_admin"), "Account admin can't be revoked",
			"Lucidity's API can make a user an account admin but can't revoke it. Set is_account_admin back to true. To remove admin rights, contact Lucidity support.")
	}
}

// userError adds the admin-token hint to a 403.
func userError(diags *diag.Diagnostics, summary string, err error) {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusForbidden {
		diags.AddError(summary, fmt.Sprintf("%s. Only account admins can invite, change or delete users, and nobody can change their own user: run the provider with another account admin's refresh token, not a service account's client credentials.", apiErr.Error()))
		return
	}
	diags.AddError(summary, err.Error())
}

func isUserActive(status string) bool {
	return strings.EqualFold(status, client.UserStatusActive)
}

func (r *userResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan userResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	email := plan.Email.ValueString()

	// Check first: the email may already be a user (invited in the
	// dashboard, or removed before and now blocked), and after a lost
	// response this is what tells "created by us" from "was already there".
	existing, found, err := r.client.FindUserByEmail(ctx, email)
	if err != nil {
		userError(&resp.Diagnostics, "Unable to check existing Lucidity users", err)
		return
	}
	if found {
		if !isUserActive(existing.Status) {
			resp.Diagnostics.AddError("Email belongs to a deactivated user",
				fmt.Sprintf("%s is a deactivated Lucidity user (status %s, id %s). Lucidity can't invite it again or reactivate it through the API; contact Lucidity support, or use a different email.", existing.Email, existing.Status, existing.UserID))
			return
		}
		resp.Diagnostics.AddError("User already exists",
			fmt.Sprintf("%s is already a user on this Lucidity account (id %s). Manage it here with `terraform import lucidity_user.<name> %s`.", existing.Email, existing.UserID, existing.UserID))
		return
	}

	invite := client.UserInvite{Email: email, IsAccountAdmin: plan.IsAccountAdmin.ValueBool()}
	if !plan.Name.IsUnknown() && !plan.Name.IsNull() {
		invite.Name = plan.Name.ValueString()
	}
	var diags diag.Diagnostics
	invite.Roles, diags = rolesFromSet(ctx, plan.Roles)
	resp.Diagnostics.Append(diags...)
	invite.RoleAssignments, diags = assignmentsFromSet(ctx, plan.RoleAssignments)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	u, err := r.client.InviteUser(ctx, invite)
	if err != nil {
		if !client.IsOutcomeUnknown(ctx, err) {
			var apiErr *client.APIError
			if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusConflict {
				// Not listed, yet taken: a user with this email was deleted,
				// and Lucidity never lets a deleted email be invited again.
				resp.Diagnostics.AddError("Email can't be invited",
					fmt.Sprintf("%s. %s isn't a current user, so it most likely belonged to a deleted user: Lucidity never lets a deleted email be invited again. Use a different email, or contact Lucidity support.", apiErr.Error(), email))
				return
			}
			userError(&resp.Diagnostics, "Unable to invite Lucidity user", err)
			return
		}
		// The email wasn't a user before the POST; if it is now, this
		// request created it and the response was lost. Adopt it.
		adopted, ok, findErr := r.client.FindUserByEmail(ctx, email)
		if findErr != nil || !ok {
			resp.Diagnostics.AddError("Unable to invite Lucidity user",
				fmt.Sprintf("%s. No user with email %s exists, so nothing was created; re-run apply.", err, email))
			return
		}
		resp.Diagnostics.AddWarning("Lucidity user created despite an error",
			fmt.Sprintf("Inviting %s returned %s, but the user exists (id %s); it has been adopted into state.", email, err, adopted.UserID))
		u = adopted
	}
	if u.UserID == "" {
		// Older backends didn't return the ID on POST; look it up.
		if found, ok, _ := r.client.FindUserByEmail(ctx, email); ok {
			u.UserID = found.UserID
		}
	}
	if u.UserID == "" {
		resp.Diagnostics.AddError("Lucidity returned no user ID",
			fmt.Sprintf("%s was invited, but Lucidity didn't return its userId. Import it with `terraform import lucidity_user.<name> %s` once the ID is visible.", email, email))
		return
	}

	plan.ID = types.StringValue(u.UserID)
	plan.Status = types.StringValue(u.Status)
	if plan.Status.ValueString() == "" {
		plan.Status = types.StringValue(client.UserStatusActive)
	}
	if plan.Name.IsUnknown() {
		plan.Name = types.StringValue(u.Name)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *userResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state userResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	u, err := r.client.GetUser(ctx, id)
	if err != nil {
		if isNotFound(err) {
			resp.Diagnostics.AddWarning("Lucidity user no longer found",
				fmt.Sprintf("User %s (%s) no longer exists on this Lucidity account. Removing it from Terraform state. The same email can't be invited again, so remove it from your configuration or use a different email.", id, state.Email.ValueString()))
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read Lucidity user", err.Error())
		return
	}

	resp.Diagnostics.Append(applyUser(ctx, &state, u)...)
	if !isUserActive(u.Status) {
		resp.Diagnostics.AddWarning("Lucidity user is deactivated",
			fmt.Sprintf("User %s (%s) is deactivated (status %s), outside Terraform. A deactivated user can't be changed or reactivated through the API. "+
				"Destroying it deletes it; or run `terraform state rm` to stop managing it. To restore it, contact Lucidity support.", id, u.Email, u.Status))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// applyUser copies the API's view into the model, keeping the configured
// spelling where only case differs (email, role names) and the configured
// roles form where the API's per-account answer matches it.
func applyUser(ctx context.Context, m *userResourceModel, u *client.User) diag.Diagnostics {
	var diags diag.Diagnostics
	m.ID = types.StringValue(u.UserID)
	if !strings.EqualFold(m.Email.ValueString(), u.Email) {
		m.Email = types.StringValue(u.Email)
	}
	if u.Name != "" || m.Name.IsNull() || m.Name.IsUnknown() {
		m.Name = types.StringValue(u.Name)
	}
	m.Status = types.StringValue(u.Status)
	m.IsAccountAdmin = types.BoolValue(u.IsAccountAdmin)

	if u.IsAccountAdmin {
		m.Roles = types.SetNull(types.StringType)
		m.RoleAssignments = types.SetNull(userRoleAssignmentType)
		return diags
	}
	if !m.Roles.IsNull() {
		configured, d := rolesFromSet(ctx, m.Roles)
		diags.Append(d...)
		// No assignments at all can't be told apart from "every account
		// has these roles" when the account has no cloud accounts yet, so
		// it counts as matching.
		uniform := true
		for _, a := range u.RoleAssignments {
			if !sameRolesIgnoringCase(configured, a.Roles) {
				uniform = false
				break
			}
		}
		if uniform {
			m.RoleAssignments = types.SetNull(userRoleAssignmentType)
			return diags
		}
		// Roles differ between accounts (changed outside Terraform): show
		// the real assignments, so the plan re-sends the configured roles.
		m.Roles = types.SetNull(types.StringType)
		m.RoleAssignments = types.SetNull(userRoleAssignmentType)
	}
	set, d := assignmentsToSet(ctx, u.RoleAssignments, m.RoleAssignments)
	diags.Append(d...)
	m.RoleAssignments = set
	return diags
}

func rolesFromSet(ctx context.Context, s types.Set) ([]string, diag.Diagnostics) {
	if s.IsNull() || s.IsUnknown() {
		return nil, nil
	}
	var roles []string
	diags := s.ElementsAs(ctx, &roles, false)
	sort.Strings(roles)
	return roles, diags
}

func assignmentsFromSet(ctx context.Context, s types.Set) ([]client.RoleAssignment, diag.Diagnostics) {
	if s.IsNull() || s.IsUnknown() {
		return nil, nil
	}
	var items []userRoleAssignmentModel
	diags := s.ElementsAs(ctx, &items, false)
	out := make([]client.RoleAssignment, 0, len(items))
	for _, it := range items {
		roles, d := rolesFromSet(ctx, it.Roles)
		diags.Append(d...)
		out = append(out, client.RoleAssignment{CloudProviderAccountID: it.CloudProviderAccountID.ValueString(), Roles: roles})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CloudProviderAccountID < out[j].CloudProviderAccountID })
	return out, diags
}

// assignmentsToSet converts the API's assignments; none becomes null. A
// cloud account's roles keep the prior spelling when they match ignoring
// case.
func assignmentsToSet(ctx context.Context, api []client.RoleAssignment, prior types.Set) (types.Set, diag.Diagnostics) {
	var diags diag.Diagnostics
	var elems []attr.Value
	priorByAccount := map[string][]string{}
	if p, d := assignmentsFromSet(ctx, prior); !d.HasError() {
		for _, a := range p {
			priorByAccount[a.CloudProviderAccountID] = a.Roles
		}
	}
	for _, a := range api {
		if len(a.Roles) == 0 {
			continue
		}
		roles := a.Roles
		if p, ok := priorByAccount[a.CloudProviderAccountID]; ok && sameRolesIgnoringCase(p, roles) {
			roles = p
		}
		rs, d := types.SetValueFrom(ctx, types.StringType, roles)
		diags.Append(d...)
		obj, d := types.ObjectValue(userRoleAssignmentType.AttrTypes, map[string]attr.Value{
			"cloud_provider_account_id": types.StringValue(a.CloudProviderAccountID),
			"roles":                     rs,
		})
		diags.Append(d...)
		elems = append(elems, obj)
	}
	if len(elems) == 0 {
		return types.SetNull(userRoleAssignmentType), diags
	}
	set, d := types.SetValue(userRoleAssignmentType, elems)
	diags.Append(d...)
	return set, diags
}

func (r *userResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state userResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if !isUserActive(state.Status.ValueString()) {
		resp.Diagnostics.AddError("Lucidity user is deactivated",
			fmt.Sprintf("User %s (%s) is deactivated and can't be changed through the API. Destroy it (which deletes it), or run `terraform state rm` to stop managing it.", id, state.Email.ValueString()))
		return
	}

	updated := state
	if plan.IsAccountAdmin.ValueBool() && !state.IsAccountAdmin.ValueBool() {
		admin := true
		if _, err := r.client.UpdateUser(ctx, id, client.UserUpdate{IsAccountAdmin: &admin}); err != nil {
			userError(&resp.Diagnostics, "Unable to make the Lucidity user an account admin", err)
			return
		}
		updated.IsAccountAdmin = types.BoolValue(true)
		updated.Roles = types.SetNull(types.StringType)
		updated.RoleAssignments = types.SetNull(userRoleAssignmentType)
	} else if !plan.IsAccountAdmin.ValueBool() && (!plan.Roles.Equal(state.Roles) || !plan.RoleAssignments.Equal(state.RoleAssignments)) {
		var u client.UserUpdate
		var diags diag.Diagnostics
		switch {
		case !plan.Roles.IsNull():
			u.Roles, diags = rolesFromSet(ctx, plan.Roles)
		case !plan.RoleAssignments.IsNull():
			var ra []client.RoleAssignment
			ra, diags = assignmentsFromSet(ctx, plan.RoleAssignments)
			u.RoleAssignments = &ra
		default:
			// Both unset: remove every role.
			u.RoleAssignments = &[]client.RoleAssignment{}
		}
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		if _, err := r.client.UpdateUser(ctx, id, u); err != nil {
			userError(&resp.Diagnostics, "Unable to update the Lucidity user's roles", err)
			return
		}
		updated.Roles = plan.Roles
		updated.RoleAssignments = plan.RoleAssignments
	}
	updated.Email = plan.Email // case-only change
	resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
}

// Delete removes the user for good: it deactivates the user (also in the
// identity provider), then deletes it. This can't be undone, and Lucidity
// never lets the same email be invited again. Guard with
// lifecycle { prevent_destroy = true }.
func (r *userResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state userResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	u, err := r.client.GetUser(ctx, id)
	if err != nil {
		if isNotFound(err) {
			return
		}
		userError(&resp.Diagnostics, "Unable to read the Lucidity user before deleting it", err)
		return
	}
	if isUserActive(u.Status) {
		if _, err := r.client.UpdateUser(ctx, id, client.UserUpdate{Status: client.UserStatusInactive}); err != nil {
			userError(&resp.Diagnostics, "Unable to deactivate the Lucidity user", err)
			return
		}
	}
	for attempt := 1; ; attempt++ {
		err = r.client.DeleteUser(ctx, id)
		if err == nil || isNotFound(err) {
			return
		}
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusConflict && attempt < userDeleteRetries {
			select {
			case <-ctx.Done():
				userError(&resp.Diagnostics, "Unable to delete the Lucidity user", ctx.Err())
				return
			case <-time.After(userDeleteRetryDelay):
			}
			continue
		}
		userError(&resp.Diagnostics, "Unable to delete the Lucidity user",
			fmt.Errorf("%w. The user is deactivated; re-run destroy to delete it", err))
		return
	}
}

// ImportState accepts the userId, or the email (looked up).
func (r *userResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := strings.TrimSpace(req.ID)
	if strings.Contains(id, "@") {
		u, found, err := r.client.FindUserByEmail(ctx, id)
		if err != nil {
			userError(&resp.Diagnostics, "Unable to look up the Lucidity user", err)
			return
		}
		if !found || u.UserID == "" {
			resp.Diagnostics.AddError("Cannot import non-existent remote object", fmt.Sprintf("No user with email %s on this Lucidity account.", id))
			return
		}
		id = u.UserID
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.AddWarning("Roles imported per cloud account",
		"Lucidity reports roles per cloud account, so they're imported into role_assignments. If your configuration grants them with roles (every cloud account) instead, "+
			"the next plan shows that switch; applying it re-sends the same roles.")
}
