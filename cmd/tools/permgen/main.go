// Command permgen writes the access module's permission codes: the repeatable seed
// (migrations/repeatable/permissions_seed.sql) and the typed constants
// (internal/modules/access/permission_code_gen.go). Run it from anywhere inside the repository after
// adding or changing a model, then `./ops migrate`:
//
//	go run ./cmd/tools/permgen
//
// It deliberately imports nothing of the application: it writes a file the application compiles, so it
// must build while that file is missing or stale.
package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"

	"new_project/internal/tools/permgen"
)

func main() {
	root, err := repoRoot()
	if err != nil {
		log.Fatalf("permgen: %v", err)
	}
	seed, n, err := permgen.Run(root)
	if err != nil {
		log.Fatalf("permgen: %v", err)
	}
	log.Printf("permgen: %d permission codes in %s and %s", n, seed, permgen.ConstantsFile)
}

// repoRoot walks up from the working directory to the folder that holds go.mod.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found above the working directory")
		}
		dir = parent
	}
}
