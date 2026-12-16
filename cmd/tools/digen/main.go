// Command digen regenerates the DI container. Run it from anywhere inside the repository after
// adding or changing an @inject constructor:
//
//	go run ./cmd/tools/digen
package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"

	"new_project/internal/tools/digen"
)

func main() {
	root, err := repoRoot()
	if err != nil {
		log.Fatalf("digen: %v", err)
	}
	if err := digen.Run(digen.Options{Root: root}); err != nil {
		log.Fatalf("digen: %v", err)
	}
	log.Println("digen: container generated")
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
