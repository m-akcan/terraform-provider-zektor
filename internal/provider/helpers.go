package provider

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

// The database engines the provider manages, as a plan's product names them. Caches
// (valkey) are not databases here.
const (
	enginePostgres = "postgres"
	engineMariaDB  = "mariadb"
)

// engineOf is the engine a plan runs, in lower case: postgres, mariadb, or another
// product (valkey) the provider doesn't manage.
func engineOf(t client.PricingTier) string { return strings.ToLower(t.Product) }

// instanceEngine is the engine a database runs, from its plan. An answer without a
// product, as older ones were, is PostgreSQL.
func instanceEngine(inst *client.Instance) string {
	if e := engineOf(inst.PricingTier); e != "" {
		return e
	}
	return enginePostgres
}

// isDatabase reports whether a plan runs a database the provider manages.
func isDatabase(t client.PricingTier) bool {
	e := engineOf(t)
	return e == enginePostgres || e == engineMariaDB
}

// engineName is the engine as people write it, for messages.
func engineName(engine string) string {
	if engine == engineMariaDB {
		return "MariaDB"
	}
	return "PostgreSQL"
}

// defaultDatabaseName is the database a new instance of the engine has to connect to.
func defaultDatabaseName(engine string) string {
	if engine == engineMariaDB {
		return "app"
	}
	return "postgres"
}

// notConfigured reports, as an error, a provider whose token or address wasn't known yet.
func notConfigured(c *client.Client, diags *diag.Diagnostics) bool {
	if c != nil {
		return false
	}
	diags.AddError("Provider not configured",
		"The zektor provider's token or api_url is only known after apply. Set them to values known when planning.")
	return true
}

var leadingVersion = regexp.MustCompile(`^\d+(?:\.\d+)*`)

// imageVersion is the engine version in a docker reference:
// ghcr.io/cloudnative-pg/postgresql:17.6-standard-trixie → 17.6. The tag is what
// follows the last colon only when that colon comes after the last slash.
func imageVersion(image string) string {
	lastColon, lastSlash := strings.LastIndex(image, ":"), strings.LastIndex(image, "/")
	if lastColon <= lastSlash {
		return image
	}
	tag := image[lastColon+1:]
	if v := leadingVersion.FindString(tag); v != "" {
		return v
	}
	return tag
}

// majorVersion is the release series a version belongs to, which a database keeps
// for life: 17 for PostgreSQL 17.6, 12.3 for MariaDB 12.3.3 (each MariaDB X.Y is a
// major release).
func majorVersion(engine, version string) string {
	n := 1
	if engine == engineMariaDB {
		n = 2
	}
	parts := strings.Split(version, ".")
	return strings.Join(parts[:min(n, len(parts))], ".")
}

// findPlan is the database plan with this name, ignoring case.
func findPlan(tiers []client.PricingTier, name string) (*client.PricingTier, error) {
	var names []string
	for i := range tiers {
		if !isDatabase(tiers[i]) {
			continue
		}
		if strings.EqualFold(tiers[i].Name, name) {
			return &tiers[i], nil
		}
		names = append(names, tiers[i].Name)
	}
	return nil, fmt.Errorf("there is no database plan %q. Plans: %s", name, strings.Join(names, ", "))
}

// findImage is the newest engine image of the plan with this version: a major
// version ("17", "12.3") or a full one ("17.6", "12.3.3").
func findImage(tier *client.PricingTier, version string) (*client.DockerImage, error) {
	engine := engineOf(*tier)
	var match *client.DockerImage
	var matchVersion string
	var offered []string
	for i := range tier.DockerImages {
		v := imageVersion(tier.DockerImages[i].Version)
		offered = append(offered, v)
		if v != version && majorVersion(engine, v) != version {
			continue
		}
		if match == nil || versionLess(matchVersion, v) {
			match, matchVersion = &tier.DockerImages[i], v
		}
	}
	if match == nil {
		sort.Strings(offered)
		return nil, fmt.Errorf("plan %s can't run %s %s. It offers: %s", tier.Name, engineName(engine), version, strings.Join(offered, ", "))
	}
	return match, nil
}

func versionLess(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x < y
		}
	}
	return len(as) < len(bs)
}

// Regions by the city the API reports an instance's location as. Nuremberg is no
// longer sold but older databases may still report it.
var regionByCity = map[string]string{
	"falkenstein": "fsn1",
	"nuremberg":   "nbg1",
	"helsinki":    "hel1",
}

// regionOf is the region code (fsn1) for the location an instance reports (Falkenstein).
func regionOf(location string, locations []client.Location) string {
	for _, l := range locations {
		if strings.EqualFold(l.City, location) || strings.EqualFold(l.Name, location) {
			return l.Name
		}
	}
	if code, ok := regionByCity[strings.ToLower(location)]; ok {
		return code
	}
	return strings.ToLower(location)
}

// findLocation is the orderable location with this code (fsn1).
func findLocation(locations []client.Location, code string) (*client.Location, error) {
	var names []string
	for i := range locations {
		if strings.EqualFold(locations[i].Name, code) {
			return &locations[i], nil
		}
		names = append(names, locations[i].Name)
	}
	return nil, fmt.Errorf("databases can't be created in %q. Regions: %s", code, strings.Join(names, ", "))
}

// wholeGB rounds megabytes up to whole gigabytes, as the dashboard shows them.
func wholeGB(mb int64) int64 { return (mb + 1023) / 1024 }

// normalizeCIDR is the form the API stores a rule in: 203.0.113.7 → 203.0.113.7/32,
// 10.1.2.3/16 → 10.1.0.0/16.
func normalizeCIDR(input string) (string, error) {
	value := strings.TrimSpace(input)
	if !strings.Contains(value, "/") {
		addr, err := netip.ParseAddr(value)
		if err != nil {
			return "", fmt.Errorf("%q is not an IP address or CIDR range", input)
		}
		return netip.PrefixFrom(addr, addr.BitLen()).String(), nil
	}
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return "", fmt.Errorf("%q is not an IP address or CIDR range", input)
	}
	return prefix.Masked().String(), nil
}

func configureClient(data any, diags *diag.Diagnostics) *client.Client {
	if data == nil {
		return nil
	}
	c, ok := data.(*client.Client)
	if !ok {
		diags.AddError("Unexpected provider data", fmt.Sprintf("Expected *client.Client, got %T.", data))
		return nil
	}
	return c
}

// splitImportID parses "<database id>/<child id>".
func splitImportID(id, what string) (string, string, error) {
	parent, child, ok := strings.Cut(id, "/")
	if !ok || parent == "" || child == "" {
		return "", "", fmt.Errorf("import %s as <database id>/<%s id>, for example 42/7", what, what)
	}
	for _, part := range []string{parent, child} {
		if _, err := strconv.ParseInt(part, 10, 64); err != nil {
			return "", "", fmt.Errorf("import %s as <database id>/<%s id>, both numbers, for example 42/7", what, what)
		}
	}
	return parent, child, nil
}

// importChild sets database_id and id from an import ID like 42/7.
func importChild(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse, what string) {
	parent, child, err := splitImportID(req.ID, what)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("database_id"), parent)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), child)...)
}

// childUnreachable reports whether a database's roles and IP rules can't be reached
// in this status, and won't be until it changes (or for good): the API answers their
// routes only while it is active or in maintenance.
func childUnreachable(status string) bool {
	return status == "error" || status == "suspended" || status == "deleting"
}

// databaseGone tells a deleted database from one that is only not active: the roles
// and IP rules routes answer 404 for both, while the database itself still answers
// with its status (suspended, creating, error).
func databaseGone(ctx context.Context, c *client.Client, id string) (gone bool, status string, err error) {
	inst, err := c.GetInstance(ctx, id)
	if client.IsNotFound(err) {
		return true, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return false, inst.Status, nil
}

// isMariaDB reports, for a plan, whether the database with this id is a MariaDB. It is
// false when that can't be known yet (an id known only after apply) or read; the API
// then refuses what MariaDB doesn't have when the change is applied.
func isMariaDB(ctx context.Context, c *client.Client, id types.String) bool {
	if c == nil || id.IsNull() || id.IsUnknown() {
		return false
	}
	inst, err := c.GetInstance(ctx, id.ValueString())
	return err == nil && engineOf(inst.PricingTier) == engineMariaDB
}
