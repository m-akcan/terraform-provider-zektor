package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI is an in-memory stand-in for the parts of the Zektor API the provider
// calls, answering in the same shapes. Background actions succeed on their first
// poll unless a test asks for a longer one.
type fakeAPI struct {
	t      *testing.T
	server *httptest.Server
	mu     sync.Mutex

	tiers     []map[string]any
	locations []map[string]any
	instances map[int]*fakeInstance
	roles     map[int]*fakeRole
	rules     map[int]*fakeRule
	actions   map[int]*fakeAction
	nextID    int

	// Background actions fail with this message when set; a failed creation leaves
	// the database in error with the message as its failureMessage.
	failActions string
	// A new database's creation reports running for this many polls, and the database
	// is creating meanwhile.
	creatingPolls int
	// The next this many polls of any action answer a gateway error.
	actionErrors int
	// Creating a database drops the connection before answering, as a network
	// failure after the backend accepted it would.
	loseCreateAnswer bool
	// A deleted database answers as deleting to this many requests before it is gone,
	// or in error when teardownFails.
	teardownRequests int
	teardownFails    bool
	// Databases report no location.
	blankLocation bool
	// Changing automatic growth fails with this message when set.
	failStorage string

	// intercept, when set, sees every request first and answers it by returning true.
	intercept func(w http.ResponseWriter, r *http.Request) bool

	// What was asked of it, for assertions.
	scales        []map[string]any
	grows         []int
	deletes       int
	locationReads int
}

type fakeInstance struct {
	ID, TierID, ImageID, Location, Copies int
	Name, Status, FailureMessage          string
	StorageMb, AutoScaleLimitGb, Teardown int
	CreateAction                          int
	AutoScale, Deleted, Protected         bool
	CreatedAt                             time.Time
}

// fakeAction is background work on an instance: creating it, or a change.
type fakeAction struct {
	InstanceID int
	Create     bool
	Running    int // polls left that answer running
}

type fakeRole struct {
	ID, InstanceID     int
	Name, Username     string
	IsDefault, Deleted bool
	Attributes         []string
}

type fakeRule struct {
	ID, InstanceID int
	RoleID         *int
	Cidr           string
	Description    *string
}

const fakeToken = "zk_test_token"

var fakeImages = map[int]string{
	11: "ghcr.io/cloudnative-pg/postgresql:16.10-standard-trixie",
	12: "ghcr.io/cloudnative-pg/postgresql:17.6-standard-trixie",
	13: "ghcr.io/cloudnative-pg/postgresql:18.1-standard-trixie",
	14: "ghcr.io/cloudnative-pg/postgresql:17.8-standard-trixie", // a later minor update, not offered for new databases
	21: "mariadb:12.3.3",
}

func newFakeAPI(t *testing.T) *fakeAPI {
	images := []map[string]any{{"id": 11, "version": fakeImages[11]}, {"id": 12, "version": fakeImages[12]}, {"id": 13, "version": fakeImages[13]}}
	mariaDBImages := []map[string]any{{"id": 21, "version": fakeImages[21]}}
	f := &fakeAPI{
		t:      t,
		nextID: 100,
		tiers: []map[string]any{
			// MariaDB plans, as the API lists them to an account MariaDB is open to. Listed first,
			// as the API may: zektor_plans still puts PostgreSQL first at the same price.
			{"id": 18, "name": "AKMD-10", "monthlyPriceEur": 12, "product": "mariadb", "productGroup": "database", "memoryMb": 1024, "vCpuAllocation": 0.5, "storageMb": 5120, "dockerImages": mariaDBImages},
			{"id": 19, "name": "AKMD-20", "monthlyPriceEur": 20, "product": "mariadb", "productGroup": "database", "memoryMb": 2048, "vCpuAllocation": 1, "storageMb": 5120, "dockerImages": mariaDBImages},
			{"id": 1, "name": "AKPG-5", "monthlyPriceEur": 5, "product": "postgres", "productGroup": "database", "memoryMb": 512, "vCpuAllocation": 0.25, "storageMb": 5120, "dockerImages": images},
			{"id": 2, "name": "AKPG-10", "monthlyPriceEur": 12, "product": "postgres", "productGroup": "database", "memoryMb": 1024, "vCpuAllocation": 0.5, "storageMb": 5120, "dockerImages": images},
			{"id": 3, "name": "AKPG-80", "monthlyPriceEur": 85, "product": "postgres", "productGroup": "database", "memoryMb": 8192, "vCpuAllocation": 2, "storageMb": 10240, "dockerImages": images},
			{"id": 9, "name": "AKVK-1", "monthlyPriceEur": 3, "product": "valkey", "productGroup": "cache", "memoryMb": 256, "dockerImages": []map[string]any{}},
		},
		locations: []map[string]any{
			{"id": 1, "name": "fsn1", "city": "Falkenstein", "country": "DE", "rentingAvailable": true, "region": "Germany", "maxCopies": 3},
			{"id": 3, "name": "hel1", "city": "Helsinki", "country": "FI", "rentingAvailable": true, "region": "Finland", "maxCopies": 1},
		},
		instances: map[int]*fakeInstance{},
		roles:     map[int]*fakeRole{},
		rules:     map[int]*fakeRule{},
		actions:   map[int]*fakeAction{},

		teardownRequests: 1,
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAPI) id() int { f.nextID++; return f.nextID }

func (f *fakeAPI) newAction(instance int, create bool, running int) int {
	id := f.id()
	f.actions[id] = &fakeAction{InstanceID: instance, Create: create, Running: running}
	return id
}

// poll is an action as GET /api/actions/{id} reports it, moving it on by one poll.
func (f *fakeAPI) poll(id int, a *fakeAction) map[string]any {
	if a.Running > 0 {
		a.Running--
		return map[string]any{"id": id, "status": 0, "command": 0, "progress": 50}
	}
	inst := f.instances[a.InstanceID]
	if f.failActions != "" {
		if a.Create && inst.Status == "creating" {
			inst.Status, inst.FailureMessage = "error", f.failActions
		}
		return map[string]any{"id": id, "status": 2, "command": 0, "errorMessage": f.failActions}
	}
	if a.Create && inst.Status == "creating" {
		inst.Status = "active"
	}
	return map[string]any{"id": id, "status": 1, "command": 0, "progress": 100}
}

func (f *fakeAPI) tier(id int) map[string]any {
	for _, t := range f.tiers {
		if t["id"] == id {
			return t
		}
	}
	return nil
}

// mariaDB reports whether an instance runs MariaDB.
func (f *fakeAPI) mariaDB(i *fakeInstance) bool { return f.tier(i.TierID)["product"] == "mariadb" }

func (f *fakeAPI) cityOf(location int) string {
	for _, l := range f.locations {
		if l["id"] == location {
			return l["city"].(string)
		}
	}
	return "Nuremberg"
}

func (f *fakeAPI) instanceJSON(i *fakeInstance) map[string]any {
	location := f.cityOf(i.Location)
	if f.blankLocation {
		location = ""
	}
	var failure any
	if i.FailureMessage != "" {
		failure = i.FailureMessage
	}
	out := map[string]any{
		"id": i.ID, "name": i.Name, "status": i.Status, "port": 20000 + i.ID, "location": location,
		"createdAt": i.CreatedAt.UTC().Format(time.RFC3339Nano), "failureMessage": failure,
		"copies": i.Copies, "isBranch": false, "clusterId": i.ID,
		"pricingTier":      f.tier(i.TierID),
		"dockerImage":      map[string]any{"id": i.ImageID, "version": fakeImages[i.ImageID]},
		"dockerImageId":    i.ImageID,
		"dbName":           "postgres",
		"dbStorageLimitMb": i.StorageMb, "enableAutoScale": i.AutoScale, "autoScalingLimitGb": i.AutoScaleLimitGb,
		"storageGrowable": true, "storageMaxGb": 1000, "deletionProtection": i.Protected,
	}
	if f.mariaDB(i) {
		delete(out, "dbName") // MariaDbInstanceDTO has none
	}
	return out
}

func (f *fakeAPI) roleJSON(r *fakeRole) map[string]any {
	return map[string]any{
		"id": r.ID, "instanceId": r.InstanceID, "name": r.Name, "username": r.Username,
		"isDefault": r.IsDefault, "isSuperuser": r.IsDefault, "isBootstrap": false, "attributes": r.Attributes,
	}
}

func (f *fakeAPI) ruleJSON(r *fakeRule) map[string]any {
	return map[string]any{"id": r.ID, "instanceId": r.InstanceID, "roleId": r.RoleID, "cidr": r.Cidr, "description": r.Description}
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

// problem answers an error as the backend's exception handler does: problem+json with the sentence in detail.
func problem(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "https://tools.ietf.org/html/rfc9110", "title": http.StatusText(status), "status": status,
		"detail": detail, "traceId": "00-test-00",
	})
}

// gatewayError is the proxy in front of the API answering for it.
func gatewayError(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(status)
	_, _ = w.Write([]byte("<html><body>Bad gateway</body></html>"))
}

func (f *fakeAPI) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+fakeToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.intercept != nil && f.intercept(w, r) {
		return
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // api, instances, {id}, ...
	route := r.Method + " " + r.URL.Path
	num := func(i int) int { n, _ := strconv.Atoi(parts[i]); return n }

	switch {
	case route == "GET /api/instances/pricing-tiers":
		write(w, 200, f.tiers)
	case route == "GET /api/instances/available-locations":
		f.locationReads++
		write(w, 200, f.locations)
	case strings.HasPrefix(route, "GET /api/actions/"):
		if f.actionErrors > 0 {
			f.actionErrors--
			gatewayError(w, 502)
			return
		}
		a, ok := f.actions[num(2)]
		if !ok {
			problem(w, 404, "Action not found")
			return
		}
		write(w, 200, f.poll(num(2), a))
	case route == "POST /api/instances":
		f.create(w, body)
	case len(parts) >= 3 && parts[1] == "instances":
		inst, ok := f.instances[num(2)]
		if ok && inst.Status == "deleting" {
			if inst.Teardown--; inst.Teardown < 0 && f.teardownFails {
				inst.Status = "error"
			} else if inst.Teardown < 0 {
				inst.Deleted = true
			}
		}
		if !ok || inst.Deleted {
			problem(w, 404, "Instance not found")
			return
		}
		f.instance(w, r, inst, parts[3:], body)
	default:
		f.t.Errorf("fake API: unexpected %s", route)
		problem(w, 404, "Not found")
	}
}

func (f *fakeAPI) create(w http.ResponseWriter, body map[string]any) {
	tier := f.tier(int(body["priceId"].(float64)))
	if tier == nil {
		problem(w, 400, "Unknown plan")
		return
	}
	copies := 1
	if v, ok := body["copies"].(float64); ok {
		copies = int(v)
	}
	if tier["product"] == "mariadb" && copies != 1 {
		problem(w, 400, "High availability is available for PostgreSQL plans with 4 to 16 GB of memory.")
		return
	}
	image := 13 // the newest is the default
	if tier["product"] == "mariadb" {
		image = 21
	}
	if v, ok := body["dockerImageId"].(float64); ok {
		image = int(v)
	}
	inst := &fakeInstance{
		ID: f.id(), Name: body["name"].(string), Status: "creating", TierID: tier["id"].(int), ImageID: image,
		Location: int(body["location"].(float64)), Copies: copies, StorageMb: tier["storageMb"].(int), CreatedAt: time.Now(),
	}
	f.instances[inst.ID] = inst
	if tier["product"] == "mariadb" {
		// Provisioning makes the owner user, whose password nobody is shown.
		owner := &fakeRole{ID: f.id(), InstanceID: inst.ID, Name: "owner", Username: fmt.Sprintf("Owner%011d.zk%d", inst.ID, inst.ID), IsDefault: true, Attributes: []string{}}
		f.roles[owner.ID] = owner
	}
	inst.CreateAction = f.newAction(inst.ID, true, f.creatingPolls)
	if f.loseCreateAnswer {
		panic(http.ErrAbortHandler)
	}
	write(w, 201, map[string]any{"instanceId": inst.ID, "actionId": inst.CreateAction})
}

func (f *fakeAPI) instance(w http.ResponseWriter, r *http.Request, inst *fakeInstance, rest []string, body map[string]any) {
	sub := strings.Join(rest, "/")
	// Like the backend, these answer only while the database is active.
	if (strings.HasPrefix(sub, "roles") || strings.HasPrefix(sub, "ip-rules") || sub == "connection") &&
		inst.Status != "active" && inst.Status != "maintenance" {
		problem(w, 404, "Instance not found or not active")
		return
	}
	switch {
	case r.Method == "GET" && sub == "":
		if inst.Status == "creating" {
			// Creating goes on whether or not anyone polls its action.
			f.poll(inst.CreateAction, f.actions[inst.CreateAction])
		}
		write(w, 200, f.instanceJSON(inst))
	case r.Method == "PATCH" && sub == "":
		inst.Name = body["name"].(string)
		write(w, 200, f.instanceJSON(inst))
	case r.Method == "PUT" && sub == "deletion-protection":
		inst.Protected = body["on"].(bool)
		write(w, 200, f.instanceJSON(inst))
	case r.Method == "DELETE" && sub == "" && inst.Protected:
		problem(w, 409, "Turn off deletion protection first.")
	case r.Method == "DELETE" && sub == "":
		// Like the backend: marked deleting at once, torn down in the background.
		f.deletes++
		inst.Status, inst.Teardown = "deleting", f.teardownRequests
		w.WriteHeader(204)
	case r.Method == "POST" && sub == "scale" && f.mariaDB(inst):
		problem(w, 400, "Changing a MariaDB plan isn't available yet.")
	case r.Method == "POST" && sub == "scale":
		f.scales = append(f.scales, body)
		inst.TierID = int(body["pricingTierId"].(float64))
		if included := f.tier(inst.TierID)["storageMb"].(int); inst.StorageMb < included {
			inst.StorageMb = included
		}
		write(w, 202, map[string]any{"id": f.newAction(inst.ID, false, 0)})
	case r.Method == "POST" && sub == "storage/grow":
		size := int(body["sizeGb"].(float64))
		if size*1024 <= inst.StorageMb {
			problem(w, 400, "Storage can only grow.")
			return
		}
		f.grows = append(f.grows, size)
		inst.StorageMb = size * 1024
		write(w, 202, map[string]any{"id": f.newAction(inst.ID, false, 0)})
	case r.Method == "PATCH" && sub == "storage":
		if f.failStorage != "" {
			problem(w, 400, f.failStorage)
			return
		}
		autoScale, limit := inst.AutoScale, inst.AutoScaleLimitGb
		if v, ok := body["enableAutoScale"].(bool); ok {
			autoScale = v
		}
		if v, ok := body["autoScalingLimitGb"].(float64); ok {
			limit = int(v)
		}
		if current := (inst.StorageMb + 1023) / 1024; autoScale && limit <= current {
			problem(w, 400, fmt.Sprintf("Set a maximum size above the current %d GB to turn on automatic growth.", current))
			return
		}
		inst.AutoScale, inst.AutoScaleLimitGb = autoScale, limit
		write(w, 200, f.instanceJSON(inst))
	case r.Method == "GET" && sub == "connection" && f.mariaDB(inst):
		owner := ""
		for _, role := range f.roles {
			if role.InstanceID == inst.ID && !role.Deleted && role.IsDefault {
				owner = role.Username
			}
		}
		write(w, 200, map[string]any{"type": "default", "host": "eu-edge.zektor.io", "port": 3306, "user": owner,
			"password": nil, "connectionString": fmt.Sprintf("mysql://%s@eu-edge.zektor.io:3306/app?ssl-mode=REQUIRED", owner)})
	case r.Method == "GET" && sub == "connection":
		write(w, 200, map[string]any{"type": "postgres", "host": "eu-edge.zektor.io", "port": 5432, "pooledPort": 6432, "roles": []any{}})
	case r.Method == "GET" && sub == "roles":
		list := []any{}
		for _, role := range f.roles {
			if role.InstanceID == inst.ID && !role.Deleted {
				list = append(list, f.roleJSON(role))
			}
		}
		write(w, 200, list)
	case r.Method == "POST" && sub == "roles":
		name := body["name"].(string)
		for _, role := range f.roles {
			if role.InstanceID == inst.ID && !role.Deleted && role.Name == name {
				problem(w, 409, fmt.Sprintf("A role named '%s' already exists.", name))
				return
			}
		}
		attributes := []string{}
		for _, a := range body["attributes"].([]any) {
			attributes = append(attributes, a.(string))
		}
		if f.mariaDB(inst) && len(attributes) > 0 {
			problem(w, 400, "Role attributes aren't available for MariaDB.")
			return
		}
		if f.mariaDB(inst) && body["isDefault"].(bool) {
			problem(w, 400, "A MariaDB has one owner user, created with the database.")
			return
		}
		role := &fakeRole{ID: f.id(), InstanceID: inst.ID, Name: name, Username: fmt.Sprintf("%s.zk%d", name, inst.ID),
			IsDefault: body["isDefault"].(bool), Attributes: attributes}
		f.roles[role.ID] = role
		password := fmt.Sprintf("pw-%d", role.ID)
		if f.mariaDB(inst) {
			// Random letters and digits before .zk{id}; no attributes.
			role.Username = fmt.Sprintf("User%012d.zk%d", role.ID, inst.ID)
			write(w, 200, map[string]any{
				"roleId": role.ID, "name": role.Name, "user": role.Username, "host": "eu-edge.zektor.io", "port": 3306,
				"password":         password,
				"connectionString": fmt.Sprintf("mysql://%s:%s@eu-edge.zektor.io:3306/app?ssl-mode=REQUIRED", role.Username, password),
				"isDefault":        role.IsDefault,
			})
			return
		}
		write(w, 200, map[string]any{
			"roleId": role.ID, "name": role.Name, "user": role.Username, "host": "eu-edge.zektor.io", "port": 5432,
			"password":         password,
			"connectionString": fmt.Sprintf("postgresql://%s:%s@eu-edge.zektor.io:5432/postgres", role.Username, password),
			"isDefault":        role.IsDefault, "attributes": role.Attributes,
		})
	case r.Method == "DELETE" && len(rest) == 2 && rest[0] == "roles":
		id, _ := strconv.Atoi(rest[1])
		role, ok := f.roles[id]
		if !ok || role.Deleted || role.InstanceID != inst.ID {
			problem(w, 404, "Role not found")
			return
		}
		if f.mariaDB(inst) && role.IsDefault {
			problem(w, 409, "Cannot delete the owner user. The database's connection details use it.")
			return
		}
		role.Deleted = true
		w.WriteHeader(204)
	case r.Method == "GET" && sub == "ip-rules":
		list := []any{}
		for _, rule := range f.rules {
			if rule.InstanceID == inst.ID {
				list = append(list, f.ruleJSON(rule))
			}
		}
		write(w, 200, list)
	case r.Method == "POST" && sub == "ip-rules":
		cidr, ok := fakeNormalize(body["cidr"].(string))
		if !ok {
			problem(w, 400, fmt.Sprintf("'%s' is not a valid IP address or CIDR range.", body["cidr"]))
			return
		}
		if _, ok := body["roleId"]; ok && f.mariaDB(inst) {
			problem(w, 400, "Per-role rules are only supported on Postgres instances.")
			return
		}
		rule := &fakeRule{ID: f.id(), InstanceID: inst.ID, Cidr: cidr}
		if v, ok := body["roleId"].(float64); ok {
			roleID := int(v)
			rule.RoleID = &roleID
		}
		if v, ok := body["description"].(string); ok {
			rule.Description = &v
		}
		f.rules[rule.ID] = rule
		write(w, 201, map[string]any{"rule": f.ruleJSON(rule), "warning": "Your current address (198.51.100.1) is not covered by these rules."})
	case r.Method == "DELETE" && len(rest) == 2 && rest[0] == "ip-rules":
		id, _ := strconv.Atoi(rest[1])
		if _, ok := f.rules[id]; !ok {
			problem(w, 404, "Rule not found")
			return
		}
		delete(f.rules, id)
		w.WriteHeader(204)
	default:
		f.t.Errorf("fake API: unexpected %s %s", r.Method, r.URL.Path)
		problem(w, 404, "Not found")
	}
}

// fakeNormalize mirrors the backend's CidrRange.TryNormalize.
func fakeNormalize(input string) (string, bool) {
	value := strings.TrimSpace(input)
	address, prefixPart, hasPrefix := strings.Cut(value, "/")
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return "", false
	}
	bits := addr.BitLen()
	if hasPrefix {
		if bits, err = strconv.Atoi(prefixPart); err != nil || bits < 0 || bits > addr.BitLen() {
			return "", false
		}
	}
	prefix, _ := addr.Prefix(bits)
	return prefix.String(), true
}

// live counts what still exists, for the destroy check. A database being torn down
// doesn't count: the backend finishes that on its own.
func (f *fakeAPI) live() (instances, roles, rules int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gone := func(id int) bool { i := f.instances[id]; return i.Deleted || i.Status == "deleting" }
	for id := range f.instances {
		if !gone(id) {
			instances++
		}
	}
	for _, r := range f.roles {
		if !r.Deleted && !gone(r.InstanceID) {
			roles++
		}
	}
	for _, r := range f.rules {
		if !gone(r.InstanceID) {
			rules++
		}
	}
	return
}

func (f *fakeAPI) with(change func()) func() {
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		change()
	}
}
