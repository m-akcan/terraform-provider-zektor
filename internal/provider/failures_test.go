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

// A database in error is never replaced, whatever led there: a creation that
// failed after Terraform stopped waiting, or a failed move of one that ran. The plan
// only warns.
func TestDatabaseInErrorIsNotReplaced(t *testing.T) {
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

// An action that reports failure while the database is active and has what was
// asked (a creation, a grow) was done after all: the apply succeeds.
func TestActionFailedButDatabaseActive(t *testing.T) {
	f := newFakeAPI(t)
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/api/actions/") {
			return false
		}
		for _, i := range f.instances {
			i.Status = "active"
		}
		write(w, 200, map[string]any{"id": 1, "status": 2, "errorMessage": "The step timed out."})
		return true
	}
	config := func(storage int) string {
		return providerBlock(f) + fmt.Sprintf(`
resource "zektor_database" "x" {
  name       = "xyz"
  plan       = "AKPG-5"
  region     = "fsn1"
  storage_gb = %d
}
`, storage)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: config(5),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zektor_database.x", "status", "active"),
					createdOnce(f),
				),
			},
			{
				Config: config(20),
				Check:  resource.TestCheckResourceAttr("zektor_database.x", "storage_size_gb", "20"),
			},
			{
				Config: strings.Replace(config(20), "AKPG-5", "AKPG-10", 1),
				Check:  resource.TestCheckResourceAttr("zektor_database.x", "plan", "AKPG-10"),
			},
		},
	})
}

// An action that reports failure while the change is missing (the storage didn't
// grow) failed: the apply says so.
func TestActionFailedAndChangeMissing(t *testing.T) {
	f := newFakeAPI(t)
	config := func(storage int) string {
		return providerBlock(f) + fmt.Sprintf(`
resource "zektor_database" "x" {
  name       = "xyz"
  plan       = "AKPG-5"
  region     = "fsn1"
  storage_gb = %d
}
`, storage)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config(5)},
			{
				PreConfig: f.with(func() {
					f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
						switch {
						case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/storage/grow"):
							write(w, 202, map[string]any{"id": 999}) // accepted, never done
						case r.Method == "GET" && r.URL.Path == "/api/actions/999":
							write(w, 200, map[string]any{"id": 999, "status": 2, "errorMessage": "The volume couldn't be grown."})
						default:
							return false
						}
						return true
					}
				}),
				Config:      config(20),
				ExpectError: regexp.MustCompile(`(?s)Growing the storage failed.*couldn't be grown`),
			},
		},
	})
}

// A location the API leaves empty keeps the region as it was.
func TestEmptyLocationKeepsRegion(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: simpleDatabase(f, "hel1")},
			{
				PreConfig:    f.with(func() { f.blankLocation = true }),
				RefreshState: true,
				Check:        resource.TestCheckResourceAttr("zektor_database.x", "region", "hel1"),
			},
			{Config: simpleDatabase(f, "hel1"), PlanOnly: true},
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

// R4: destroying waits for the backend's teardown, trying a gateway error on the
// way again, and is done once the database is gone.
func TestDestroyWaitsUntilGone(t *testing.T) {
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
					for _, i := range f.instances {
						if !i.Deleted {
							return fmt.Errorf("database %d is %s", i.ID, i.Status)
						}
					}
					if f.deletes != 1 {
						return fmt.Errorf("DELETE sent %d times", f.deletes)
					}
					return nil
				},
			},
		},
	})
}

// R4: a teardown that outlasts the wait is left to the backend: the database leaves
// the state with a warning. One already being deleted gets no second DELETE.
func TestDestroyLeavesLongTeardownToTheBackend(t *testing.T) {
	defer func(d time.Duration) { deleteWait = d }(deleteWait)
	deleteWait = 300 * time.Millisecond

	f := newFakeAPI(t)
	f.teardownRequests = 1 << 30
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
			{Config: simpleDatabase(f, "fsn1")},
			{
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

// R4: a teardown that fails leaves the database in error: the destroy fails and the
// database stays in the state, to be destroyed again.
func TestDestroyFailsWhenTeardownFails(t *testing.T) {
	f := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: simpleDatabase(f, "fsn1")},
			{
				PreConfig:   f.with(func() { f.teardownFails = true }),
				Config:      providerBlock(f),
				ExpectError: regexp.MustCompile(`Deleting database \d+ failed`),
			},
			{
				PreConfig: f.with(func() { f.teardownFails = false }),
				Config:    providerBlock(f),
				Check: func(*terraform.State) error {
					if f.deletes != 2 {
						return fmt.Errorf("DELETE sent %d times", f.deletes)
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

// R6: creating a database without a clear answer: the connection dropped, a server
// error, or a 2xx that names no database. The error says it may exist and how to
// import it; Terraform doesn't guess which database is the one, and saves no id.
func TestCreateAnswerLost(t *testing.T) {
	answers := map[string]func(w http.ResponseWriter){
		"dropped":      func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
		"server error": func(w http.ResponseWriter) { problem(w, 500, "An unexpected error occurred.") },
		"empty body":   func(w http.ResponseWriter) { w.WriteHeader(201) },
		"broken body":  func(w http.ResponseWriter) { w.WriteHeader(201); _, _ = w.Write([]byte("<html>")) },
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t)
			f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == "POST" && r.URL.Path == "/api/instances" {
					answer(w)
					return true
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
		})
	}
}

// A new database not found when read back is saved with what is known, not with
// unknown values Terraform would call a provider bug.
func TestCreateReadBackNotFound(t *testing.T) {
	f := newFakeAPI(t)
	failed := false
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !failed && isInstance(r, "GET") {
			failed = true
			problem(w, 404, "Instance not found")
			return true
		}
		return false
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: simpleDatabase(f, "fsn1"),
				Check:  createdOnce(f),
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

// A database in error or suspended can still be destroyed with its roles and IP
// rules, which the API can't reach then: they are let go with a warning.
func TestDestroyWithChildrenOfUnreachableDatabase(t *testing.T) {
	for _, status := range []string{"error", "suspended"} {
		t.Run(status, func(t *testing.T) {
			f := newFakeAPI(t)
			config := simpleDatabase(f, "fsn1") + `
resource "zektor_role" "r" {
  database_id = zektor_database.x.id
  name        = "app"
}

resource "zektor_ip_rule" "office" {
  database_id = zektor_database.x.id
  cidr        = "203.0.113.7"
}
`
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{
					{Config: config},
					{
						PreConfig: f.with(func() {
							for _, i := range f.instances {
								i.Status = status
							}
						}),
						Config: providerBlock(f),
						Check: func(*terraform.State) error {
							if i, _, _ := f.live(); i != 0 {
								return fmt.Errorf("the database wasn't deleted")
							}
							return nil
						},
					},
				},
			})
		})
	}
}
