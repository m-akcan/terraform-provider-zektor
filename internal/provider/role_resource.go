package provider

import (
	"context"
	"regexp"
	"sort"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

var (
	_ resource.Resource                = (*roleResource)(nil)
	_ resource.ResourceWithConfigure   = (*roleResource)(nil)
	_ resource.ResourceWithImportState = (*roleResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*roleResource)(nil)
)

// The predefined roles a login role may be granted, as the API accepts them.
var roleAttributes = []string{
	"pg_read_all_data", "pg_write_all_data", "pg_read_all_settings", "pg_read_all_stats",
	"pg_stat_scan_tables", "pg_monitor", "pg_signal_backend", "pg_checkpoint", "pg_maintain",
	"pg_use_reserved_connections", "pg_create_subscription",
}

func NewRoleResource() resource.Resource { return &roleResource{} }

type roleResource struct{ client *client.Client }

type roleModel struct {
	ID               types.String `tfsdk:"id"`
	DatabaseID       types.String `tfsdk:"database_id"`
	Name             types.String `tfsdk:"name"`
	Superuser        types.Bool   `tfsdk:"superuser"`
	Attributes       types.Set    `tfsdk:"attributes"`
	Username         types.String `tfsdk:"username"`
	Password         types.String `tfsdk:"password"`
	ConnectionString types.String `tfsdk:"connection_string"`
	Host             types.String `tfsdk:"host"`
	Port             types.Int64  `tfsdk:"port"`
}

func (r *roleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_role"
}

func (r *roleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}

	resp.Schema = schema.Schema{
		MarkdownDescription: "A login role on a PostgreSQL database, or a user on a MariaDB one, with its password.\n\n" +
			"The password exists only in the answer to creating the role: Zektor keeps no copy. Terraform stores it in its " +
			"state as a sensitive value, so keep your state somewhere private. A role can't be changed: changing any " +
			"argument deletes it and creates a new one with a new password.\n\n" +
			"A MariaDB user has all privileges on the `app` database and none outside it; it takes no `attributes` and can't be a `superuser`. " +
			"The owner user a MariaDB database is created with can be imported, but not destroyed: the API refuses deleting it, " +
			"because the database's connection details name it. Remove it from the state instead, with a `removed` block or " +
			"`terraform state rm`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "The role's id. Import a role as `<database id>/<role id>`.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"database_id": schema.StringAttribute{
				MarkdownDescription: "Id of the `zektor_database` the role belongs to.",
				Required:            true,
				PlanModifiers:       replace,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Role name: a letter, then letters, digits, `_` and `-`, at most 63 characters.",
				Required:            true,
				PlanModifiers:       replace,
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 63),
					stringvalidator.RegexMatches(regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`),
						"must start with a letter and contain only letters, digits, hyphens and underscores"),
				},
			},
			"superuser": schema.BoolAttribute{
				MarkdownDescription: "Make it a role like the database's default one: a superuser, or an owner with full access to the data " +
					"on databases that don't allow superusers. `attributes` is then ignored. PostgreSQL only: a MariaDB database has one owner " +
					"user, created with it, and every user has all privileges on its `app` database. `true` on a new MariaDB user stops the plan; " +
					"the owner user, imported, reads `true`.",
				Optional:      true,
				Computed:      true,
				Default:       booldefault.StaticBool(false),
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.RequiresReplace()},
			},
			"attributes": schema.SetAttribute{
				MarkdownDescription: "Predefined PostgreSQL roles to grant, such as `pg_read_all_data` for a read-only role or " +
					"`pg_read_all_data` and `pg_write_all_data` for an application. PostgreSQL only: on a MariaDB database the plan stops with an error " +
					"(for a database created in the same apply, the apply stops before the role is created).",
				ElementType:   types.StringType,
				Optional:      true,
				Computed:      true,
				Default:       setdefault.StaticValue(types.SetValueMust(types.StringType, nil)),
				PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplace()},
				Validators:    []validator.Set{setvalidator.ValueStringsAre(stringvalidator.OneOf(roleAttributes...))},
			},
			"username": schema.StringAttribute{
				MarkdownDescription: "User to connect as.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"password": schema.StringAttribute{
				MarkdownDescription: "The role's password. Empty for an imported role, whose password Zektor doesn't know.",
				Computed:            true,
				Sensitive:           true,
				PlanModifiers:       keep,
			},
			"connection_string": schema.StringAttribute{
				MarkdownDescription: "A URL with the password in it: `postgresql://` for PostgreSQL, " +
					"`mysql://…/app?ssl-mode=REQUIRED` for MariaDB. Empty for an imported role.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: keep,
			},
			"host": schema.StringAttribute{
				MarkdownDescription: "Host to connect to.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"port": schema.Int64Attribute{
				MarkdownDescription: "Port to connect to: `5432` for PostgreSQL, `3306` for MariaDB.",
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *roleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureClient(req.ProviderData, &resp.Diagnostics)
}

func (r *roleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importChild(ctx, req, resp, "role")
}

// ModifyPlan stops attributes and superuser for a MariaDB database, which has neither,
// once the database's id is known: while planning for a database that exists, during
// the apply for one created in the same apply.
func (r *roleResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy
	}
	var plan, state roleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	// Only what is new is checked: an imported MariaDB owner user reads superuser = true.
	sameDatabase := plan.DatabaseID.Equal(state.DatabaseID)
	attributes := !plan.Attributes.IsUnknown() && len(plan.Attributes.Elements()) > 0 &&
		!(sameDatabase && plan.Attributes.Equal(state.Attributes))
	superuser := plan.Superuser.ValueBool() && !(sameDatabase && state.Superuser.ValueBool())
	if (!attributes && !superuser) || !isMariaDB(ctx, r.client, plan.DatabaseID) {
		return
	}
	db := plan.DatabaseID.ValueString()
	if attributes {
		resp.Diagnostics.AddAttributeError(path.Root("attributes"), "No attributes on MariaDB",
			"Database "+db+" runs MariaDB, whose users have all privileges on the app database and take no attributes. Leave attributes out.")
	}
	if superuser {
		resp.Diagnostics.AddAttributeError(path.Root("superuser"), "No second owner user on MariaDB",
			"Database "+db+" runs MariaDB, which has one owner user, created with the database. Every other user has the same "+
				"privileges on the app database. Leave superuser out.")
	}
}

func (r *roleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var plan roleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	attributes := []string{}
	resp.Diagnostics.Append(plan.Attributes.ElementsAs(ctx, &attributes, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	sort.Strings(attributes)

	created, err := r.client.CreateRole(ctx, plan.DatabaseID.ValueString(), client.CreateRoleRequest{
		Name:       plan.Name.ValueString(),
		IsDefault:  plan.Superuser.ValueBool(),
		Attributes: attributes,
	})
	if err != nil {
		resp.Diagnostics.AddError("Couldn't create the role", err.Error())
		return
	}

	plan.ID = types.StringValue(strconv.FormatInt(created.RoleID, 10))
	plan.Username = types.StringValue(created.User)
	plan.Password = types.StringPointerValue(created.Password)
	plan.ConnectionString = types.StringPointerValue(created.ConnectionString)
	plan.Host = types.StringValue(created.Host)
	plan.Port = types.Int64Value(created.Port)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *roleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var state roleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	roles, err := r.client.ListRoles(ctx, state.DatabaseID.ValueString())
	if client.IsNotFound(err) {
		gone, status, err := databaseGone(ctx, r.client, state.DatabaseID.ValueString())
		switch {
		case err != nil:
			resp.Diagnostics.AddError("Couldn't read the roles", err.Error())
		case gone:
			resp.State.RemoveResource(ctx) // the database is gone, and its roles with it
		default:
			// Kept as it was: removing it would lose the password for good.
			resp.Diagnostics.AddWarning("Role "+state.Name.ValueString()+" not checked",
				"Database "+state.DatabaseID.ValueString()+" is "+status+", so its roles can't be read until it is active again.")
		}
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Couldn't read the roles", err.Error())
		return
	}
	var role *client.Role
	for i := range roles {
		if strconv.FormatInt(roles[i].ID, 10) == state.ID.ValueString() {
			role = &roles[i]
		}
	}
	if role == nil {
		resp.State.RemoveResource(ctx)
		return
	}

	state.Name = types.StringValue(role.Name)
	state.Superuser = types.BoolValue(role.IsDefault)
	// A superuser ignores attributes, so what was written stays; otherwise they are read back.
	if !role.IsDefault || state.Attributes.IsNull() {
		attributes := role.Attributes
		if attributes == nil || role.IsDefault {
			attributes = []string{}
		}
		set, diags := types.SetValueFrom(ctx, types.StringType, attributes)
		resp.Diagnostics.Append(diags...)
		state.Attributes = set
	}
	if state.Username.IsNull() || state.Username.ValueString() == "" {
		state.Username = types.StringValue(role.Username)
	}

	// An imported role: the password is unknown for good, the address isn't.
	if state.Host.IsNull() || state.Port.IsNull() {
		if conn, err := r.client.GetConnection(ctx, state.DatabaseID.ValueString()); err == nil {
			state.Host = types.StringValue(conn.Host)
			state.Port = types.Int64Value(conn.Port)
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Update is never called: every argument replaces the role.
func (r *roleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan roleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *roleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var state roleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.DeleteRole(ctx, state.DatabaseID.ValueString(), state.ID.ValueString())
	if client.IsNotFound(err) {
		// Gone already when its database is gone, or answers while active. Otherwise the
		// roles can't be reached, and the role may well still exist.
		gone, status, checkErr := databaseGone(ctx, r.client, state.DatabaseID.ValueString())
		switch {
		case checkErr != nil:
			resp.Diagnostics.AddError("Couldn't delete role "+state.Name.ValueString(),
				"The role may still exist: database "+state.DatabaseID.ValueString()+" couldn't be checked. "+checkErr.Error())
		case !gone && childUnreachable(status):
			// Failing here would keep the database from ever being destroyed.
			resp.Diagnostics.AddWarning("Role "+state.Name.ValueString()+" not deleted",
				"Database "+state.DatabaseID.ValueString()+" is "+status+", so its roles can't be reached. Terraform lets go of the role; "+
					"it may still exist inside the database until the database is deleted.")
		case !gone && status != "active" && status != "maintenance":
			resp.Diagnostics.AddError("Couldn't delete role "+state.Name.ValueString(),
				"Database "+state.DatabaseID.ValueString()+" is "+status+". Try again once it is active.")
		}
		return
	}
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Couldn't delete role "+state.Name.ValueString(), err.Error())
	}
}
