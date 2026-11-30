package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

var factories = map[string]func() (tfprotov6.ProviderServer, error){
	"zektor": providerserver.NewProtocol6WithError(New("test")()),
}

func providerBlock(f *fakeAPI) string {
	return fmt.Sprintf(`
provider "zektor" {
  api_url = %q
  token   = %q
}
`, f.server.URL, fakeToken)
}

type dbConfig struct {
	Name, Plan, Region, Version string
	StorageGB                   int
	HA                          bool
}

func fullConfig(f *fakeAPI, c dbConfig) string {
	storage := ""
	if c.StorageGB > 0 {
		storage = fmt.Sprintf("storage_gb = %d", c.StorageGB)
	}
	return providerBlock(f) + fmt.Sprintf(`
data "zektor_plans" "all" {}
data "zektor_regions" "all" {}

resource "zektor_database" "main" {
  name               = %q
  plan               = %q
  region             = %q
  version            = %q
  high_availability  = %t
  %s
  auto_grow          = true
  auto_grow_limit_gb = 100
}

resource "zektor_role" "app" {
  database_id = zektor_database.main.id
  name        = "app"
  attributes  = ["pg_read_all_data", "pg_write_all_data"]
}

resource "zektor_ip_rule" "office" {
  database_id = zektor_database.main.id
  cidr        = "203.0.113.7"
  description = "office"
}

resource "zektor_ip_rule" "ci" {
  database_id = zektor_database.main.id
  role_id     = zektor_role.app.id
  cidr        = "198.51.100.77/24"
}
`, c.Name, c.Plan, c.Region, c.Version, c.HA, storage)
}

func TestLifecycle(t *testing.T) {
	f := newFakeAPI(t)
	base := dbConfig{Name: "orders", Plan: "AKPG-5", Region: "fsn1", Version: "17", StorageGB: 10}
	updated := base
	updated.Name, updated.Plan, updated.StorageGB = "orders-prod", "akpg-10", 20

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if i, r, ip := f.live(); i+r+ip != 0 {
				return fmt.Errorf("left behind: %d databases, %d roles, %d IP rules", i, r, ip)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: fullConfig(f, base),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.main", "name", "orders"),
					resource.TestCheckResourceAttr("zektor_database.main", "region", "fsn1"),
					resource.TestCheckResourceAttr("zektor_database.main", "version", "17"),
					resource.TestCheckResourceAttr("zektor_database.main", "engine_version", "17.6"),
					resource.TestCheckResourceAttr("zektor_database.main", "storage_size_gb", "10"),
					resource.TestCheckResourceAttr("zektor_database.main", "auto_grow", "true"),
					resource.TestCheckResourceAttr("zektor_database.main", "auto_grow_limit_gb", "100"),
					resource.TestCheckResourceAttr("zektor_database.main", "status", "active"),
					resource.TestCheckResourceAttr("zektor_database.main", "host", "eu-edge.zektor.io"),
					resource.TestCheckResourceAttr("zektor_database.main", "port", "5432"),
					resource.TestCheckResourceAttr("zektor_database.main", "pooled_port", "6432"),
					resource.TestCheckResourceAttr("zektor_database.main", "database_name", "postgres"),
					resource.TestCheckResourceAttr("zektor_database.main", "high_availability", "false"),
					resource.TestMatchResourceAttr("zektor_role.app", "username", regexp.MustCompile(`^app\.zk\d+$`)),
					resource.TestMatchResourceAttr("zektor_role.app", "password", regexp.MustCompile(`^pw-\d+$`)),
					resource.TestMatchResourceAttr("zektor_role.app", "connection_string", regexp.MustCompile(`^postgresql://app\.zk\d+:pw-\d+@`)),
					resource.TestCheckResourceAttr("zektor_role.app", "attributes.#", "2"),
					resource.TestCheckResourceAttr("zektor_role.app", "superuser", "false"),
					// Kept as written, though the API stores 203.0.113.7/32 and 198.51.100.0/24.
					resource.TestCheckResourceAttr("zektor_ip_rule.office", "cidr", "203.0.113.7"),
					resource.TestCheckResourceAttr("zektor_ip_rule.ci", "cidr", "198.51.100.77/24"),
					resource.TestCheckResourceAttrPair("zektor_ip_rule.ci", "role_id", "zektor_role.app", "id"),
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.#", "3"),
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.0.name", "AKPG-5"),
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.0.versions.#", "3"),
					resource.TestCheckResourceAttr("data.zektor_regions.all", "regions.#", "2"),
					resource.TestCheckResourceAttr("data.zektor_regions.all", "regions.0.name", "fsn1"),
				),
			},
			// Rename, a bigger plan (written in lower case) and more storage, in place.
			{
				Config: fullConfig(f, updated),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("zektor_database.main", plancheck.ResourceActionUpdate),
					plancheck.ExpectResourceAction("zektor_role.app", plancheck.ResourceActionNoop),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.main", "name", "orders-prod"),
					resource.TestCheckResourceAttr("zektor_database.main", "plan", "akpg-10"),
					resource.TestCheckResourceAttr("zektor_database.main", "storage_size_gb", "20"),
					func(*terraform.State) error {
						if len(f.scales) != 1 || f.scales[0]["upScale"] != true {
							return fmt.Errorf("expected one scale up, got %v", f.scales)
						}
						if len(f.grows) != 2 || f.grows[1] != 20 {
							return fmt.Errorf("expected grows to 10 then 20 GB, got %v", f.grows)
						}
						return nil
					},
				),
			},
			// Automatic growth took it past storage_gb: nothing to do.
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.StorageMb = 30 * 1024
					}
				}),
				Config:   fullConfig(f, updated),
				PlanOnly: true,
			},
			// Never replaced: region, version and high availability are refused, not recreated.
			{
				Config:      fullConfig(f, dbConfig{Name: "orders-prod", Plan: "AKPG-10", Region: "hel1", Version: "17", StorageGB: 20}),
				ExpectError: regexp.MustCompile(`Can't change region`),
			},
			{
				Config:      fullConfig(f, dbConfig{Name: "orders-prod", Plan: "AKPG-10", Region: "fsn1", Version: "18", StorageGB: 20}),
				ExpectError: regexp.MustCompile(`Can't change version`),
			},
			{
				Config:      fullConfig(f, dbConfig{Name: "orders-prod", Plan: "AKPG-10", Region: "fsn1", Version: "17", StorageGB: 20, HA: true}),
				ExpectError: regexp.MustCompile(`Can't change high_availability`),
			},
			// Storage never shrinks.
			{
				Config:      fullConfig(f, dbConfig{Name: "orders-prod", Plan: "AKPG-10", Region: "fsn1", Version: "17", StorageGB: 25}),
				ExpectError: regexp.MustCompile(`Storage never shrinks`),
			},
			// Upgraded in the dashboard: the plan says so instead of replacing the database.
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.ImageID = 13
					}
				}),
				Config:      fullConfig(f, updated),
				ExpectError: regexp.MustCompile(`(?s)Can't change version.*Settings → Version`),
			},
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.ImageID = 12
					}
				}),
				Config:   fullConfig(f, updated),
				PlanOnly: true,
			},
			// Import, compared with a refreshed state (plan-only steps don't save one).
			{
				RefreshState: true,
				Check:        resource.TestCheckResourceAttr("zektor_database.main", "storage_size_gb", "30"),
			},
			{
				ResourceName:            "zektor_database.main",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"storage_gb", "plan"},
			},
			{
				ResourceName:            "zektor_role.app",
				ImportState:             true,
				ImportStateIdFunc:       childID("zektor_role.app"),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"password", "connection_string"},
			},
			{
				ResourceName:            "zektor_ip_rule.office",
				ImportState:             true,
				ImportStateIdFunc:       childID("zektor_ip_rule.office"),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"cidr"},
			},
			// Deleted outside Terraform: planned again rather than an error.
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.Deleted = true
					}
				}),
				Config:             fullConfig(f, updated),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.Deleted = false
					}
				}),
				Config:   fullConfig(f, updated),
				PlanOnly: true,
			},
		},
	})
}

func childID(name string) resource.ImportStateIdFunc {
	return func(s *terraform.State) (string, error) {
		rs, ok := s.RootModule().Resources[name]
		if !ok {
			return "", fmt.Errorf("%s not in state", name)
		}
		return rs.Primary.Attributes["database_id"] + "/" + rs.Primary.ID, nil
	}
}

func TestHighAvailabilityAndDefaults(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: providerBlock(f) + `
resource "zektor_database" "ha" {
  name              = "ha"
  plan              = "AKPG-80"
  region            = "fsn1"
  high_availability = true
}

resource "zektor_role" "admin" {
  database_id = zektor_database.ha.id
  name        = "admin"
  superuser   = true
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("zektor_database.ha", "high_availability", "true"),
				resource.TestCheckResourceAttr("zektor_database.ha", "version", "18"),
				resource.TestCheckResourceAttr("zektor_database.ha", "engine_version", "18.1"),
				resource.TestCheckResourceAttr("zektor_database.ha", "storage_size_gb", "10"),
				resource.TestCheckNoResourceAttr("zektor_database.ha", "storage_gb"),
				resource.TestCheckResourceAttr("zektor_role.admin", "superuser", "true"),
				resource.TestCheckResourceAttr("zektor_role.admin", "attributes.#", "0"),
			),
		}},
	})
}

func TestValidation(t *testing.T) {
	f := newFakeAPI(t)
	cases := map[string]struct{ config, err string }{
		"unknown plan": {`resource "zektor_database" "x" {
  name = "x"
  plan = "AKPG-7"
  region = "fsn1"
}`, `no database plan "AKPG-7"`},
		"cache plan": {`resource "zektor_database" "x" {
  name = "x"
  plan = "AKVK-1"
  region = "fsn1"
}`, `no database plan "AKVK-1"`},
		"unknown region": {`resource "zektor_database" "x" {
  name = "x"
  plan = "AKPG-5"
  region = "nbg1"
}`, `can't be created in "nbg1"`},
		"version not offered": {`resource "zektor_database" "x" {
  name = "x"
  plan = "AKPG-5"
  region = "fsn1"
  version = "15"
}`, `can't run PostgreSQL 15`},
		"bad cidr": {`resource "zektor_ip_rule" "x" {
  database_id = "1"
  cidr = "203.0.113.300"
}`, `not an IP address or CIDR range`},
		"bad role name": {`resource "zektor_role" "x" {
  database_id = "1"
  name = "1app"
}`, `must start with a letter`},
		"bad attribute": {`resource "zektor_role" "x" {
  database_id = "1"
  name = "app"
  attributes = ["pg_superuser"]
}`, `pg_superuser`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps:                    []resource.TestStep{{Config: providerBlock(f) + c.config, ExpectError: regexp.MustCompile(regexp.QuoteMeta(c.err))}},
			})
		})
	}
}

// A database whose creation fails stays in the state, tainted, so it is deleted
// rather than left running and billed.
func TestFailedCreateIsKept(t *testing.T) {
	f := newFakeAPI(t)
	f.failActions = "No server has room in fsn1 right now."
	config := providerBlock(f) + `
resource "zektor_database" "x" {
  name   = "x"
  plan   = "AKPG-5"
  region = "fsn1"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if i, _, _ := f.live(); i != 0 {
				return fmt.Errorf("the failed database was left behind")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: config, ExpectError: regexp.MustCompile(`(?s)Creating the database failed.*No server has room in fsn1`)},
			{
				PreConfig: f.with(func() { f.failActions = "" }),
				Config:    config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("zektor_database.x", plancheck.ResourceActionDestroyBeforeCreate),
				}},
			},
		},
	})
}
