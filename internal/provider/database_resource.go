package provider

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

var (
	_ resource.Resource                   = (*databaseResource)(nil)
	_ resource.ResourceWithConfigure      = (*databaseResource)(nil)
	_ resource.ResourceWithImportState    = (*databaseResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*databaseResource)(nil)
	_ resource.ResourceWithValidateConfig = (*databaseResource)(nil)
)

// How long creating, scaling or growing may take before Terraform stops waiting.
// High availability builds three copies, and a new server where none has room.
// Tests shorten it.
var actionTimeout = 45 * time.Minute

// How long a destroy waits for the backend's teardown before it leaves the rest to
// the backend. Tests shorten it.
var deleteWait = 2 * time.Minute

func NewDatabaseResource() resource.Resource { return &databaseResource{} }

type databaseResource struct{ client *client.Client }

type databaseModel struct {
	ID                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	Plan               types.String `tfsdk:"plan"`
	Region             types.String `tfsdk:"region"`
	Version            types.String `tfsdk:"version"`
	HighAvailability   types.Bool   `tfsdk:"high_availability"`
	StorageGB          types.Int64  `tfsdk:"storage_gb"`
	AutoGrow           types.Bool   `tfsdk:"auto_grow"`
	AutoGrowLimitGB    types.Int64  `tfsdk:"auto_grow_limit_gb"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`

	Engine        types.String `tfsdk:"engine"`
	EngineVersion types.String `tfsdk:"engine_version"`
	StorageSizeGB types.Int64  `tfsdk:"storage_size_gb"`
	Status        types.String `tfsdk:"status"`
	Host          types.String `tfsdk:"host"`
	Port          types.Int64  `tfsdk:"port"`
	PooledPort    types.Int64  `tfsdk:"pooled_port"`
	ReadOnlyPort  types.Int64  `tfsdk:"read_only_port"`
	DatabaseName  types.String `tfsdk:"database_name"`
}

func (r *databaseResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_database"
}

func (r *databaseResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	keepInt := []planmodifier.Int64{int64planmodifier.UseStateForUnknown()}

	resp.Schema = schema.Schema{
		MarkdownDescription: "A managed PostgreSQL or MariaDB database. The plan decides the engine: `AKPG-*` plans run PostgreSQL, " +
			"`AKMD-*` plans MariaDB.\n\n" +
			"Terraform never replaces a database: `region`, `version` and `high_availability` can't be changed once it exists, " +
			"nor can a MariaDB database's `plan`, and a plan that would change them stops with an error instead of deleting your data. " +
			"A database whose creation failed stays in the state in status `error`, with a warning; delete it with `terraform destroy`. " +
			"If Terraform stops waiting for a new database (Ctrl-C, or after 45 minutes), the database stays in the state " +
			"and the next apply finishes setting it up. " +
			"Destroying waits up to 2 minutes for the database to be torn down; a longer teardown finishes in the background. " +
			"Credentials come from `zektor_role`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "The database's id, as the dashboard shows it (#42 is `42`).",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name shown in the dashboard: letters, digits and hyphens, starting with a letter or digit, 3 to 64 characters. Changing it renames the database.",
				Required:            true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(3, 64),
					stringvalidator.RegexMatches(regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`),
						"must contain only letters, digits and hyphens, and start with a letter or digit"),
				},
			},
			"plan": schema.StringAttribute{
				MarkdownDescription: "Plan name, such as `AKPG-10` (PostgreSQL) or `AKMD-10` (MariaDB); see the `zektor_plans` data source. " +
					"Changing it moves a PostgreSQL database to the new plan (a short restart). A MariaDB database's plan can't be changed yet, " +
					"and no database can move to another engine's plan.",
				Required: true,
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region code: `fsn1` (Germany) or `hel1` (Finland); see the `zektor_regions` data source. Can't be changed after creation.",
				Required:            true,
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z]+[0-9]+$`),
					"must be a region code in lower case, such as fsn1")},
			},
			"version": schema.StringAttribute{
				MarkdownDescription: "Major version, such as `18` for PostgreSQL or `12.3` for MariaDB (or a full one, such as `18.1`, " +
					"to create it on that release). Defaults to the plan's default. The major version can't be changed by Terraform: " +
					"upgrade a PostgreSQL database in the dashboard under Settings → Version, then set the new version here.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: keep,
			},
			"high_availability": schema.BoolAttribute{
				MarkdownDescription: "Run three copies on separate servers with automatic failover. Every copy is billed. Can't be changed after creation. " +
					"PostgreSQL only.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"storage_gb": schema.Int64Attribute{
				MarkdownDescription: "Least storage the database should have, in GB: raising it above `storage_size_gb` grows the storage " +
					"online. Storage never shrinks, so lowering it changes nothing. Leave it out to keep what the plan includes. " +
					"Automatic growth can take the database above it. Storage above what the plan includes is billed at €0.15 (net) per GB and month.",
				Optional:   true,
				Validators: []validator.Int64{int64validator.Between(1, 1000)},
			},
			"auto_grow": schema.BoolAttribute{
				MarkdownDescription: "Grow storage automatically when it is 80 % full. Needs `auto_grow_limit_gb`.",
				Optional:            true,
				Computed:            true,
				PlanModifiers:       []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"auto_grow_limit_gb": schema.Int64Attribute{
				MarkdownDescription: "Largest size automatic growth may reach, in GB. Must be above the database's size.",
				Optional:            true,
				Computed:            true,
				PlanModifiers:       keepInt,
				Validators:          []validator.Int64{int64validator.Between(1, 1000)},
			},
			"deletion_protection": schema.BoolAttribute{
				MarkdownDescription: "While `true`, deleting the database is refused, by `terraform destroy` too: set it to `false` and apply first. " +
					"In a team account only an admin can change it. Leave it out to keep what the dashboard has.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"engine": schema.StringAttribute{
				MarkdownDescription: "Database engine, from the plan: `postgres` or `mariadb`.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"engine_version": schema.StringAttribute{
				MarkdownDescription: "Full engine version running, such as `18.1` or `12.3.3`.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"storage_size_gb": schema.Int64Attribute{
				MarkdownDescription: "Storage the database has now, in GB.",
				Computed:            true,
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "`active` once the database is ready.",
				Computed:            true,
			},
			"host": schema.StringAttribute{
				MarkdownDescription: "Host to connect to.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"port": schema.Int64Attribute{
				MarkdownDescription: "Port for direct connections: `5432` for PostgreSQL, `3306` for MariaDB.",
				Computed:            true,
				PlanModifiers:       keepInt,
			},
			"pooled_port": schema.Int64Attribute{
				MarkdownDescription: "Port for pooled connections (PgBouncer, transaction mode), when the database has one. PostgreSQL only.",
				Computed:            true,
				PlanModifiers:       keepInt,
			},
			"read_only_port": schema.Int64Attribute{
				MarkdownDescription: "Port for read-only connections to the standbys. PostgreSQL with high availability only.",
				Computed:            true,
				PlanModifiers:       keepInt,
			},
			"database_name": schema.StringAttribute{
				MarkdownDescription: "Name of the database to connect to: `postgres` on PostgreSQL, `app` on MariaDB.",
				Computed:            true,
				PlanModifiers:       keep,
			},
		},
	}
}

// ValidateConfig: automatic growth needs a limit above the storage it starts from.
func (r *databaseResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var c databaseModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &c)...)
	if resp.Diagnostics.HasError() || c.AutoGrow.IsUnknown() || !c.AutoGrow.ValueBool() {
		return
	}
	if c.AutoGrowLimitGB.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("auto_grow_limit_gb"), "Automatic growth needs a limit",
			"Set auto_grow_limit_gb to the largest size, in GB, storage may grow to.")
		return
	}
	if !c.AutoGrowLimitGB.IsUnknown() && !c.StorageGB.IsNull() && !c.StorageGB.IsUnknown() &&
		c.AutoGrowLimitGB.ValueInt64() <= c.StorageGB.ValueInt64() {
		resp.Diagnostics.AddAttributeError(path.Root("auto_grow_limit_gb"), "Limit below the storage",
			fmt.Sprintf("auto_grow_limit_gb (%d) must be above storage_gb (%d).", c.AutoGrowLimitGB.ValueInt64(), c.StorageGB.ValueInt64()))
	}
}

func (r *databaseResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureClient(req.ProviderData, &resp.Diagnostics)
}

func (r *databaseResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := strconv.ParseInt(req.ID, 10, 64); err != nil {
		resp.Diagnostics.AddError("Invalid import ID", "Import a database by its number, for example `terraform import zektor_database.main 42`.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// ModifyPlan stops changes that would need a new database and works out which
// computed values a change makes unknown.
func (r *databaseResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy
	}
	if req.State.Raw.IsNull() {
		r.modifyCreatePlan(ctx, req, resp)
		return
	}
	var state, plan, config databaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if state.Status.ValueString() == "error" {
		resp.Diagnostics.AddWarning("Database "+state.ID.ValueString()+" is in error",
			"Terraform leaves it as it is. Check it in the dashboard; if it isn't wanted, delete it with terraform destroy.")
	}

	// A state from before the provider knew MariaDB has no engine: it is PostgreSQL.
	engine := state.Engine.ValueString()
	if engine == "" {
		engine = enginePostgres
	}
	if state.Engine.IsNull() && !req.Plan.Raw.Equal(req.State.Raw) {
		// Kept as null, the stored value would contradict what the update reads back
		// when the plan was made without a refresh.
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("engine"), engine)...)
	}
	fixed := func(attr string, planned, current string, hint string) {
		if planned == current || current == "" {
			return
		}
		resp.Diagnostics.AddAttributeError(path.Root(attr), "Can't change "+attr,
			fmt.Sprintf("Database %s has %s = %q, and Terraform would have to delete it and create a new one to make it %q. "+
				"It won't do that to a database. %s", state.ID.ValueString(), attr, current, planned, hint))
	}
	if !plan.Region.IsUnknown() {
		fixed("region", plan.Region.ValueString(), state.Region.ValueString(),
			fmt.Sprintf("Set region = %q, or create a new database and move your data.", state.Region.ValueString()))
	}
	if !config.Version.IsNull() && !config.Version.IsUnknown() {
		// Only the major version counts: 17.6 and 17 are the same database.
		hint := "Upgrade in the dashboard under Settings → Version (a backup is taken before and after), then set the version here to match."
		if engine == engineMariaDB {
			hint = fmt.Sprintf("MariaDB databases can't be upgraded yet. Set version = %q.", state.Version.ValueString())
		}
		fixed("version", majorVersion(engine, config.Version.ValueString()), majorVersion(engine, state.Version.ValueString()), hint)
	}
	if !plan.HighAvailability.IsUnknown() && !state.HighAvailability.IsNull() {
		fixed("high_availability", strconv.FormatBool(plan.HighAvailability.ValueBool()), strconv.FormatBool(state.HighAvailability.ValueBool()),
			"Create a new database with the setting you want and move your data.")
	}
	if !plan.Plan.IsUnknown() && !strings.EqualFold(plan.Plan.ValueString(), state.Plan.ValueString()) {
		if engine == engineMariaDB {
			fixed("plan", plan.Plan.ValueString(), state.Plan.ValueString(), fmt.Sprintf("A MariaDB database's plan can't be changed yet. "+
				"Set plan = %q, or create a new database on the plan you want and move your data.", state.Plan.ValueString()))
		} else if target := r.planEngine(ctx, plan.Plan.ValueString()); target != "" && target != engine {
			fixed("plan", plan.Plan.ValueString(), state.Plan.ValueString(), otherEngine(plan.Plan.ValueString(), target))
		}
	}

	// The size stays unless the database is changed: automatic growth or the
	// dashboard can grow it between plan and apply. A storage_gb above it is a change
	// even when nothing else is (a grow that failed before).
	grows := !plan.StorageGB.IsNull() && (plan.StorageGB.IsUnknown() || plan.StorageGB.ValueInt64() > state.StorageSizeGB.ValueInt64())
	if grows || !req.Plan.Raw.Equal(req.State.Raw) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("storage_size_gb"), types.Int64Unknown())...)
	} else {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("storage_size_gb"), state.StorageSizeGB)...)
	}
}

// modifyCreatePlan reads the engine from the plan before the database is created, and
// stops what that engine doesn't have. When the plans can't be read, the engine is
// known after apply, and Create says what went wrong.
func (r *databaseResource) modifyCreatePlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var plan databaseModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.Plan.IsUnknown() {
		return
	}
	engine := r.planEngine(ctx, plan.Plan.ValueString())
	if engine == "" {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("engine"), engine)...)
	if engine == engineMariaDB && plan.HighAvailability.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("high_availability"), "No high availability for MariaDB", noHighAvailability(plan.Plan.ValueString()))
	}
}

// planEngine is the engine of the plan with this name, or "" when the plans can't be
// read or have no such plan.
func (r *databaseResource) planEngine(ctx context.Context, name string) string {
	if r.client == nil {
		return ""
	}
	tiers, err := r.client.ListPlans(ctx)
	if err != nil {
		return ""
	}
	tier, err := findPlan(tiers, name)
	if err != nil {
		return ""
	}
	return engineOf(*tier)
}

func noHighAvailability(plan string) string {
	return fmt.Sprintf("Plan %s runs MariaDB, which runs as one copy. Leave high_availability out, or pick a PostgreSQL plan.", plan)
}

// otherEngine is why a database can't move to a plan of another engine.
func otherEngine(plan, engine string) string {
	return fmt.Sprintf("Plan %s runs %s, and a database keeps its engine. Create a new database on it and move your data.", plan, engineName(engine))
}

func (r *databaseResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var plan databaseModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()

	tiers, err := r.client.ListPlans(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Couldn't read the plans", err.Error())
		return
	}
	tier, err := findPlan(tiers, plan.Plan.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("plan"), "Unknown plan", err.Error())
		return
	}
	if engineOf(*tier) == engineMariaDB && plan.HighAvailability.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("high_availability"), "No high availability for MariaDB", noHighAvailability(tier.Name))
		return
	}
	locations, err := r.client.ListLocations(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Couldn't read the regions", err.Error())
		return
	}
	location, err := findLocation(locations, plan.Region.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("region"), "Unknown region", err.Error())
		return
	}

	body := client.CreateInstanceRequest{Name: plan.Name.ValueString(), Location: location.ID, PriceID: tier.ID}
	if v := plan.Version.ValueString(); !plan.Version.IsUnknown() && v != "" {
		image, err := findImage(tier, v)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("version"), "Version not offered", err.Error())
			return
		}
		body.DockerImageID = &image.ID
	}
	if plan.HighAvailability.ValueBool() {
		copies := int64(3)
		body.Copies = &copies
	}

	created, err := r.client.CreateInstance(ctx, body)
	if err == nil && created.InstanceID == 0 {
		err = errors.New("the API accepted the request, but its answer named no database")
	}
	if err != nil {
		resp.Diagnostics.AddError("Couldn't create the database", err.Error()+mayExist(err, body.Name))
		return
	}
	id := strconv.FormatInt(created.InstanceID, 10)

	// On record before waiting: if creating fails or Terraform is stopped, the
	// database is in the state rather than billed and forgotten.
	plan.ID = types.StringValue(id)
	resp.Diagnostics.Append(resp.State.Set(ctx, withoutUnknowns(plan))...)

	if err := r.client.WaitForAction(ctx, created.ActionID, "Creating database "+id); err != nil {
		if !r.createdAnyway(ctx, id, err, &resp.Diagnostics) {
			return
		}
	}

	// The database exists and works from here on. Anything that goes wrong now is a
	// warning: as an error it would taint the database and the next apply would
	// delete it. What wasn't done shows up as a difference, and the next apply retries.
	planned := plan
	storageDiags := r.applyStorage(ctx, id, plan, databaseModel{})
	storageDiags.Append(r.applyProtection(ctx, id, plan, databaseModel{})...)
	found, readDiags := r.read(ctx, &plan, locations)
	if readDiags.HasError() || !found {
		plan = withoutUnknowns(planned)
	}
	if !found {
		readDiags.AddError("Database "+id+" wasn't found", "It wasn't found right after it was created; the next refresh checks it again.")
	}
	if storageDiags.HasError() {
		// Recorded as asked for, so the apply is consistent; the next refresh shows what it is.
		if !planned.AutoGrow.IsUnknown() {
			plan.AutoGrow = planned.AutoGrow
		}
		if !planned.AutoGrowLimitGB.IsUnknown() {
			plan.AutoGrowLimitGB = planned.AutoGrowLimitGB
		}
		if !planned.DeletionProtection.IsUnknown() {
			plan.DeletionProtection = planned.DeletionProtection
		}
	}
	for _, d := range append(storageDiags, readDiags...) {
		if d.Severity() == diag.SeverityError {
			resp.Diagnostics.AddWarning(d.Summary(), d.Detail()+"\n\nDatabase "+id+" was created. Run terraform apply again to finish setting it up.")
		} else {
			resp.Diagnostics.Append(d)
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// createdAnyway decides what a new database whose wait didn't succeed means. It is
// never an error: that would taint the database and the next apply would delete
// it, and Terraform never deletes a database by itself. Active (when Terraform is
// still running) means the apply goes on, whatever the action said. Otherwise it
// stays in the state with a warning: still being created, or in error.
func (r *databaseResource) createdAnyway(ctx context.Context, id string, waitErr error, diags *diag.Diagnostics) bool {
	stopped := ctx.Err() != nil
	if stopped {
		// One last look, which the stopped wait can't give.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}
	inst, err := r.client.GetInstance(ctx, id)
	if err == nil && inst.Status == "active" && !stopped {
		return true
	}
	why := waitErr.Error()
	if err == nil && inst.Status == "error" {
		why = "Database " + id + " is in error: " + failureMessage(inst)
	}
	diags.AddWarning("Database "+id+" isn't ready", why+"\n\nIt is kept in the state. Once it is active, run terraform apply "+
		"again to finish setting it up. If it isn't wanted, delete it with terraform destroy.")
	return false
}

// mayExist is what the error about a create without a clear answer adds: the
// database may exist anyway. Only a refusal (4xx, a rate limit included) says
// nothing was done; no answer, a broken one or a 5xx doesn't.
func mayExist(err error, name string) string {
	var apiErr *client.Error
	if errors.As(err, &apiErr) && apiErr.Status < 500 {
		return ""
	}
	return fmt.Sprintf("\n\nThe API may have created it anyway, and it would be billed. Look for a database named %q in the dashboard. "+
		"If it is there, import it with terraform import <resource address> <its id>, or delete it.", name)
}

// doneAnyway is waitErr, unless the action reported failure while the database is
// active and has what was asked: then the change was made after all.
func (r *databaseResource) doneAnyway(ctx context.Context, id string, waitErr error, has func(*client.Instance) bool) error {
	var failed *client.ActionFailedError
	if !errors.As(waitErr, &failed) {
		return waitErr
	}
	if inst, err := r.client.GetInstance(ctx, id); err == nil && inst.Status == "active" && has(inst) {
		return nil
	}
	return waitErr
}

func failureMessage(inst *client.Instance) string {
	if inst.FailureMessage != nil && strings.TrimSpace(*inst.FailureMessage) != "" {
		return strings.TrimSpace(*inst.FailureMessage)
	}
	return "the API gave no reason"
}

func (r *databaseResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var state databaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, diags := r.read(ctx, &state, nil)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *databaseResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var plan, state databaseModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	id := state.ID.ValueString()
	plan.ID = state.ID

	// Values unknown when planning skip the checks there; nothing that needs a new database is done here.
	if attrs := unchangeable(plan, state); len(attrs) > 0 {
		resp.Diagnostics.AddError("Can't change "+strings.Join(attrs, ", "),
			"Database "+id+" would have to be deleted and created again. Terraform won't do that to a database.")
		return
	}

	if !plan.Name.Equal(state.Name) {
		if err := r.client.RenameInstance(ctx, id, plan.Name.ValueString()); err != nil {
			resp.Diagnostics.AddError("Couldn't rename the database", err.Error())
			return
		}
	}

	if !plan.Plan.Equal(state.Plan) {
		tiers, err := r.client.ListPlans(ctx)
		if err != nil {
			resp.Diagnostics.AddError("Couldn't read the plans", err.Error())
			return
		}
		target, err := findPlan(tiers, plan.Plan.ValueString())
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("plan"), "Unknown plan", err.Error())
			return
		}
		current, err := r.client.GetInstance(ctx, id)
		if err != nil {
			resp.Diagnostics.AddError("Couldn't read the database", err.Error())
			return
		}
		if engineOf(*target) != instanceEngine(current) {
			resp.Diagnostics.AddAttributeError(path.Root("plan"), "Can't change plan", otherEngine(target.Name, engineOf(*target)))
			return
		}
		if current.PricingTier.ID != target.ID {
			// Up or down by price, as the dashboard decides it.
			actionID, err := r.client.ScaleInstance(ctx, id, target.ID, target.MonthlyPriceEur > current.PricingTier.MonthlyPriceEur)
			if err != nil {
				resp.Diagnostics.AddError("Couldn't change the plan", err.Error())
				return
			}
			err = r.client.WaitForAction(ctx, actionID, "Moving database "+id+" to "+target.Name)
			if err = r.doneAnyway(ctx, id, err, func(i *client.Instance) bool { return i.PricingTier.ID == target.ID }); err != nil {
				resp.Diagnostics.AddError("Changing the plan failed", err.Error())
				return
			}
		}
	}

	resp.Diagnostics.Append(r.applyStorage(ctx, id, plan, state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.applyProtection(ctx, id, plan, state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned := plan
	found, diags := r.read(ctx, &plan, nil)
	if !found || diags.HasError() {
		// The change was made. What couldn't be read back stays as it was, never
		// unknown, and the next refresh reads it again.
		plan = fillUnknowns(planned, state)
	}
	if !found {
		resp.Diagnostics.AddError("Database "+id+" is gone", "It wasn't found after the update.")
	}
	for _, d := range diags {
		if d.Severity() == diag.SeverityError {
			resp.Diagnostics.AddWarning(d.Summary(), d.Detail()+"\n\nDatabase "+id+" was changed; the next refresh reads it again.")
		} else {
			resp.Diagnostics.Append(d)
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// unchangeable names what would change from state to plan that needs a new
// database. As in ModifyPlan, a value the state doesn't have yet changes nothing.
func unchangeable(plan, state databaseModel) []string {
	var attrs []string
	if state.Region.ValueString() != "" && plan.Region.ValueString() != state.Region.ValueString() {
		attrs = append(attrs, "region")
	}
	engine := state.Engine.ValueString()
	if v := majorVersion(engine, state.Version.ValueString()); v != "" && majorVersion(engine, plan.Version.ValueString()) != v {
		attrs = append(attrs, "version")
	}
	if !state.HighAvailability.IsNull() && !plan.HighAvailability.Equal(state.HighAvailability) {
		attrs = append(attrs, "high_availability")
	}
	if engine == engineMariaDB && !strings.EqualFold(plan.Plan.ValueString(), state.Plan.ValueString()) {
		attrs = append(attrs, "plan") // refused by the API
	}
	return attrs
}

func (r *databaseResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if notConfigured(r.client, &resp.Diagnostics) {
		return
	}
	var state databaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	ctx, cancel := context.WithTimeout(ctx, deleteWait)
	defer cancel()
	get := func() (inst *client.Instance, err error) {
		err = r.client.Retry(ctx, func() error { inst, err = r.client.GetInstance(ctx, id); return err })
		return inst, err
	}

	// The backend marks a database deleting before it answers DELETE, and tears it
	// down in the background, which takes minutes. One already deleting gets no second
	// DELETE, which would start a second teardown.
	inst, err := get()
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Couldn't delete database "+id, err.Error())
		return
	}
	if inst.Status != "deleting" {
		if err := r.client.DeleteInstance(ctx, id); client.IsNotFound(err) {
			return
		} else if err != nil {
			resp.Diagnostics.AddError("Couldn't delete database "+id, err.Error())
			return
		}
	}
	for {
		inst, err := get()
		switch {
		case client.IsNotFound(err):
			return
		case ctx.Err() != nil:
			resp.Diagnostics.AddWarning("Database "+id+" is still being deleted",
				"The API accepted the deletion and finishes the teardown in the background. Terraform no longer tracks it.")
			return
		case err != nil:
			resp.Diagnostics.AddError("Couldn't confirm database "+id+" is deleted", err.Error())
			return
		case inst.Status == "error":
			resp.Diagnostics.AddError("Deleting database "+id+" failed",
				"It is in error and stays in the state. Check it in the dashboard, then run terraform destroy again.")
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(r.client.PollInterval):
		}
	}
}

// applyStorage grows storage up to storage_gb and sets automatic growth, where the
// plan asks for something the database doesn't have yet.
func (r *databaseResource) applyStorage(ctx context.Context, id string, plan, state databaseModel) diag.Diagnostics {
	var diags diag.Diagnostics

	if !plan.StorageGB.IsNull() {
		current, err := r.client.GetInstance(ctx, id)
		if err != nil {
			diags.AddError("Couldn't read the database", err.Error())
			return diags
		}
		if want := plan.StorageGB.ValueInt64(); want > sizeGB(current) {
			actionID, err := r.client.GrowStorage(ctx, id, want)
			if err != nil {
				diags.AddAttributeError(path.Root("storage_gb"), "Couldn't grow the storage", err.Error())
				return diags
			}
			err = r.client.WaitForAction(ctx, actionID, fmt.Sprintf("Growing database %s to %d GB", id, want))
			if err = r.doneAnyway(ctx, id, err, func(i *client.Instance) bool { return sizeGB(i) >= want }); err != nil {
				diags.AddAttributeError(path.Root("storage_gb"), "Growing the storage failed", err.Error())
				return diags
			}
		}
	}

	var settings client.StorageSettings
	if !plan.AutoGrow.IsNull() && !plan.AutoGrow.IsUnknown() && !plan.AutoGrow.Equal(state.AutoGrow) {
		on := plan.AutoGrow.ValueBool()
		settings.EnableAutoScale = &on
	}
	if !plan.AutoGrowLimitGB.IsNull() && !plan.AutoGrowLimitGB.IsUnknown() && !plan.AutoGrowLimitGB.Equal(state.AutoGrowLimitGB) {
		limit := plan.AutoGrowLimitGB.ValueInt64()
		settings.AutoScalingLimitGb = &limit
	}
	if settings.EnableAutoScale != nil || settings.AutoScalingLimitGb != nil {
		if err := r.client.UpdateStorageSettings(ctx, id, settings); err != nil {
			diags.AddAttributeError(path.Root("auto_grow"), "Couldn't change automatic growth", err.Error())
		}
	}
	return diags
}

// applyProtection turns deletion protection on or off where the plan asks for what the
// database doesn't have. A new database starts without it.
func (r *databaseResource) applyProtection(ctx context.Context, id string, plan, state databaseModel) diag.Diagnostics {
	var diags diag.Diagnostics
	if plan.DeletionProtection.IsNull() || plan.DeletionProtection.IsUnknown() || plan.DeletionProtection.ValueBool() == state.DeletionProtection.ValueBool() {
		return diags
	}
	if err := r.client.SetDeletionProtection(ctx, id, plan.DeletionProtection.ValueBool()); err != nil {
		diags.AddAttributeError(path.Root("deletion_protection"), "Couldn't change deletion protection", err.Error())
	}
	return diags
}

// read fills the model from the API, and reports false when the database is gone.
// storage_gb is what the configuration asked for and is left alone; storage_size_gb
// is what the database has.
func (r *databaseResource) read(ctx context.Context, m *databaseModel, locations []client.Location) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	id := m.ID.ValueString()

	inst, err := r.client.GetInstance(ctx, id)
	if client.IsNotFound(err) {
		return false, diags
	}
	if err != nil {
		diags.AddError("Couldn't read database "+id, err.Error())
		return true, diags
	}
	if inst.PricingTier.Product != "" && !isDatabase(inst.PricingTier) {
		diags.AddError("Not a database", fmt.Sprintf("Instance %s runs %s, not PostgreSQL or MariaDB.", id, inst.PricingTier.Product))
		return true, diags
	}
	engine := instanceEngine(inst)
	m.Engine = types.StringValue(engine)

	m.Name = types.StringValue(inst.Name)
	// The plan stays as written while it names the same plan (akpg-10 for AKPG-10).
	if m.Plan.IsNull() || m.Plan.IsUnknown() || !strings.EqualFold(m.Plan.ValueString(), inst.PricingTier.Name) {
		m.Plan = types.StringValue(inst.PricingTier.Name)
	}
	// Without a location the region stays as it was.
	if inst.Location != "" {
		if _, known := regionByCity[strings.ToLower(inst.Location)]; locations == nil && !known {
			// The list asks the hosting provider, so only a city not known here needs it.
			// Without it the city still maps to something.
			locations, _ = r.client.ListLocations(ctx)
		}
		m.Region = types.StringValue(regionOf(inst.Location, locations))
	}
	m.HighAvailability = types.BoolValue(inst.Copies > 1)
	m.Status = types.StringValue(inst.Status)
	m.StorageSizeGB = types.Int64Value(sizeGB(inst))
	m.AutoGrow = types.BoolValue(inst.EnableAutoScale)
	m.AutoGrowLimitGB = types.Int64Value(inst.AutoScalingLimitGb)
	m.DeletionProtection = types.BoolValue(inst.DeletionProtection)
	m.DatabaseName = types.StringValue(defaultDatabaseName(engine))
	if inst.DBName != nil && *inst.DBName != "" {
		m.DatabaseName = types.StringValue(*inst.DBName)
	}

	running := ""
	if inst.DockerImage != nil {
		running = imageVersion(inst.DockerImage.Version)
	}
	m.EngineVersion = types.StringValue(running)
	// The version stays as written (17, or 17.6 after a minor update) while the major is the same.
	if m.Version.IsNull() || m.Version.IsUnknown() || majorVersion(engine, m.Version.ValueString()) != majorVersion(engine, running) {
		m.Version = types.StringValue(majorVersion(engine, running))
	}

	conn, err := r.client.GetConnection(ctx, id)
	switch {
	case err == nil:
		m.Host = types.StringValue(conn.Host)
		m.Port = types.Int64Value(conn.Port)
		m.PooledPort = types.Int64PointerValue(conn.PooledPort)
		m.ReadOnlyPort = types.Int64PointerValue(conn.ReadOnlyPort)
		if name := databaseIn(conn.ConnectionString); name != "" {
			m.DatabaseName = types.StringValue(name)
		}
	case client.IsNotFound(err):
		// Answered only while the database is active: the address stays as it was.
		if m.Host.IsUnknown() {
			m.Host = types.StringNull()
		}
		for _, v := range []*types.Int64{&m.Port, &m.PooledPort, &m.ReadOnlyPort} {
			if v.IsUnknown() {
				*v = types.Int64Null()
			}
		}
	default:
		diags.AddError("Couldn't read how to connect to database "+id, err.Error())
	}
	return true, diags
}

// databaseIn is the database a connection string names (app in
// mysql://user@host:3306/app?ssl-mode=REQUIRED), or "" when there is none.
func databaseIn(connectionString *string) string {
	if connectionString == nil {
		return ""
	}
	u, err := url.Parse(*connectionString)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

// sizeGB is the storage a database has now: its volume, or what the plan includes.
func sizeGB(inst *client.Instance) int64 {
	if inst.DBStorageLimitMb != nil && *inst.DBStorageLimitMb > 0 {
		return wholeGB(*inst.DBStorageLimitMb)
	}
	if inst.PricingTier.StorageMb != nil {
		return wholeGB(*inst.PricingTier.StorageMb)
	}
	return 0
}

// withoutUnknowns is the model with unknown computed values as null, so it can be
// saved before they are known.
func withoutUnknowns(m databaseModel) databaseModel { return fillUnknowns(m, databaseModel{}) }

// fillUnknowns is the model with unknown computed values taken from known, where the
// zero model stands for null.
func fillUnknowns(m, known databaseModel) databaseModel {
	str := func(v *types.String, k types.String) {
		if v.IsUnknown() {
			*v = k
		}
	}
	num := func(v *types.Int64, k types.Int64) {
		if v.IsUnknown() {
			*v = k
		}
	}
	str(&m.Version, known.Version)
	str(&m.Engine, known.Engine)
	str(&m.EngineVersion, known.EngineVersion)
	str(&m.Status, known.Status)
	str(&m.Host, known.Host)
	str(&m.DatabaseName, known.DatabaseName)
	num(&m.StorageSizeGB, known.StorageSizeGB)
	num(&m.Port, known.Port)
	num(&m.PooledPort, known.PooledPort)
	num(&m.ReadOnlyPort, known.ReadOnlyPort)
	num(&m.AutoGrowLimitGB, known.AutoGrowLimitGB)
	if m.AutoGrow.IsUnknown() {
		m.AutoGrow = known.AutoGrow
	}
	if m.DeletionProtection.IsUnknown() {
		m.DeletionProtection = known.DeletionProtection
	}
	return m
}
