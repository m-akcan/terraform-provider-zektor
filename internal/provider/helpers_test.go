package provider

import (
	"testing"

	"github.com/m-akcan/terraform-provider-zektor/internal/client"
)

func TestImageVersion(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io/cloudnative-pg/postgresql:17.6-standard-trixie": "17.6",
		"ghcr.io/cloudnative-pg/postgis:18.1-3.6-standard":       "18.1",
		"registry:5000/postgres":                                 "registry:5000/postgres",
		"postgres:latest":                                        "latest",
	} {
		if got := imageVersion(in); got != want {
			t.Errorf("imageVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFindImage(t *testing.T) {
	tier := &client.PricingTier{Name: "AKPG-5", DockerImages: []client.DockerImage{
		{ID: 1, Version: "x/postgresql:17.4-standard"},
		{ID: 2, Version: "x/postgresql:17.6-standard"},
		{ID: 3, Version: "x/postgresql:18.1-standard"},
	}}
	for version, want := range map[string]int64{"17": 2, "17.4": 1, "18": 3, "18.1": 3} {
		image, err := findImage(tier, version)
		if err != nil || image.ID != want {
			t.Errorf("findImage(%q) = %v, %v; want id %d", version, image, err, want)
		}
	}
	if _, err := findImage(tier, "1"); err == nil {
		t.Error("version 1 must not match 17 or 18")
	}
}

func TestNormalizeCIDR(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7":         "203.0.113.7/32",
		" 10.1.2.3/16 ":       "10.1.0.0/16",
		"2001:db8::1":         "2001:db8::1/128",
		"2001:db8:0:0:1::/64": "2001:db8::/64",
		"0.0.0.0/0":           "0.0.0.0/0",
	} {
		if got, err := normalizeCIDR(in); err != nil || got != want {
			t.Errorf("normalizeCIDR(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "10.0.0.256", "10.0.0.0/33", "office"} {
		if _, err := normalizeCIDR(bad); err == nil {
			t.Errorf("normalizeCIDR(%q) should fail", bad)
		}
	}
}

func TestRegionOf(t *testing.T) {
	locations := []client.Location{{Name: "fsn1", City: "Falkenstein"}, {Name: "hel1", City: "Helsinki"}}
	for in, want := range map[string]string{"Falkenstein": "fsn1", "Helsinki": "hel1", "Nuremberg": "nbg1", "fsn1": "fsn1"} {
		if got := regionOf(in, locations); got != want {
			t.Errorf("regionOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitImportID(t *testing.T) {
	if db, child, err := splitImportID("42/7", "role"); err != nil || db != "42" || child != "7" {
		t.Errorf("got %q %q %v", db, child, err)
	}
	for _, bad := range []string{"42", "42/", "/7", "a/7", "42/b"} {
		if _, _, err := splitImportID(bad, "role"); err == nil {
			t.Errorf("splitImportID(%q) should fail", bad)
		}
	}
}
