// Command migsum pins the migration files after the freeze: `freeze` writes migrations/migrations.sum once
// (the first-install day), `add` appends the files it does not list yet. Run it from the repository root.
package main

import (
	"log"
	"os"
	"strings"

	"new_project/internal/tools/migsum"
)

const migrationsDir = "migrations"

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: go run ./cmd/tools/migsum freeze|add")
	}
	switch os.Args[1] {
	case "freeze":
		files, err := migsum.Freeze(migrationsDir)
		if err != nil {
			log.Fatalf("migsum freeze: %v", err)
		}
		log.Printf("froze %d files into %s/%s; commit it: from now on every schema change is a new numbered file",
			len(files), migrationsDir, migsum.SumFile)
	case "add":
		files, err := migsum.Add(migrationsDir)
		if err != nil {
			log.Fatalf("migsum add: %v", err)
		}
		if len(files) == 0 {
			log.Println("nothing to add: every file is pinned")
			return
		}
		log.Printf("pinned %s", strings.Join(files, ", "))
	default:
		log.Fatalf("unknown command %q: use freeze or add", os.Args[1])
	}
}
