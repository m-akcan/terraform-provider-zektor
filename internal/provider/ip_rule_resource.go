package provider

import (
	"context"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

var (
	_ resource.Resource                   = (*ipRuleResource)(nil)
	_ resource.ResourceWithConfigure      = (*ipRuleResource)(nil)
	_ resource.ResourceWithImportState    = (*ipRuleResource)(nil)
	_ resource.ResourceWithValidateConfig = (*ipRuleResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*ipRuleResource)(nil)
)

func NewIPRuleResource() resource.Resource { return &ipRuleResource{} }

type ipRuleResource struct{ client *client.Client }

type ipRuleModel struct {
	ID          types.String `tfsdk:"id"`
	DatabaseID  types.String `tfsdk:"database_id"`
	Cidr        types.String `tfsdk:"cidr"`
	RoleID      types.String `tfsdk:"role_id"`
	Description types.String `tfsdk:"description"`
}

func (r *ipRuleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ip_rule"
}

func (r *ipRuleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}

	resp.Schema = schema.Schema{
		MarkdownDescription: "Allows connections to a database from an address or range.\n\n" +
			"Once a database has IP rules, it accepts new connections only from the addresses they allow. A rule without " +
			"`role_id` applies to every role, one with `role_id` to that role only. Removing the last rule opens the database " +
			"to every address again. A rule can't be changed: changing any argument deletes it and creates a new one.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "The rule's id. Import a rule as `<database id>/<rule id>`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"database_id": schema.StringAttribute{
				MarkdownDescription: "Id of the `zektor_database` the rule belongs to.",
				Required:            true,
				PlanModifiers:       replace,
			},
			"cidr": schema.StringAttribute{
				MarkdownDescription: "An IPv4 or IPv6 address (`203.0.113.7`) or range (`203.0.113.0/24`).",
				Required:            true,
				// 203.0.113.7 and 203.0.113.7/32 are the same rule: only a different range replaces it.
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(
					func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
						before, _ := normalizeCIDR(req.StateValue.ValueString())
						after, _ := normalizeCIDR(req.PlanValue.ValueString())
						resp.RequiresReplace = before != after
					},
					"Replaced when the range changes.", "Replaced when the range changes.")},
			},
			"role_id": schema.StringAttribute{
				MarkdownDescription: "Id of a `zektor_role`: the rule then applies to that role only. Leave it out for the whole database. " +
					"PostgreSQL only: on a MariaDB database the plan stops with an error " +
					"(for a database created in the same apply, the apply stops before the rule is created).",
				Optional:      true,
				PlanModifiers: replace,
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "A note on what the address is, such as `office`.",
				Optional:            true,
				PlanModifiers:       replace,
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 128)},
			},
		},
	}
}

func (r *ipRuleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureClient(req.ProviderData, &resp.Diagnostics)
}

func (r *ipRuleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cidr types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("cidr"), &cidr)...)
	if cidr.IsNull() || cidr.IsUnknown() {
		return
	}
	if _, err := normalizeCIDR(cidr.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("cidr"), "Invalid address", err.Error())
	}
}

// ModifyPlan stops a per-role rule on a MariaDB database, which has rules only for the
// whole database, when the database already exists. For one created in the same apply
// the API refuses it.
func (r *ipRuleResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy
	}
	var plan, state ipRuleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() || plan.RoleID.IsNull() || (plan.RoleID.Equal(state.RoleID) && plan.DatabaseID.Equal(state.DatabaseID)) {
		return
	}
	if isMariaDB(ctx, r.client, plan.DatabaseID) {
		resp.Diagnostics.AddAttributeError(path.Root("role_id"), "No per-user rules on MariaDB",
			"Database "+plan.DatabaseID.ValueString()+" runs MariaDB, whose IP rules apply to the whole database. Leave role_id out.")
	}
}

func (r *ipRuleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importChild(ctx, req, resp, "rule")
}

func (r *ipRuleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var plan ipRuleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	body := client.CreateIPRuleRequest{Cidr: plan.Cidr.ValueString(), Description: plan.Description.ValueStringPointer()}
	if !plan.RoleID.IsNull() {
		roleID, err := strconv.ParseInt(plan.RoleID.ValueString(), 10, 64)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("role_id"), "Invalid role id", "role_id is a number, such as zektor_role.app.id.")
			return
		}
		body.RoleID = &roleID
	}

	created, err := r.client.CreateIPRule(ctx, plan.DatabaseID.ValueString(), body)
	if err != nil {
		resp.Diagnostics.AddError("Couldn't create the IP rule", err.Error())
		return
	}
	if created.Warning != nil && *created.Warning != "" {
		resp.Diagnostics.AddWarning("IP rule "+created.Rule.Cidr, *created.Warning)
	}
	plan.ID = types.StringValue(strconv.FormatInt(created.Rule.ID, 10))
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *ipRuleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var state ipRuleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	rules, err := r.client.ListIPRules(ctx, state.DatabaseID.ValueString())
	if client.IsNotFound(err) {
		gone, status, err := databaseGone(ctx, r.client, state.DatabaseID.ValueString())
		switch {
		case err != nil:
			resp.Diagnostics.AddError("Couldn't read the IP rules", err.Error())
		case gone:
			resp.State.RemoveResource(ctx)
		case status == "active" || status == "maintenance":
			resp.Diagnostics.AddWarning("IP rule "+state.Cidr.ValueString()+" not checked",
				"IP rules of database "+state.DatabaseID.ValueString()+" can't be read right now. Try again later.")
		default:
			resp.Diagnostics.AddWarning("IP rule "+state.Cidr.ValueString()+" not checked",
				"Database "+state.DatabaseID.ValueString()+" is "+status+", so its IP rules can't be read until it is active again.")
		}
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Couldn't read the IP rules", err.Error())
		return
	}
	var rule *client.IPRule
	for i := range rules {
		if strconv.FormatInt(rules[i].ID, 10) == state.ID.ValueString() {
			rule = &rules[i]
		}
	}
	if rule == nil {
		resp.State.RemoveResource(ctx)
		return
	}

	// The API stores 203.0.113.7 as 203.0.113.7/32; the address stays as written while it means the same.
	if written, err := normalizeCIDR(state.Cidr.ValueString()); state.Cidr.IsNull() || err != nil || written != rule.Cidr {
		state.Cidr = types.StringValue(rule.Cidr)
	}
	state.RoleID = types.StringNull()
	if rule.RoleID != nil {
		state.RoleID = types.StringValue(strconv.FormatInt(*rule.RoleID, 10))
	}
	state.Description = types.StringPointerValue(rule.Description)
	if rule.Description != nil && *rule.Description == "" {
		state.Description = types.StringNull()
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Update only records the same range written another way (203.0.113.7 for
// 203.0.113.7/32): every other change replaces the rule.
func (r *ipRuleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan ipRuleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *ipRuleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var state ipRuleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.DeleteIPRule(ctx, state.DatabaseID.ValueString(), state.ID.ValueString())
	if client.IsNotFound(err) {
		// Gone already, unless the rules can't be reached at all: then the rule still applies.
		if _, listErr := r.client.ListIPRules(ctx, state.DatabaseID.ValueString()); listErr == nil {
			return
		}
		gone, status, checkErr := databaseGone(ctx, r.client, state.DatabaseID.ValueString())
		if checkErr == nil && gone {
			return
		}
		if checkErr == nil && childUnreachable(status) {
			// Failing here would keep the database from ever being destroyed.
			resp.Diagnostics.AddWarning("IP rule for "+state.Cidr.ValueString()+" not deleted",
				"Database "+state.DatabaseID.ValueString()+" is "+status+", so its IP rules can't be reached. Terraform lets go of the rule; "+
					"it may still apply to the database until the database is deleted.")
			return
		}
		why := "its IP rules can't be reached right now"
		if status != "" && status != "active" && status != "maintenance" {
			why = "it is " + status
		}
		resp.Diagnostics.AddError("Couldn't delete the IP rule for "+state.Cidr.ValueString(),
			"The rule on database "+state.DatabaseID.ValueString()+" still applies: "+why+". Try again later.")
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Couldn't delete the IP rule for "+state.Cidr.ValueString(), err.Error())
	}
}
