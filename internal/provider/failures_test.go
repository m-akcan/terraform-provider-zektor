package provider

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// How the provider behaves when the API, the network or the user interrupts it.

func simpleDatabase(f *fakeAPI, region string) string {
	return providerBlock(f) + fmt.Sprintf(`
resource "zektor_database" "x" {
  name   = "xyz"
  plan   = "AKPG-5"
  region = %q
}
`, region)
}

var instancePath = regexp.MustCompile(`^/api/instances/\d+$`)

// isInstance reports whether r is method on a database itself, not one of its parts.
func isInstance(r *http.Request, method string) bool {
	return r.Method == method && instancePath.MatchString(r.URL.Path)
}

func createdOnce(f *fakeAPI) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if len(f.instances) != 1 {
			return fmt.Errorf("the database was created %d times", len(f.instances))
		}
		return nil
	}
}

// R1: gateway errors while waiting for a new database are not its outcome. Before,
// the first one tainted a database that was created fine, and the next apply
// replaced it.
func TestCreateSurvivesTransientPollErrors(t *testing.T) {
	f := newFakeAPI(t)
	f.creatingPolls = 2
	f.actionErrors = 2
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: simpleDatabase(f, "fsn1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "status", "active"),
					createdOnce(f),
				),
			},
		},
	})
}

// R1: when the creation's progress can't be read at all, the database is kept,
// untainted, and the apply warns instead of failing.
func TestCreateKeptWhenProgressUnreadable(t *testing.T) {
	f := newFakeAPI(t)
	f.creatingPolls = 1 << 30
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/api/actions/") {
			problem(w, 403, "This token doesn't have the 'instances:read' scope that this request needs.")
			return true
		}
		return false
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: simpleDatabase(f, "fsn1")},
			{
				PreConfig: f.with(func() {
					f.intercept = nil
					for _, i := range f.instances {
						i.Status = "active"
					}
				}),
				Config: simpleDatabase(f, "fsn1"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("zektor_database.x", plancheck.ResourceActionNoop),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "status", "active"),
					resource.TestCheckResourceAttr("zektor_database.x", "host", "eu-edge.zektor.io"),
					createdOnce(f),
				),
			},
		},
	})
}

// R1: Terraform stopping the wait (Ctrl-C, or the timeout) keeps the database
// untainted; the next apply finishes setting it up.
func TestCreateKeptWhenWaitStops(t *testing.T) {
	defer func(d time.Duration) { actionTimeout = d }(actionTimeout)
	actionTimeout = time.Second

	f := newFakeAPI(t)
	f.creatingPolls = 1 << 30
	config := providerBlock(f) + `
resource "zektor_database" "x" {
  name               = "xyz"
  plan               = "AKPG-5"
  region             = "fsn1"
  storage_gb         = 20
  auto_grow          = true
  auto_grow_limit_gb = 40
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:             config,
				ExpectNonEmptyPlan: true, // storage and automatic growth wait for the database
			},
			{
				PreConfig: f.with(func() {
					for _, a := range f.actions {
						a.Running = 0
					}
					for _, i := range f.instances {
						i.Status = "active"
					}
				}),
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("zektor_database.x", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "storage_size_gb", "20"),
					resource.TestCheckResourceAttr("zektor_database.x", "auto_grow", "true"),
					createdOnce(f),
				),
			},
		},
	})
}

// R1: a database kept while its creation was still running, whose creation then
// failed, is replaced like a tainted one: it never held data. Changing the region,
// the natural fix, isn't refused.
func TestFailedCreationFoundLaterIsReplaced(t *testing.T) {
	defer func(d time.Duration) { actionTimeout = d }(actionTimeout)
	actionTimeout = time.Second

	f := newFakeAPI(t)
	f.creatingPolls = 1 << 30
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: simpleDatabase(f, "fsn1")},
			{
				PreConfig: f.with(func() {
					f.creatingPolls = 0
					for _, i := range f.instances {
						i.Status, i.FailureMessage = "error", "No server has room in fsn1 right now."
					}
				}),
				Config: simpleDatabase(f, "hel1"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("zektor_database.x", plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "region", "hel1"),
					resource.TestCheckResourceAttr("zektor_database.x", "status", "active"),
				),
			},
		},
	})
}

// A database that ran and then went into error (a failed move, say) holds data:
// it is never replaced.
func TestDatabaseInErrorAfterRunningIsKept(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: simpleDatabase(f, "fsn1")},
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.Status = "error"
					}
				}),
				Config:   simpleDatabase(f, "fsn1"),
				PlanOnly: true,
			},
			// Even when a failed creation is on record for it.
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.FailureMessage = "No server has room in fsn1 right now."
					}
				}),
				Config:   simpleDatabase(f, "fsn1"),
				PlanOnly: true,
			},
		},
	})
}

// R2: deleting a role answers 404 while its database is suspended. When the check of
// the database then fails too, the role is not taken for deleted: it still exists.
func TestRoleDeleteKeptWhenDatabaseUnreadable(t *testing.T) {
	f := newFakeAPI(t)
	base := simpleDatabase(f, "fsn1")
	withRole := base + `
resource "zektor_role" "r" {
  database_id = zektor_database.x.id
  name        = "app"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: withRole},
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.Status = "suspended"
					}
					roleDeleteSeen := false
					f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
						if r.Method == "DELETE" && strings.Contains(r.URL.Path, "/roles/") {
							roleDeleteSeen = true
						} else if roleDeleteSeen && isInstance(r, "GET") {
							roleDeleteSeen = false
							problem(w, 500, "An unexpected error occurred.")
							return true
						}
						return false
					}
				}),
				Config:      base,
				ExpectError: regexp.MustCompile(`Couldn't delete role app`),
			},
			{
				PreConfig: f.with(func() {
					f.intercept = nil
					for _, i := range f.instances {
						i.Status = "active"
					}
				}),
				Config: base,
				Check: func(*terraform.State) error {
					if _, roles, _ := f.live(); roles != 0 {
						return fmt.Errorf("the role was left behind")
					}
					return nil
				},
			},
		},
	})
}

// R3: automatic growth enlarges the storage between plan and apply. An unrelated
// change, a rename, used to fail with "Provider produced inconsistent result",
// since the plan had promised the old size.
func TestAutoGrowDuringUpdate(t *testing.T) {
	f := newFakeAPI(t)
	config := func(name string) string {
		return providerBlock(f) + fmt.Sprintf(`
resource "zektor_database" "x" {
  name               = %q
  plan               = "AKPG-5"
  region             = "fsn1"
  auto_grow          = true
  auto_grow_limit_gb = 40
}
`, name)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config("xyz")},
			{
				PreConfig: f.with(func() {
					f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
						if isInstance(r, "PATCH") {
							for _, i := range f.instances {
								i.StorageMb += 2 * 1024
							}
						}
						return false
					}
				}),
				Config: config("xyz-renamed"),
				Check:  resource.TestCheckResourceAttr("zektor_database.x", "storage_size_gb", "7"),
			},
		},
	})
}

// R4: the backend marks a database deleting at once and tears it down in the
// background, which takes minutes. Destroying it doesn't wait for that, and a
// gateway error on the way is tried again rather than failing the destroy.
func TestDestroyLeavesTeardownToTheBackend(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: simpleDatabase(f, "fsn1")},
			{
				PreConfig: f.with(func() {
					f.teardownRequests = 3
					// The refresh reads the database first; the next read of it, the
					// destroy's own, meets a gateway error.
					gets := 0
					f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
						if isInstance(r, "GET") {
							if gets++; gets == 2 {
								gatewayError(w, 502)
								return true
							}
						}
						return false
					}
				}),
				Config: providerBlock(f),
				Check: func(*terraform.State) error {
					if f.deletes != 1 {
						return fmt.Errorf("DELETE sent %d times", f.deletes)
					}
					return nil
				},
			},
		},
	})
}

// R4: a database already being deleted (by an earlier destroy, or in the dashboard)
// is gone for Terraform: refreshing drops it, and destroying sends no second DELETE.
func TestDatabaseBeingDeletedIsGone(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: simpleDatabase(f, "fsn1")},
			{
				PreConfig: f.with(func() {
					for _, i := range f.instances {
						i.Status, i.Teardown = "deleting", 1<<30
					}
				}),
				Config: providerBlock(f),
				Check: func(*terraform.State) error {
					if f.deletes != 0 {
						return fmt.Errorf("DELETE sent %d times for a database already being deleted", f.deletes)
					}
					return nil
				},
			},
		},
	})
}

// R5: reading the database back after an update fails. The update was made, so the
// apply warns instead of writing unknown values to the state, which Terraform
// reports as a provider bug.
func TestUpdateReadBackFails(t *testing.T) {
	f := newFakeAPI(t)
	config := func(name string) string {
		return providerBlock(f) + fmt.Sprintf(`
resource "zektor_database" "x" {
  name   = %q
  plan   = "AKPG-5"
  region = "fsn1"
}
`, name)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config("xyz")},
			{
				PreConfig: f.with(func() {
					renamed := false
					f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
						if isInstance(r, "PATCH") {
							renamed = true
						} else if renamed && isInstance(r, "GET") {
							renamed = false
							problem(w, 500, "An unexpected error occurred.")
							return true
						}
						return false
					}
				}),
				Config: config("xyz-renamed"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "name", "xyz-renamed"),
					resource.TestCheckResourceAttr("zektor_database.x", "status", "active"),
				),
			},
		},
	})
}

// R6: the answer to creating a database is lost after the backend accepted it. The
// database exists and is billed, so it is found by its name and taken into the state.
func TestCreateAdoptsDatabaseWhenAnswerLost(t *testing.T) {
	f := newFakeAPI(t)
	f.loseCreateAnswer = true
	f.creatingPolls = 2
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: simpleDatabase(f, "fsn1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "status", "active"),
					resource.TestCheckResourceAttr("zektor_database.x", "host", "eu-edge.zektor.io"),
					createdOnce(f),
				),
			},
		},
	})
}

// R6: when no database by that name turns up, the error says one may exist anyway
// and how to import it.
func TestCreateAnswerLostAndNothingFound(t *testing.T) {
	f := newFakeAPI(t)
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == "POST" && r.URL.Path == "/api/instances" {
			panic(http.ErrAbortHandler)
		}
		return false
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      simpleDatabase(f, "fsn1"),
				ExpectError: regexp.MustCompile(`(?s)may have created it.*terraform import`),
			},
		},
	})
}

// R8: refreshing a database in a known region doesn't ask for the region list, which
// the API builds by asking the hosting provider.
func TestRefreshSkipsRegionList(t *testing.T) {
	f := newFakeAPI(t)
	reads := 0
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: simpleDatabase(f, "hel1"),
				Check:  func(*terraform.State) error { reads = f.locationReads; return nil },
			},
			{
				RefreshState: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "region", "hel1"),
					func(*terraform.State) error {
						if f.locationReads != reads {
							return fmt.Errorf("a refresh read the region list %d times", f.locationReads-reads)
						}
						return nil
					},
				),
			},
		},
	})
}
