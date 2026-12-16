package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// A database created by v0.2.0 has no engine in its state. The first update with
// refresh off must plan it as postgres, not keep the stored null that the read after
// the update then contradicts. Downloads v0.2.0 from the Terraform Registry.
func TestUpgradeFromV020WithoutRefresh(t *testing.T) {
	f := newFakeAPI(t)
	config := func(name string) string {
		return providerBlock(f) + `
resource "zektor_database" "x" {
  name   = "` + name + `"
  plan   = "AKPG-5"
  region = "fsn1"
}
`
	}
	resource.UnitTest(t, resource.TestCase{
		AdditionalCLIOptions: &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{
				ExternalProviders: map[string]resource.ExternalProvider{"zektor": {Source: "m-akcan/zektor", VersionConstraint: "0.2.0"}},
				Config:            config("orders"),
				Check:             resource.TestCheckNoResourceAttr("zektor_database.x", "engine"),
			},
			{
				ProtoV6ProviderFactories: factories,
				Config:                   config("orders-renamed"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("zektor_database.x", plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue("zektor_database.x", tfjsonpath.New("engine"), knownvalue.StringExact("postgres")),
				}},
				Check: resource.TestCheckResourceAttr("zektor_database.x", "engine", "postgres"),
			},
		},
	})
}
