package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/m-akcan/terraform-provider-zektor/internal/provider"
)

// Generates docs/ from the schema and the examples/ and templates/ folders.
//go:generate go run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs generate --provider-name zektor

// version is set by goreleaser at release.
var version = "dev"

func main() {
	var debug bool
	flag.BoolVar(&debug, "debug", false, "run the provider with support for debuggers like delve")
	flag.Parse()

	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{
		Address: "registry.terraform.io/m-akcan/zektor",
		Debug:   debug,
	})
	if err != nil {
		log.Fatal(err.Error())
	}
}
