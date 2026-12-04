package provider

import (
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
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
