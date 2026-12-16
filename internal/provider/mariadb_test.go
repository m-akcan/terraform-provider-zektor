package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

type mariaDBDB struct {
	Plan, Version string
	StorageGB     int
	Extra         string // more resources, appended as written
}

func mariaDBConfig(f *fakeAPI, c mariaDBDB) string {
	version, storage := "", ""
	if c.Version != "" {
		version = fmt.Sprintf("version = %q", c.Version)
	}
	if c.StorageGB > 0 {
		storage = fmt.Sprintf("storage_gb = %d", c.StorageGB)
	}
	return providerBlock(f) + fmt.Sprintf(`
data "zektor_plans" "all" {}

data "zektor_plans" "mariadb" {
  engine = "mariadb"
}

resource "zektor_database" "main" {
  name   = "shop"
  plan   = %q
  region = "fsn1"
  %s
  %s
}

resource "zektor_role" "app" {
  database_id = zektor_database.main.id
  name        = "app"
}

resource "zektor_ip_rule" "office" {
  database_id = zektor_database.main.id
  cidr        = "203.0.113.7"
}
%s`, c.Plan, version, storage, c.Extra)
}

// A MariaDB database: the engine comes from the plan, it connects on 3306 to the app
// database, its users get a mysql:// URL that requires TLS, and what MariaDB doesn't
// have (a plan change, an upgrade, role attributes, per-user IP rules) stops the plan.
func TestMariaDB(t *testing.T) {
	f := newFakeAPI(t)
	base := mariaDBDB{Plan: "MD-10"}
	grown := mariaDBDB{Plan: "md-10", StorageGB: 10}
	noScale := func(*terraform.State) error {
		if len(f.scales) != 0 {
			return fmt.Errorf("expected no scale, got %v", f.scales)
		}
		return nil
	}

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
				Config: mariaDBConfig(f, base),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					// Known when planning: read from the plan, not after apply.
					plancheck.ExpectKnownValue("zektor_database.main", tfjsonpath.New("engine"), knownvalue.StringExact("mariadb")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.main", "engine", "mariadb"),
					resource.TestCheckResourceAttr("zektor_database.main", "version", "12.3"),
					resource.TestCheckResourceAttr("zektor_database.main", "engine_version", "12.3.3"),
					resource.TestCheckResourceAttr("zektor_database.main", "host", "eu-edge.zektor.io"),
					resource.TestCheckResourceAttr("zektor_database.main", "port", "3306"),
					resource.TestCheckNoResourceAttr("zektor_database.main", "pooled_port"),
					resource.TestCheckNoResourceAttr("zektor_database.main", "read_only_port"),
					resource.TestCheckResourceAttr("zektor_database.main", "database_name", "app"),
					resource.TestCheckResourceAttr("zektor_database.main", "high_availability", "false"),
					resource.TestCheckResourceAttr("zektor_database.main", "storage_size_gb", "5"),
					resource.TestCheckResourceAttr("zektor_role.app", "port", "3306"),
					resource.TestCheckResourceAttr("zektor_role.app", "attributes.#", "0"),
					resource.TestMatchResourceAttr("zektor_role.app", "username", regexp.MustCompile(`^\w+\.zk\d+$`)),
					resource.TestMatchResourceAttr("zektor_role.app", "connection_string",
						regexp.MustCompile(`^mysql://\w+\.zk\d+:pw-\d+@eu-edge\.zektor\.io:3306/app\?ssl-mode=REQUIRED$`)),
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.#", "5"),
					// AKPG-10 and MD-10 cost the same: PostgreSQL first, whatever the API's order.
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.1.name", "AKPG-10"),
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.2.name", "MD-10"),
					resource.TestCheckResourceAttr("data.zektor_plans.mariadb", "plans.#", "2"),
					resource.TestCheckResourceAttr("data.zektor_plans.mariadb", "plans.0.name", "MD-10"),
					resource.TestCheckResourceAttr("data.zektor_plans.mariadb", "plans.1.name", "MD-20"),
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.2.engine", "mariadb"),
					resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.2.versions.0", "12.3.3"),
				),
			},
			// Storage grows as a PostgreSQL database's does; the plan written in lower case is the same plan.
			{
				Config: mariaDBConfig(f, grown),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.main", "storage_size_gb", "10"),
					noScale,
				),
			},
			// The plan can't change: stopped while planning, before anything is sent.
			{
				Config:      mariaDBConfig(f, mariaDBDB{Plan: "MD-20", StorageGB: 10}),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Can't change plan.*MariaDB database's plan can't be changed yet`),
			},
			{
				Config:      mariaDBConfig(f, mariaDBDB{Plan: "AKPG-10", StorageGB: 10}),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Can't change plan`),
			},
			{
				Config:      mariaDBConfig(f, mariaDBDB{Plan: "MD-10", Version: "13.0", StorageGB: 10}),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Can't change version.*can't be upgraded yet`),
			},
			// A full version of the same major (12.3) is the same database: recorded, not refused.
			{
				Config: mariaDBConfig(f, mariaDBDB{Plan: "md-10", Version: "12.3.3", StorageGB: 10}),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.main", "version", "12.3.3"),
					noScale,
				),
			},
			{
				Config: mariaDBConfig(f, mariaDBDB{Plan: "md-10", StorageGB: 10, Extra: `
resource "zektor_role" "reporting" {
  database_id = zektor_database.main.id
  name        = "reporting"
  attributes  = ["pg_read_all_data"]
}
`}),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`No attributes on MariaDB`),
			},
			{
				Config: mariaDBConfig(f, mariaDBDB{Plan: "md-10", StorageGB: 10, Extra: `
resource "zektor_role" "admin" {
  database_id = zektor_database.main.id
  name        = "admin"
  superuser   = true
}
`}),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`No second owner user on MariaDB`),
			},
			// The owner user made with the database can be imported, superuser and all,
			// and plans clean; it can't be destroyed, so it is let go of instead.
			{
				Config:             mariaDBConfig(f, mariaDBDB{Plan: "md-10", StorageGB: 10, Extra: ownerRole}),
				ResourceName:       "zektor_role.owner",
				ImportState:        true,
				ImportStateIdFunc:  f.ownerID,
				ImportStatePersist: true,
				Check:              resource.TestCheckResourceAttr("zektor_role.owner", "superuser", "true"),
			},
			{
				Config:   mariaDBConfig(f, mariaDBDB{Plan: "md-10", StorageGB: 10, Extra: ownerRole}),
				PlanOnly: true,
			},
			{
				Config:      mariaDBConfig(f, mariaDBDB{Plan: "md-10", StorageGB: 10}),
				ExpectError: regexp.MustCompile(`Cannot delete the owner user`),
			},
			{
				Config: forget(mariaDBConfig(f, mariaDBDB{Plan: "md-10", StorageGB: 10, Extra: ownerRole}), "zektor_role", "owner"),
			},
			{
				Config: mariaDBConfig(f, mariaDBDB{Plan: "md-10", StorageGB: 10, Extra: `
resource "zektor_ip_rule" "app" {
  database_id = zektor_database.main.id
  role_id     = zektor_role.app.id
  cidr        = "198.51.100.7"
}
`}),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`No per-user rules on MariaDB`),
			},
			{
				Config: mariaDBConfig(f, mariaDBDB{Plan: "md-10", Version: "12.3", StorageGB: 10}),
				Check:  noScale,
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
		},
	})
}

const ownerRole = `
resource "zektor_role" "owner" {
  database_id = zektor_database.main.id
  name        = "owner"
  superuser   = true
}
`

// ownerID is the import ID of the one MariaDB's owner user.
func (f *fakeAPI) ownerID(*terraform.State) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.roles {
		if r.IsDefault && !r.Deleted && f.mariaDB(f.instances[r.InstanceID]) {
			return fmt.Sprintf("%d/%d", r.InstanceID, r.ID), nil
		}
	}
	return "", fmt.Errorf("no MariaDB owner user")
}

// What MariaDB doesn't have stops the plan of a new database, before it is created.
func TestMariaDBHighAvailabilityRefusedWhilePlanning(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: providerBlock(f) + `
resource "zektor_database" "x" {
  name              = "shop"
  plan              = "MD-20"
  region            = "fsn1"
  high_availability = true
}
`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)No high availability for MariaDB.*runs as one copy`),
		}},
		CheckDestroy: func(*terraform.State) error {
			if len(f.instances) != 0 {
				return fmt.Errorf("created %d databases", len(f.instances))
			}
			return nil
		},
	})
}

// A role with attributes on a MariaDB created in the same apply: the database's id isn't
// known while planning, so the plan passes, and the role is stopped during the apply,
// once the id is known and before anything is sent for it.
func TestMariaDBAttributesInTheSameApply(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: providerBlock(f) + `
resource "zektor_database" "x" {
  name   = "shop"
  plan   = "MD-10"
  region = "fsn1"
}

resource "zektor_role" "reporting" {
  database_id = zektor_database.x.id
  name        = "reporting"
  attributes  = ["pg_read_all_data"]
}
`,
			ExpectError: regexp.MustCompile(`No attributes on MariaDB`),
		}},
	})
}

// A PostgreSQL database can't move to a MariaDB plan: the plan stops, nothing is scaled.
func TestPostgresToMariaDBPlanRefused(t *testing.T) {
	f := newFakeAPI(t)
	config := func(plan string) string {
		return providerBlock(f) + fmt.Sprintf(`
resource "zektor_database" "x" {
  name   = "orders"
  plan   = %q
  region = "fsn1"
}
`, plan)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config("AKPG-10"), Check: resource.TestCheckResourceAttr("zektor_database.x", "engine", "postgres")},
			{
				Config:      config("MD-20"),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Can't change plan.*runs MariaDB, and a database keeps its engine`),
			},
			{
				Config: config("AKPG-10"),
				Check: func(*terraform.State) error {
					if len(f.scales) != 0 {
						return fmt.Errorf("expected no scale, got %v", f.scales)
					}
					return nil
				},
			},
		},
	})
}

// Plans of the same price list PostgreSQL first even when a MariaDB plan's name sorts
// first: picking the cheapest plan that fits must not change engine by name.
func TestPlansPostgresFirstAtSamePrice(t *testing.T) {
	f := newFakeAPI(t)
	f.tiers = append(f.tiers, map[string]any{"id": 20, "name": "AA-10", "monthlyPriceEur": 12, "product": "mariadb",
		"productGroup": "database", "memoryMb": 1024, "vCpuAllocation": 0.5, "storageMb": 5120, "dockerImages": []map[string]any{}})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: providerBlock(f) + `data "zektor_plans" "all" {}`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.1.name", "AKPG-10"),
				resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.2.name", "AA-10"),
				resource.TestCheckResourceAttr("data.zektor_plans.all", "plans.3.name", "MD-10"),
			),
		}},
	})
}
