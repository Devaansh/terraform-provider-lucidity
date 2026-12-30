package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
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
	RoleAssignments types.Set    `tfsdk:"role_assignments"`
	IsAccountAdmin  types.Bool   `tfsdk:"is_account_admin"`
	Status          types.String `tfsdk:"status"`
}

type userRoleAssignmentModel struct {
	CloudProviderAccountID types.String `tfsdk:"cloud_provider_account_id"`
	Role                   types.String `tfsdk:"role"`
}

var userRoleAssignmentType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"cloud_provider_account_id": types.StringType,
	"role":                      types.StringType,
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
		Description: "A user on the Lucidity account: invited by email, with a role on one or more cloud accounts, or as an account admin. " +
			"Managing users needs an account admin's refresh token, and nobody can change their own user through the API. " +
			"Destroying a user is permanent: Lucidity deactivates and then deletes it, and the same email can never be invited again. The plan warns when that will happen.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The user's ID (userId), a UUID that never changes. Also the import ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"email": schema.StringAttribute{
				Required: true,
				Description: "Email address the invitation goes to. Changing it replaces the user: the old user is permanently deleted (that email can't be invited again) " +
					"and the new email is invited. Case-only changes are ignored.",
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
						resp.RequiresReplace = !strings.EqualFold(req.StateValue.ValueString(), req.PlanValue.ValueString())
					}, "Changing the email (other than its case) replaces the user.", "Changing the email (other than its case) replaces the user."),
				},
			},
			"name": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Full name, set when the user is invited. The API can't change it afterwards: if it differs from the name in Lucidity, " +
					"the plan warns and Lucidity's name is kept. Unset: whatever Lucidity records.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"role_assignments": schema.SetNestedAttribute{
				Optional: true,
				Description: "The user's role on each cloud account. This is the complete set: the user has no access to a cloud account left out. " +
					"Required, with at least one entry, unless is_account_admin = true.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"cloud_provider_account_id": schema.StringAttribute{
							Required:    true,
							Description: "The cloud account, once per user: AWS account ID, Azure subscription ID or GCP project ID, as the lucidity_tenants data source lists it.",
							Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
						},
						"role": schema.StringAttribute{
							Required:    true,
							Description: "Role on this cloud account: `Viewer` or `Editor` (see the lucidity_roles data source).",
							Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
						},
					},
				},
			},
			"is_account_admin": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Defaults to false. true makes the user an account admin, with every permission on every cloud account, so role_assignments must be unset. " +
					"The API can't revoke admin, so changing true back to false fails at plan.",
			},
			"status": schema.StringAttribute{
				Computed:      true,
				Description:   "`ACTIVE`, or `INACTIVE` once deactivated. A deactivated user can't be changed or reactivated through the API.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// ValidateConfig checks what the schema can't express: an account admin has
// no roles (it holds every permission, and Lucidity reports none for it),
// everyone else has a role on at least one cloud account, and each cloud
// account appears once. Unknown values are left for a later check.
func (r *userResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg userResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || cfg.RoleAssignments.IsUnknown() {
		return
	}
	if !cfg.IsAccountAdmin.IsUnknown() {
		resp.Diagnostics.Append(checkAdminOrRoles(cfg)...)
	}

	seen := map[string]bool{}
	for _, e := range cfg.RoleAssignments.Elements() {
		obj, ok := e.(types.Object)
		if !ok || obj.IsUnknown() || obj.IsNull() {
			continue
		}
		id, ok := obj.Attributes()["cloud_provider_account_id"].(types.String)
		if !ok || id.IsUnknown() || id.IsNull() {
			continue
		}
		key := strings.ToLower(id.ValueString())
		if seen[key] {
			resp.Diagnostics.AddAttributeError(path.Root("role_assignments"), "Cloud account listed twice",
				fmt.Sprintf("role_assignments has more than one entry for cloud account %s. A user has one role per cloud account: keep one entry.", id.ValueString()))
		}
		seen[key] = true
	}
}

// checkAdminOrRoles enforces "an account admin, or a role on at least one
// cloud account". Create and Update repeat it before calling the API, for
// values that weren't known when the configuration was validated.
func checkAdminOrRoles(m userResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics
	assigned := len(m.RoleAssignments.Elements())
	switch {
	case m.IsAccountAdmin.ValueBool() && assigned > 0:
		diags.AddAttributeError(path.Root("role_assignments"), "An account admin can't have roles",
			"An account admin holds every permission on every cloud account. Remove role_assignments, or is_account_admin = true.")
	case !m.IsAccountAdmin.ValueBool() && assigned == 0:
		diags.AddAttributeError(path.Root("role_assignments"), "User without access to any cloud account",
			"A user needs a role on at least one cloud account. Add an entry to role_assignments, or set is_account_admin = true.")
	}
	return diags
}

// ModifyPlan says at plan time what the API can't do, rather than half-way
// through an apply, and warns when a user will be deleted for good. A
// deletion only gets a warning: it never needs a second step.
func (r *userResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state, plan userResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if req.Plan.Raw.IsNull() {
		resp.Diagnostics.AddWarning("Lucidity user will be deleted",
			fmt.Sprintf("%s will be permanently deleted from Lucidity. This can't be undone, and the same email can never be invited again.", state.Email.ValueString()))
		return
	}
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !strings.EqualFold(state.Email.ValueString(), plan.Email.ValueString()) {
		resp.Diagnostics.AddAttributeWarning(path.Root("email"), "Lucidity user will be deleted",
			fmt.Sprintf("Changing the email replaces the user: %s will be permanently deleted from Lucidity, and that email can never be invited again. The new email gets an invitation.", state.Email.ValueString()))
		return // a new user, so nothing below applies
	}

	// The API can't rename a user. Plan the name Lucidity has, so the
	// difference is a warning and not a change that can never be applied.
	if !state.Name.IsNull() && !plan.Name.Equal(state.Name) {
		if !plan.Name.IsUnknown() {
			detail := fmt.Sprintf("Lucidity has %s as %q and can't change a user's name, so name = %q is ignored.", state.Email.ValueString(), state.Name.ValueString(), plan.Name.ValueString())
			if state.Name.ValueString() == "" {
				detail += " Remove name from the configuration."
			} else {
				detail += fmt.Sprintf(" Set name = %q in the configuration, or remove it.", state.Name.ValueString())
			}
			resp.Diagnostics.AddAttributeWarning(path.Root("name"), "User's name differs from Lucidity", detail)
		}
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("name"), state.Name)...)
	}

	if !isUserActive(state.Status.ValueString()) {
		rolesChange := !plan.RoleAssignments.IsUnknown() && !plan.RoleAssignments.Equal(state.RoleAssignments)
		adminChange := !plan.IsAccountAdmin.IsUnknown() && !plan.IsAccountAdmin.Equal(state.IsAccountAdmin)
		if rolesChange || adminChange {
			resp.Diagnostics.AddError("Lucidity user is deactivated", deactivatedDetail(state))
		}
		return
	}
	if state.IsAccountAdmin.ValueBool() && !plan.IsAccountAdmin.IsUnknown() && !plan.IsAccountAdmin.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("is_account_admin"), "Account admin can't be revoked",
			fmt.Sprintf("%s is an account admin in Lucidity but not in the configuration, and the API can't revoke admin. "+
				"Set is_account_admin = true and remove role_assignments, or delete the user.", state.Email.ValueString()))
	}
}

func deactivatedDetail(m userResourceModel) string {
	return fmt.Sprintf("%s (id %s) is deactivated, and the API can't change or reactivate a deactivated user. "+
		"Undo the change, or remove the user from the configuration, which deletes it. To restore the user, contact Lucidity support.", m.Email.ValueString(), m.ID.ValueString())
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

// inviteRefused reports whether a failed invite certainly created nothing:
// the API or the login answered with a refusal. Anything else (a 5xx, a lost
// or unreadable response, an interrupted apply) may have created the user.
func inviteRefused(err error) bool {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPStatus < http.StatusInternalServerError
	}
	var authErr client.AuthError
	return errors.As(err, &authErr)
}

// Create invites the user with a single call that also sets its roles.
//
// It must never return an error together with state: Terraform would taint
// the user and the next apply would delete it, losing its email for good.
// So a failure either leaves no state (and the next apply explains how to
// import a user that does exist), or the user is kept with a warning.
func (r *userResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan userResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(checkAdminOrRoles(plan)...)
	assignments, diags := assignmentsFromSet(ctx, plan.RoleAssignments)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	email := plan.Email.ValueString()

	// Check first: the email may already be a user, and after a lost
	// response this is what tells "created by us" from "was already there".
	existing, found, err := r.client.FindUserByEmail(ctx, email)
	if err != nil {
		userError(&resp.Diagnostics, "Unable to check existing Lucidity users", err)
		return
	}
	if found {
		if !isUserActive(existing.Status) {
			resp.Diagnostics.AddError("Email belongs to a deactivated user",
				fmt.Sprintf("%s is a deactivated Lucidity user (id %s). Lucidity can't invite it again or reactivate it through the API; contact Lucidity support, or use a different email.", existing.Email, existing.UserID))
			return
		}
		resp.Diagnostics.AddError("User already exists",
			fmt.Sprintf("%s is already a user on this Lucidity account (id %s). Manage it here with `terraform import lucidity_user.<name> %s`.", existing.Email, existing.UserID, existing.UserID))
		return
	}

	u, err := r.client.InviteUser(ctx, client.UserInvite{
		Email:           email,
		Name:            plan.Name.ValueString(), // "" when unset or unknown: not sent
		RoleAssignments: assignments,
		IsAccountAdmin:  plan.IsAccountAdmin.ValueBool(),
	})
	if err != nil && inviteRefused(err) {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusConflict {
			// Not listed, yet taken: the email of a deleted user.
			resp.Diagnostics.AddError("Email can't be invited",
				fmt.Sprintf("%s. %s isn't a current user, so it most likely belonged to a deleted user: Lucidity never lets a deleted email be invited again. Use a different email, or contact Lucidity support.", apiErr.Error(), email))
			return
		}
		userError(&resp.Diagnostics, "Unable to invite Lucidity user", err)
		return
	}
	if err != nil {
		// The email wasn't a user before the invite; if it is now, this
		// invite created it and the response was lost. Adopt it.
		adopted, ok, findErr := r.client.FindUserByEmail(ctx, email)
		if findErr != nil || !ok || adopted.UserID == "" || !isUserActive(adopted.Status) {
			resp.Diagnostics.AddError("Lucidity user may not have been invited",
				fmt.Sprintf("Inviting %s failed: %s. It isn't certain whether the user was created. Run `terraform apply` again: it invites the user, or, if the user exists by then, tells you how to import it.", email, err))
			return
		}
		detail := fmt.Sprintf("Inviting %s returned an error (%s), but the user exists (id %s), so it's now managed here.", email, err, adopted.UserID)
		if adopted.IsAccountAdmin != plan.IsAccountAdmin.ValueBool() || !sameAssignments(adopted.RoleAssignments, assignments) {
			detail += " Its access in Lucidity differs from the configuration: run `terraform apply` again to correct it."
		}
		resp.Diagnostics.AddWarning("Lucidity user created despite an error", detail)
		u = adopted
	}
	if u.UserID == "" {
		// Older backends didn't return the ID on POST; look it up.
		if found, ok, err := r.client.FindUserByEmail(ctx, email); err == nil && ok {
			u.UserID = found.UserID
		}
	}
	if u.UserID == "" {
		resp.Diagnostics.AddError("Lucidity returned no user ID",
			fmt.Sprintf("%s was invited, but Lucidity didn't return its ID, so it isn't in Terraform state. Add it with `terraform import lucidity_user.<name> %s`.", email, email))
		return
	}

	// State gets the planned values, as Terraform requires. The next refresh
	// reads the real ones, so any difference shows in the next plan.
	plan.ID = types.StringValue(u.UserID)
	plan.Status = types.StringValue(u.Status)
	if u.Status == "" {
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
			fmt.Sprintf("%s (id %s) was deactivated outside Terraform. The API can't change or reactivate it. "+
				"Remove it from the configuration to delete it, or run `terraform state rm` to stop managing it. To restore the user, contact Lucidity support.", u.Email, id))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// applyUser copies the API's view into the model, keeping the configured
// spelling where only case differs.
func applyUser(ctx context.Context, m *userResourceModel, u *client.User) diag.Diagnostics {
	if u.UserID != "" {
		m.ID = types.StringValue(u.UserID)
	}
	if u.Email != "" && !strings.EqualFold(m.Email.ValueString(), u.Email) {
		m.Email = types.StringValue(u.Email)
	}
	if u.Name != "" || m.Name.IsNull() {
		m.Name = types.StringValue(u.Name)
	}
	m.Status = types.StringValue(u.Status)

	// A deactivated user can't be changed, so keep the access already
	// recorded: any difference would plan a change that always fails. After
	// an import nothing is recorded yet.
	imported := m.IsAccountAdmin.IsNull()
	if !isUserActive(u.Status) && !imported {
		return nil
	}
	m.IsAccountAdmin = types.BoolValue(u.IsAccountAdmin)
	if u.IsAccountAdmin {
		// role_assignments = [] on an admin is valid; keep it as written.
		if m.RoleAssignments.IsNull() || len(m.RoleAssignments.Elements()) > 0 {
			m.RoleAssignments = types.SetNull(userRoleAssignmentType)
		}
		return nil
	}
	set, diags := assignmentsToSet(ctx, u.RoleAssignments, m.RoleAssignments)
	m.RoleAssignments = set
	return diags
}

// assignmentsFromSet converts role_assignments to the API's form, which
// takes a list of roles per cloud account; the provider sends one.
func assignmentsFromSet(ctx context.Context, s types.Set) ([]client.RoleAssignment, diag.Diagnostics) {
	if s.IsNull() || s.IsUnknown() {
		return nil, nil
	}
	var items []userRoleAssignmentModel
	diags := s.ElementsAs(ctx, &items, false)
	out := make([]client.RoleAssignment, 0, len(items))
	for _, it := range items {
		out = append(out, client.RoleAssignment{CloudProviderAccountID: it.CloudProviderAccountID.ValueString(), Roles: []string{it.Role.ValueString()}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CloudProviderAccountID < out[j].CloudProviderAccountID })
	return out, diags
}

// assignmentsToSet converts the API's assignments; none becomes null. An
// entry that matches the prior one ignoring case keeps the prior spelling.
func assignmentsToSet(ctx context.Context, api []client.RoleAssignment, prior types.Set) (types.Set, diag.Diagnostics) {
	priorItems, diags := assignmentsFromSet(ctx, prior)
	priorByAccount := map[string]client.RoleAssignment{}
	for _, a := range priorItems {
		priorByAccount[strings.ToLower(a.CloudProviderAccountID)] = a
	}
	var elems []attr.Value
	for _, a := range api {
		if len(a.Roles) == 0 {
			continue
		}
		if p, ok := priorByAccount[strings.ToLower(a.CloudProviderAccountID)]; ok {
			a.CloudProviderAccountID = p.CloudProviderAccountID
			if sameRolesIgnoringCase(p.Roles, a.Roles) {
				a.Roles = p.Roles
			}
		}
		// More than one role can't be written in the configuration, so show
		// them all: the plan then sets the configured one.
		// TODO(api): confirm live that Editor comes back alone, not with
		// Viewer, which would show here as a difference on every plan.
		roles := append([]string(nil), a.Roles...)
		sort.Strings(roles)
		obj, d := types.ObjectValue(userRoleAssignmentType.AttrTypes, map[string]attr.Value{
			"cloud_provider_account_id": types.StringValue(a.CloudProviderAccountID),
			"role":                      types.StringValue(strings.Join(roles, ", ")),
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

// sameAssignments compares two lists ignoring order, case and cloud accounts
// without roles.
func sameAssignments(a, b []client.RoleAssignment) bool {
	index := func(list []client.RoleAssignment) map[string][]string {
		m := map[string][]string{}
		for _, x := range list {
			if len(x.Roles) > 0 {
				m[strings.ToLower(x.CloudProviderAccountID)] = x.Roles
			}
		}
		return m
	}
	ma, mb := index(a), index(b)
	if len(ma) != len(mb) {
		return false
	}
	for account, roles := range ma {
		if !sameRolesIgnoringCase(roles, mb[account]) {
			return false
		}
	}
	return true
}

func (r *userResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state userResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	var change client.UserUpdate
	summary := ""
	switch {
	case plan.IsAccountAdmin.ValueBool() && !state.IsAccountAdmin.ValueBool():
		// Lucidity drops the user's roles itself.
		change.IsAccountAdmin = true
		summary = "Unable to make the Lucidity user an account admin"
	case !plan.RoleAssignments.Equal(state.RoleAssignments):
		var diags diag.Diagnostics
		change.RoleAssignments, diags = assignmentsFromSet(ctx, plan.RoleAssignments)
		resp.Diagnostics.Append(diags...)
		summary = "Unable to update the Lucidity user's roles"
	}
	if summary != "" {
		resp.Diagnostics.Append(checkAdminOrRoles(plan)...)
		if !isUserActive(state.Status.ValueString()) {
			resp.Diagnostics.AddError("Lucidity user is deactivated", deactivatedDetail(state))
		}
		if resp.Diagnostics.HasError() {
			return
		}
		if _, err := r.client.UpdateUser(ctx, id, change); err != nil {
			userError(&resp.Diagnostics, summary, err)
			return
		}
	}

	updated := state // id, name and status don't change here
	updated.Email = plan.Email
	updated.RoleAssignments = plan.RoleAssignments
	updated.IsAccountAdmin = plan.IsAccountAdmin
	resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
}

// Delete removes the user for good: it deactivates the user (also in the
// identity provider), then deletes it. This can't be undone, and Lucidity
// never lets the same email be invited again. ModifyPlan warns about it.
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
			// A retry after a lost response is refused because the user is
			// already deactivated, which is what this step is for.
			now, readErr := r.client.GetUser(ctx, id)
			if isNotFound(readErr) {
				return
			}
			if readErr != nil || isUserActive(now.Status) {
				userError(&resp.Diagnostics, "Unable to deactivate the Lucidity user", err)
				return
			}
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
				err = ctx.Err()
			case <-time.After(userDeleteRetryDelay):
				continue
			}
		}
		userError(&resp.Diagnostics, "Unable to delete the Lucidity user",
			fmt.Errorf("%w. The user is deactivated but not deleted; run the apply or destroy again to delete it", err))
		return
	}
}

// ImportState accepts the user ID, or the email (looked up).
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
}
