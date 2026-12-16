package provider

import (
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// Acceptance tests run against the real API and create billed databases. They are
// skipped unless their own variable is set, as well as TF_ACC and ZEKTOR_TOKEN (a
// token with instances:read, instances:write, instances:delete and roles:write):
//
//	TF_ACC=1 ZEKTOR_ACC_MARIADB=1 ZEKTOR_TOKEN=zk_... go test ./internal/provider -run TestAccMariaDB -v
//
// While MariaDB is behind its flag, only an admin's token in their own account sees its plans.
func accPreCheck(t *testing.T, gate string) {
	t.Helper()
	if os.Getenv(gate) == "" {
		t.Skipf("set %s=1 (with TF_ACC=1 and ZEKTOR_TOKEN) to run this test against the real API; it creates a billed database", gate)
	}
	if os.Getenv("ZEKTOR_TOKEN") == "" {
		t.Fatal("ZEKTOR_TOKEN must be set")
	}
	// The real API, polled as often as a release polls it.
	previous := pollInterval
	pollInterval = 5 * time.Second
	t.Cleanup(func() { pollInterval = previous })
}

// TestAccMariaDB creates an AKMD-10 with a user, checks how to connect to it, checks
// that a plan change stops the plan, and destroys it all. It costs a few cents.
func TestAccMariaDB(t *testing.T) {
	accPreCheck(t, "ZEKTOR_ACC_MARIADB")
	name := fmt.Sprintf("tf-acc-mariadb-%d", time.Now().Unix()%100000)
	config := func(plan string) string {
		return fmt.Sprintf(`
provider "zektor" {}

resource "zektor_database" "acc" {
  name   = %q
  plan   = %q
  region = "fsn1"
}

resource "zektor_role" "app" {
  database_id = zektor_database.acc.id
  name        = "app"
}
`, name, plan)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: config("AKMD-10"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.acc", "engine", "mariadb"),
					resource.TestCheckResourceAttr("zektor_database.acc", "status", "active"),
					resource.TestCheckResourceAttr("zektor_database.acc", "port", "3306"),
					resource.TestCheckResourceAttr("zektor_database.acc", "database_name", "app"),
					resource.TestCheckNoResourceAttr("zektor_database.acc", "pooled_port"),
					resource.TestCheckResourceAttr("zektor_role.app", "port", "3306"),
					resource.TestMatchResourceAttr("zektor_role.app", "username", regexp.MustCompile(`\.zk\d+$`)),
					resource.TestMatchResourceAttr("zektor_role.app", "connection_string",
						regexp.MustCompile(`^mysql://[^:]+:[^@]+@[^:/]+:3306/app\?ssl-mode=REQUIRED$`)),
				),
			},
			{
				Config:      config("AKMD-20"),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Can't change plan`),
			},
		},
	})
}
