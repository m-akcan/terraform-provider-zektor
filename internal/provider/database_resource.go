package provider

import (
	"context"
	"errors"
	"fmt"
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

func NewDatabaseResource() resource.Resource { return &databaseResource{} }

type databaseResource struct{ client *client.Client }

type databaseModel struct {
	ID               types.String `tfsdk:"id"`
	Name             types.String `tfsdk:"name"`
	Plan             types.String `tfsdk:"plan"`
	Region           types.String `tfsdk:"region"`
	Version          types.String `tfsdk:"version"`
	HighAvailability types.Bool   `tfsdk:"high_availability"`
	StorageGB        types.Int64  `tfsdk:"storage_gb"`
	AutoGrow         types.Bool   `tfsdk:"auto_grow"`
	AutoGrowLimitGB  types.Int64  `tfsdk:"auto_grow_limit_gb"`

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
		MarkdownDescription: "A managed PostgreSQL database.\n\n" +
			"Terraform never replaces a database: `region`, `version` and `high_availability` can't be changed once it exists, " +
			"and a plan that would change them stops with an error instead of deleting your data. " +
			"The one exception is a database whose creation failed: it never held data, so the next apply replaces it. " +
			"If Terraform stops waiting for a new database (Ctrl-C, or after 45 minutes), the database stays in the state " +
			"and the next apply finishes setting it up. " +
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
				MarkdownDescription: "Plan name, such as `AKPG-10`; see the `zektor_plans` data source. Changing it moves the database to the new plan " +
					"(a short restart).",
				Required: true,
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region code: `fsn1` (Germany) or `hel1` (Finland); see the `zektor_regions` data source. Can't be changed after creation.",
				Required:            true,
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z]+[0-9]+$`),
					"must be a region code in lower case, such as fsn1")},
			},
			"version": schema.StringAttribute{
				MarkdownDescription: "PostgreSQL major version, such as `18` (or a full one, such as `18.1`, to create it on that release). " +
					"Defaults to the plan's default. The major version can't be changed by Terraform: upgrade in the dashboard under " +
					"Settings → Version, then set the new version here.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: keep,
			},
			"high_availability": schema.BoolAttribute{
				MarkdownDescription: "Run three copies on separate servers with automatic failover. Every copy is billed. Can't be changed after creation.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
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
			"engine_version": schema.StringAttribute{
				MarkdownDescription: "Full PostgreSQL version running, such as `18.1`.",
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
				MarkdownDescription: "Port for direct connections.",
				Computed:            true,
				PlanModifiers:       keepInt,
			},
			"pooled_port": schema.Int64Attribute{
				MarkdownDescription: "Port for pooled connections (PgBouncer, transaction mode), when the database has one.",
				Computed:            true,
				PlanModifiers:       keepInt,
			},
			"read_only_port": schema.Int64Attribute{
				MarkdownDescription: "Port for read-only connections to the standbys. High availability only.",
				Computed:            true,
				PlanModifiers:       keepInt,
			},
			"database_name": schema.StringAttribute{
				MarkdownDescription: "Name of the PostgreSQL database to connect to.",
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
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return // create or destroy
	}
	var state, plan, config databaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if r.failedCreation(ctx, state, resp) {
		return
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
		fixed("version", majorVersion(config.Version.ValueString()), majorVersion(state.Version.ValueString()),
			"Upgrade in the dashboard under Settings → Version (a backup is taken before and after), then set the version here to match.")
	}
	if !plan.HighAvailability.IsUnknown() && !state.HighAvailability.IsNull() {
		fixed("high_availability", strconv.FormatBool(plan.HighAvailability.ValueBool()), strconv.FormatBool(state.HighAvailability.ValueBool()),
			"Create a new database with the setting you want and move your data.")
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

// failedCreation replaces a database whose creation failed after Terraform stopped
// waiting for it, as it would have had it seen the failure: it never held data. Only
// a failed creation leaves a failureMessage; a database that ran and then went into
// error (a failed move, say) holds data and is left alone, with a warning.
func (r *databaseResource) failedCreation(ctx context.Context, state databaseModel, resp *resource.ModifyPlanResponse) bool {
	// A host is known once the database was active: then it may hold data, whatever
	// the API says about its creation.
	if state.Status.ValueString() != "error" || !state.Host.IsNull() || r.client == nil {
		return false
	}
	id := state.ID.ValueString()
	inst, err := r.client.GetInstance(ctx, id)
	if err != nil || inst.Status != "error" {
		return false
	}
	if inst.FailureMessage == nil {
		resp.Diagnostics.AddWarning("Database "+id+" is in error",
			"Terraform can't repair it and leaves it as it is. Contact Zektor support.")
		return false
	}
	resp.Diagnostics.AddWarning("Database "+id+" failed to be created",
		failureMessage(inst)+"\n\nIt never held data, so Terraform replaces it.")
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("status"), types.StringUnknown())...)
	resp.RequiresReplace = append(resp.RequiresReplace, path.Root("status"))
	return true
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

	started := time.Now()
	created, err := r.client.CreateInstance(ctx, body)
	var lost *client.Instance
	if err != nil {
		if client.AnswerLost(err) {
			lost = r.findCreated(ctx, body.Name, started)
		}
		if lost == nil {
			resp.Diagnostics.AddError("Couldn't create the database", err.Error()+r.mayExist(err, body.Name))
			return
		}
		created = &client.CreateInstanceResponse{InstanceID: lost.ID}
	}
	id := strconv.FormatInt(created.InstanceID, 10)

	// On record before waiting: if creating fails or Terraform is stopped, the
	// database is in the state rather than billed and forgotten.
	plan.ID = types.StringValue(id)
	resp.Diagnostics.Append(resp.State.Set(ctx, withoutUnknowns(plan))...)

	wait := func() error { return r.client.WaitForAction(ctx, created.ActionID, "Creating database "+id) }
	if lost != nil {
		wait = func() error { return r.waitCreated(ctx, id) }
	}
	if err := wait(); err != nil {
		if !r.createdAnyway(ctx, id, err, &resp.Diagnostics) {
			return
		}
	}

	// The database exists and works from here on. Anything that goes wrong now is a
	// warning: as an error it would taint the database and the next apply would
	// delete it. What wasn't done shows up as a difference, and the next apply retries.
	planned := plan
	storageDiags := r.applyStorage(ctx, id, plan, databaseModel{})
	_, readDiags := r.read(ctx, &plan, locations)
	if readDiags.HasError() {
		plan = withoutUnknowns(planned)
	}
	if storageDiags.HasError() {
		// Recorded as asked for, so the apply is consistent; the next refresh shows what it is.
		if !planned.AutoGrow.IsUnknown() {
			plan.AutoGrow = planned.AutoGrow
		}
		if !planned.AutoGrowLimitGB.IsUnknown() {
			plan.AutoGrowLimitGB = planned.AutoGrowLimitGB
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

// createdAnyway decides what an unfinished wait for a new database means. Only a
// creation that failed is an error, which taints the database so the next apply
// replaces it. When the outcome is open (Terraform was stopped, or the progress
// can't be read), the database may well be fine: it stays in the state untainted,
// with a warning, and the next apply finishes setting it up. Should its creation
// turn out to have failed, ModifyPlan replaces it then. True means it is active
// and the apply can go on.
func (r *databaseResource) createdAnyway(ctx context.Context, id string, waitErr error, diags *diag.Diagnostics) bool {
	var failed *client.ActionFailedError
	if errors.As(waitErr, &failed) {
		diags.AddError("Creating the database failed", waitErr.Error())
		return false
	}
	stopped := ctx.Err() != nil
	if stopped {
		// One last look, which the stopped wait can't give.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}
	inst, err := r.client.GetInstance(ctx, id)
	switch {
	case err == nil && inst.Status == "error":
		diags.AddError("Creating the database failed", "Database "+id+" is in error: "+failureMessage(inst))
		return false
	case err == nil && inst.Status == "active" && !stopped:
		return true
	}
	diags.AddWarning("Database "+id+" isn't ready yet",
		waitErr.Error()+"\n\nIt is kept in the state. Run terraform apply again once it is active to finish setting it up.")
	return false
}

// mayExist is what the error about a create whose answer was lost adds: the
// database may exist anyway.
func (r *databaseResource) mayExist(err error, name string) string {
	if !client.AnswerLost(err) {
		return ""
	}
	return fmt.Sprintf("\n\nThe API may have created it anyway, and it would be billed. Look for a database named %q in the dashboard. "+
		"If it is there, import it with terraform import <resource address> <its id>, or delete it.", name)
}

// findCreated is the database a create whose answer was lost made: the only one
// with that name, creating or active, created since started (with a few minutes for
// clocks apart), or nil.
func (r *databaseResource) findCreated(ctx context.Context, name string, started time.Time) *client.Instance {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	var list []client.Instance
	if err := r.client.Retry(ctx, func() (err error) {
		list, err = r.client.ListInstances(ctx)
		return err
	}); err != nil {
		return nil
	}
	var found *client.Instance
	for i := range list {
		created, ok := list[i].Created()
		if list[i].Name != name || list[i].IsBranch || !isPostgres(list[i].PricingTier) || !ok || created.Before(started.Add(-5*time.Minute)) ||
			(list[i].Status != "creating" && list[i].Status != "active") {
			continue
		}
		if found != nil {
			return nil // two: can't tell which
		}
		found = &list[i]
	}
	return found
}

// waitCreated waits for a database whose creation can't be followed by its action,
// as WaitForAction would: nil once it is active, *client.ActionFailedError in error.
func (r *databaseResource) waitCreated(ctx context.Context, id string) error {
	what := "Creating database " + id
	for {
		var inst *client.Instance
		err := r.client.Retry(ctx, func() (err error) {
			inst, err = r.client.GetInstance(ctx, id)
			return err
		})
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("%s is still running: %w. Check it in the dashboard", what, ctx.Err())
		case err != nil:
			return fmt.Errorf("%s was accepted, but its progress couldn't be read: %w", what, err)
		case inst.Status == "active":
			return nil
		case inst.Status == "error":
			return &client.ActionFailedError{What: what, Reason: failureMessage(inst)}
		}
		select {
		case <-ctx.Done():
		case <-time.After(r.client.PollInterval):
		}
	}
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
		if current.PricingTier.ID != target.ID {
			// Up or down by price, as the dashboard decides it.
			actionID, err := r.client.ScaleInstance(ctx, id, target.ID, target.MonthlyPriceEur > current.PricingTier.MonthlyPriceEur)
			if err != nil {
				resp.Diagnostics.AddError("Couldn't change the plan", err.Error())
				return
			}
			if err := r.client.WaitForAction(ctx, actionID, "Moving database "+id+" to "+target.Name); err != nil {
				resp.Diagnostics.AddError("Changing the plan failed", err.Error())
				return
			}
		}
	}

	resp.Diagnostics.Append(r.applyStorage(ctx, id, plan, state)...)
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
	if v := majorVersion(state.Version.ValueString()); v != "" && majorVersion(plan.Version.ValueString()) != v {
		attrs = append(attrs, "version")
	}
	if !state.HighAvailability.IsNull() && !plan.HighAvailability.Equal(state.HighAvailability) {
		attrs = append(attrs, "high_availability")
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
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	// The backend marks a database deleting before it answers DELETE and tears it down
	// in the background, which takes minutes. One already deleting is done, and
	// sending DELETE again would only start a second teardown.
	var inst *client.Instance
	err := r.client.Retry(ctx, func() (err error) {
		inst, err = r.client.GetInstance(ctx, id)
		return err
	})
	if client.IsNotFound(err) || (err == nil && inst.Status == "deleting") {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Couldn't delete database "+id, err.Error())
		return
	}
	if err := r.client.DeleteInstance(ctx, id); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Couldn't delete database "+id, err.Error())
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
			if err := r.client.WaitForAction(ctx, actionID, fmt.Sprintf("Growing database %s to %d GB", id, want)); err != nil {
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

// read fills the model from the API, and reports false when the database is gone or
// being deleted, which can't be stopped.
// storage_gb is what the configuration asked for and is left alone; storage_size_gb
// is what the database has.
func (r *databaseResource) read(ctx context.Context, m *databaseModel, locations []client.Location) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	id := m.ID.ValueString()

	inst, err := r.client.GetInstance(ctx, id)
	if client.IsNotFound(err) || (err == nil && inst.Status == "deleting") {
		return false, diags
	}
	if err != nil {
		diags.AddError("Couldn't read database "+id, err.Error())
		return true, diags
	}
	if inst.PricingTier.Product != "" && !isPostgres(inst.PricingTier) {
		diags.AddError("Not a database", fmt.Sprintf("Instance %s runs %s, not PostgreSQL.", id, inst.PricingTier.Product))
		return true, diags
	}
	if _, known := regionByCity[strings.ToLower(inst.Location)]; locations == nil && !known {
		// The list asks the hosting provider, so only a city not known here needs it.
		// Without it the city still maps to something.
		locations, _ = r.client.ListLocations(ctx)
	}

	m.Name = types.StringValue(inst.Name)
	// The plan stays as written while it names the same plan (akpg-10 for AKPG-10).
	if m.Plan.IsNull() || m.Plan.IsUnknown() || !strings.EqualFold(m.Plan.ValueString(), inst.PricingTier.Name) {
		m.Plan = types.StringValue(inst.PricingTier.Name)
	}
	m.Region = types.StringValue(regionOf(inst.Location, locations))
	m.HighAvailability = types.BoolValue(inst.Copies > 1)
	m.Status = types.StringValue(inst.Status)
	m.StorageSizeGB = types.Int64Value(sizeGB(inst))
	m.AutoGrow = types.BoolValue(inst.EnableAutoScale)
	m.AutoGrowLimitGB = types.Int64Value(inst.AutoScalingLimitGb)
	m.DatabaseName = types.StringValue("postgres")
	if inst.DBName != nil && *inst.DBName != "" {
		m.DatabaseName = types.StringValue(*inst.DBName)
	}

	engine := ""
	if inst.DockerImage != nil {
		engine = imageVersion(inst.DockerImage.Version)
	}
	m.EngineVersion = types.StringValue(engine)
	// The version stays as written (17, or 17.6 after a minor update) while the major is the same.
	if m.Version.IsNull() || m.Version.IsUnknown() || majorVersion(m.Version.ValueString()) != majorVersion(engine) {
		m.Version = types.StringValue(majorVersion(engine))
	}

	conn, err := r.client.GetConnection(ctx, id)
	switch {
	case err == nil:
		m.Host = types.StringValue(conn.Host)
		m.Port = types.Int64Value(conn.Port)
		m.PooledPort = types.Int64PointerValue(conn.PooledPort)
		m.ReadOnlyPort = types.Int64PointerValue(conn.ReadOnlyPort)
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
	return m
}
