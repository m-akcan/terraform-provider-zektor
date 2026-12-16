package provider

import (
	"context"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

var (
	_ datasource.DataSourceWithConfigure = (*plansDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*regionsDataSource)(nil)
)

// ---- zektor_plans ----

func NewPlansDataSource() datasource.DataSource { return &plansDataSource{} }

type plansDataSource struct{ client *client.Client }

type planModel struct {
	Name            types.String  `tfsdk:"name"`
	Engine          types.String  `tfsdk:"engine"`
	MonthlyPriceEur types.Float64 `tfsdk:"monthly_price_eur"`
	MemoryMB        types.Int64   `tfsdk:"memory_mb"`
	VCPU            types.Float64 `tfsdk:"vcpu"`
	StorageGB       types.Int64   `tfsdk:"storage_gb"`
	Versions        types.List    `tfsdk:"versions"`
}

type plansModel struct {
	Engine types.String `tfsdk:"engine"`
	Plans  []planModel  `tfsdk:"plans"`
}

func (d *plansDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_plans"
}

func (d *plansDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The plans a database can be created on or moved to: PostgreSQL (`AKPG-*`) and MariaDB (`AKMD-*`) " +
			"plans, or one engine's with `engine`. Cheapest first; plans of the same price PostgreSQL first, then by name. " +
			"MariaDB plans are listed only to accounts MariaDB is open to.",
		Attributes: map[string]schema.Attribute{
			"engine": schema.StringAttribute{
				MarkdownDescription: "List only this engine's plans: `postgres` or `mariadb`. Leave it out for both.",
				Optional:            true,
				Validators:          []validator.String{stringvalidator.OneOf(enginePostgres, engineMariaDB)},
			},
			"plans": schema.ListNestedAttribute{
				Computed: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name":              schema.StringAttribute{Computed: true, MarkdownDescription: "Plan name, for `zektor_database.plan`."},
						"engine":            schema.StringAttribute{Computed: true, MarkdownDescription: "Database engine the plan runs: `postgres` or `mariadb`."},
						"monthly_price_eur": schema.Float64Attribute{Computed: true, MarkdownDescription: "Net price per month, per copy."},
						"memory_mb":         schema.Int64Attribute{Computed: true, MarkdownDescription: "Memory in MB."},
						"vcpu":              schema.Float64Attribute{Computed: true, MarkdownDescription: "Virtual CPUs."},
						"storage_gb":        schema.Int64Attribute{Computed: true, MarkdownDescription: "Storage included, in GB."},
						"versions": schema.ListAttribute{
							Computed: true, ElementType: types.StringType,
							MarkdownDescription: "Engine versions the plan can run, such as `18.1` (PostgreSQL) or `12.3.3` (MariaDB).",
						},
					},
				},
			},
		},
	}
}

func (d *plansDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureClient(req.ProviderData, &resp.Diagnostics)
}

func (d *plansDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	if notConfigured(d.client, &resp.Diagnostics) {
		return
	}
	var cfg plansModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tiers, err := d.client.ListPlans(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Couldn't read the plans", err.Error())
		return
	}
	// The API's order isn't stable, and plans of two engines share prices: picking the
	// first plan that fits must not land on another engine's from one run to the next.
	sort.SliceStable(tiers, func(i, j int) bool {
		a, b := tiers[i], tiers[j]
		if a.MonthlyPriceEur != b.MonthlyPriceEur {
			return a.MonthlyPriceEur < b.MonthlyPriceEur
		}
		if ea, eb := engineOf(a), engineOf(b); ea != eb {
			return ea == enginePostgres
		}
		return a.Name < b.Name
	})

	out := plansModel{Engine: cfg.Engine, Plans: []planModel{}}
	for _, t := range tiers {
		if !isDatabase(t) || (!cfg.Engine.IsNull() && engineOf(t) != cfg.Engine.ValueString()) {
			continue
		}
		versions := []string{}
		for _, image := range t.DockerImages {
			versions = append(versions, imageVersion(image.Version))
		}
		sort.Slice(versions, func(i, j int) bool { return versionLess(versions[i], versions[j]) })
		list, diags := types.ListValueFrom(ctx, types.StringType, versions)
		resp.Diagnostics.Append(diags...)

		p := planModel{
			Name:            types.StringValue(t.Name),
			Engine:          types.StringValue(engineOf(t)),
			MonthlyPriceEur: types.Float64Value(t.MonthlyPriceEur),
			MemoryMB:        types.Int64PointerValue(t.MemoryMb),
			VCPU:            types.Float64PointerValue(t.VCPUAllocation),
			StorageGB:       types.Int64Null(),
			Versions:        list,
		}
		if t.StorageMb != nil {
			p.StorageGB = types.Int64Value(wholeGB(*t.StorageMb))
		}
		out.Plans = append(out.Plans, p)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, out)...)
}

// ---- zektor_regions ----

func NewRegionsDataSource() datasource.DataSource { return &regionsDataSource{} }

type regionsDataSource struct{ client *client.Client }

type regionModel struct {
	Name      types.String `tfsdk:"name"`
	Country   types.String `tfsdk:"country"`
	City      types.String `tfsdk:"city"`
	Available types.Bool   `tfsdk:"available"`
}

type regionsModel struct {
	Regions []regionModel `tfsdk:"regions"`
}

func (d *regionsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_regions"
}

func (d *regionsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The regions a database can be created in.",
		Attributes: map[string]schema.Attribute{
			"regions": schema.ListNestedAttribute{
				Computed: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name":      schema.StringAttribute{Computed: true, MarkdownDescription: "Region code, for `zektor_database.region`: `fsn1` or `hel1`."},
						"country":   schema.StringAttribute{Computed: true, MarkdownDescription: "Country code, such as `DE`."},
						"city":      schema.StringAttribute{Computed: true, MarkdownDescription: "City of the data centre."},
						"available": schema.BoolAttribute{Computed: true, MarkdownDescription: "False while there is no capacity: creating a database there is refused."},
					},
				},
			},
		},
	}
}

func (d *regionsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureClient(req.ProviderData, &resp.Diagnostics)
}

func (d *regionsDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	if notConfigured(d.client, &resp.Diagnostics) {
		return
	}
	locations, err := d.client.ListLocations(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Couldn't read the regions", err.Error())
		return
	}
	out := regionsModel{Regions: []regionModel{}}
	for _, l := range locations {
		out.Regions = append(out.Regions, regionModel{
			Name:      types.StringValue(l.Name),
			Country:   types.StringValue(l.Country),
			City:      types.StringValue(l.City),
			Available: types.BoolValue(l.RentingAvailable),
		})
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, out)...)
}
