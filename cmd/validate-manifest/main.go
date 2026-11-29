// Command validate-manifest checks a release candidate against the SDK's source
// manifest and catalog presentation contracts before the catalog is mutated.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func main() {
	path := flag.String("manifest", "", "source manifest path")
	source := flag.String("source-url", "", "canonical producing repository URL")
	output := flag.String("output", "", "optional normalized catalog manifest path")
	flag.Parse()
	if err := validate(*path, *source, *output); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func validate(path, source, output string) error {
	if path == "" || source == "" {
		return fmt.Errorf("manifest and source-url are required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	manifest, err := publicmanifest.Load(data)
	if err != nil {
		return err
	}
	if err := publicmanifest.ValidateCatalogPresentation(manifest, source); err != nil {
		return err
	}
	if output == "" {
		return nil
	}
	// The host reads the catalog with encoding/json, which requires numeric
	// enum and int64 values rather than protojson's enum names and strings.
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(output, append(encoded, '\n'), 0o600)
}
