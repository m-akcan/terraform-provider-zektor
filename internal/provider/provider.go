// Package provider is the Terraform provider for Zektor.io managed PostgreSQL and MariaDB.
package provider

import (
	"context"
	"os"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

var _ provider.Provider = (*zektorProvider)(nil)

// pollInterval, when set, replaces how often the client checks background work. Tests shorten it.
var pollInterval time.Duration

type zektorProvider struct {
	version string
}

type providerModel struct {
	Token  types.String `tfsdk:"token"`
	APIURL types.String `tfsdk:"api_url"`
}

// New returns the provider for the given release version.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &zektorProvider{version: version} }
}

func (p *zektorProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "zektor"
	resp.Version = p.version
}

func (p *zektorProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages [Zektor.io](https://zektor.io) PostgreSQL and MariaDB databases, their roles and IP rules.\n\n" +
			"Authenticate with an access token from **Settings → Access tokens** in the dashboard, " +
			"given as `token` or in the `ZEKTOR_TOKEN` environment variable.",
		Attributes: map[string]schema.Attribute{
			"token": schema.StringAttribute{
				MarkdownDescription: "Access token. Defaults to the `ZEKTOR_TOKEN` environment variable. " +
					"Creating databases needs the `instances:write` scope, deleting them `instances:delete`, and roles `roles:write`.",
				Optional:  true,
				Sensitive: true,
			},
			"api_url": schema.StringAttribute{
				MarkdownDescription: "API address. Defaults to `ZEKTOR_API_URL`, then `" + client.DefaultAPIURL + "`.",
				Optional:            true,
			},
		},
	}
}

func (p *zektorProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.Token.IsUnknown() || cfg.APIURL.IsUnknown() {
		// Known only after another resource is applied; nothing can be called yet.
		return
	}

	token := os.Getenv("ZEKTOR_TOKEN")
	if !cfg.Token.IsNull() {
		token = cfg.Token.ValueString()
	}
	apiURL := os.Getenv("ZEKTOR_API_URL")
	if !cfg.APIURL.IsNull() {
		apiURL = cfg.APIURL.ValueString()
	}
	if token == "" {
		resp.Diagnostics.AddAttributeError(path.Root("token"), "No Zektor access token",
			"Set `token` in the provider block or the ZEKTOR_TOKEN environment variable. "+
				"Create a token under Settings → Access tokens in the Zektor dashboard.")
		return
	}

	c := client.New(apiURL, token, "terraform-provider-zektor/"+p.version)
	if pollInterval > 0 {
		c.PollInterval = pollInterval
	}
	resp.ResourceData = c
	resp.DataSourceData = c
}

func (p *zektorProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewDatabaseResource,
		NewRoleResource,
		NewIPRuleResource,
	}
}

func (p *zektorProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewPlansDataSource,
		NewRegionsDataSource,
	}
}
