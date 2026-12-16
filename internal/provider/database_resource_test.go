package provider

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

// R7: Update refuses what would need a new database, but like ModifyPlan not a value
// the state doesn't have yet.
func TestUnchangeable(t *testing.T) {
	state := databaseModel{Region: types.StringValue("fsn1"), Version: types.StringValue("17"), HighAvailability: types.BoolValue(false)}
	plan := databaseModel{Region: types.StringValue("fsn1"), Version: types.StringValue("17.6"), HighAvailability: types.BoolValue(false)}
	if got := unchangeable(plan, state); len(got) != 0 {
		t.Fatalf("same database: got %v", got)
	}

	changed := databaseModel{Region: types.StringValue("hel1"), Version: types.StringValue("18"), HighAvailability: types.BoolValue(true)}
	if got := unchangeable(changed, state); !slices.Equal(got, []string{"region", "version", "high_availability"}) {
		t.Fatalf("all changed: got %v", got)
	}

	empty := databaseModel{Region: types.StringValue(""), Version: types.StringNull(), HighAvailability: types.BoolNull()}
	if got := unchangeable(changed, empty); len(got) != 0 {
		t.Fatalf("empty state: got %v", got)
	}
}

// A MariaDB's plan is refused by the API, so Update refuses it too; the same plan in
// other letters isn't a change. PostgreSQL's plan changes in place.
func TestUnchangeableMariaDBPlan(t *testing.T) {
	state := databaseModel{Engine: types.StringValue("mariadb"), Plan: types.StringValue("AKMD-10"), Region: types.StringValue("fsn1"),
		Version: types.StringValue("12.3"), HighAvailability: types.BoolValue(false)}
	plan := state
	plan.Plan, plan.Version = types.StringValue("akmd-10"), types.StringValue("12.3.3")
	if got := unchangeable(plan, state); len(got) != 0 {
		t.Fatalf("same plan and major: got %v", got)
	}
	plan.Plan = types.StringValue("AKMD-20")
	if got := unchangeable(plan, state); !slices.Equal(got, []string{"plan"}) {
		t.Fatalf("MariaDB plan: got %v", got)
	}
	state.Engine = types.StringValue("postgres")
	if got := unchangeable(plan, state); slices.Contains(got, "plan") {
		t.Fatalf("PostgreSQL plan: got %v", got)
	}
}

// Only a refusal says a create did nothing; a rate limit gives no import hint.
func TestMayExist(t *testing.T) {
	for _, err := range []error{&client.Error{Status: 429}, &client.Error{Status: 400}, &client.Error{Status: 409}} {
		if got := mayExist(err, "xyz"); got != "" {
			t.Errorf("%d: got %q", err.(*client.Error).Status, got)
		}
	}
	for _, err := range []error{&client.Error{Status: 500}, &client.Error{Status: 502}, errors.New("connection reset")} {
		if got := mayExist(err, "xyz"); !strings.Contains(got, "terraform import") {
			t.Errorf("%v: got %q", err, got)
		}
	}
}

// A database in error gets a warning in the plan, and is not replaced.
func TestModifyPlanWarnsAboutError(t *testing.T) {
	ctx := context.Background()
	r := &databaseResource{}
	var schema resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &schema)
	empty := tftypes.NewValue(schema.Schema.Type().TerraformType(ctx), nil)

	m := databaseModel{ID: types.StringValue("7"), Name: types.StringValue("xyz"), Plan: types.StringValue("AKPG-5"),
		Region: types.StringValue("fsn1"), HighAvailability: types.BoolValue(false), Status: types.StringValue("error"),
		StorageSizeGB: types.Int64Value(5)}
	state := tfsdk.State{Schema: schema.Schema, Raw: empty}
	plan := tfsdk.Plan{Schema: schema.Schema, Raw: empty}
	var diags diag.Diagnostics
	diags.Append(state.Set(ctx, m)...)
	diags.Append(plan.Set(ctx, m)...)
	if diags.HasError() {
		t.Fatal(diags)
	}
	resp := resource.ModifyPlanResponse{Plan: plan}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{State: state, Plan: plan, Config: tfsdk.Config{Schema: schema.Schema, Raw: plan.Raw}}, &resp)

	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 1 ||
		!strings.Contains(resp.Diagnostics.Warnings()[0].Summary(), "is in error") || len(resp.RequiresReplace) != 0 {
		t.Fatalf("got %v, replace %v", resp.Diagnostics, resp.RequiresReplace)
	}
}
