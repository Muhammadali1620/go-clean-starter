package deploy_test

// The backups module's part of the server compose file (docs/server_deploy.md "Backups"). This file goes with the
// module (MODULARITY.md).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
)

func init() {
	moduleComposeServices = append(moduleComposeServices, "backup", "backup-copy")
}

// TestServerCompose_Backup: the dump runs in the SAME PostgreSQL image as the database (pg_dump and pg_restore move
// with the server) with only the PG* and BACKUP_* variables; the copy runs in a pinned rclone with ONLY
// env/backup.env, on its own network (it cannot reach the database or Redis); both mount the script folder
// read-only (it is also the lock between dumps and schema changes) and the backup folder.
func TestServerCompose_Backup(t *testing.T) {
	t.Parallel()
	c := readServerCompose(t, "docker-compose.yml")
	b, cp := c.Services["backup"], c.Services["backup-copy"]

	assert.Equal(t, c.Services["postgres-db"].Image, b.Image, "pg_dump / pg_restore come from the database's image")
	assert.Equal(t, []string{"sh", "/backup/backup.sh"}, b.Entrypoint)
	assert.Equal(t, []any{"loop"}, b.Command)
	assert.Empty(t, b.EnvFile, "the dump service never gets an env file")
	assert.Equal(t, []string{"BACKUP_KEEP_LOCAL", "BACKUP_RETRIES", "BACKUP_RETRY_MINUTES", "BACKUP_TIME", "BACKUP_TZ",
		"PGDATABASE", "PGHOST", "PGPASSWORD", "PGPORT", "PGSSLMODE", "PGUSER", "TZ"}, sortedKeys(b.Environment))
	assert.Equal(t, "require", b.Environment["PGSSLMODE"])
	assert.Equal(t, "postgres-db", b.Environment["PGHOST"])
	assert.Equal(t, "UTC", b.Environment["TZ"], "every time the backup writes is UTC")
	assert.Equal(t, "${BACKUP_TZ:-UTC}", b.Environment["BACKUP_TZ"], "the zone of BACKUP_TIME only; UTC unless the project sets its own")
	assert.Equal(t, "${BACKUP_TIME:-04:00}", b.Environment["BACKUP_TIME"])
	assert.Equal(t, interpolated("POSTGRES_PASSWORD"), b.Environment["PGPASSWORD"])
	assert.Equal(t, []string{"./backup:/backup:ro", "./.volumes/backups:/backups"}, b.Volumes)
	assert.Equal(t, []string{"backup_db"}, b.Networks, "the dump reaches the database only, never Redis or the app")
	assert.Equal(t, []string{"backend", "backup_db"}, c.Services["postgres-db"].Networks)
	assert.Equal(t, "service_healthy", b.DependsOn["postgres-db"]["condition"])
	assert.Empty(t, b.Ports)

	assert.Regexp(t, `^rclone/rclone:[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}$`, cp.Image, "rclone pinned by version and digest")
	assert.Equal(t, []string{"sh", "/backup/backup.sh"}, cp.Entrypoint)
	assert.Equal(t, []any{"copy-loop"}, cp.Command)
	assert.Equal(t, []string{"./../env/backup.env"}, cp.EnvFile, "ONLY env/backup.env (never env/.env)")
	assert.Equal(t, map[string]string{"TZ": "UTC"}, cp.Environment)
	assert.Equal(t, []string{"./backup:/backup:ro", "./.volumes/backups:/backups", "./.volumes/backups/local:/backups/local:ro"}, cp.Volumes,
		"the internet-facing copy only READS the dumps")
	assert.Equal(t, []string{"backup_out"}, cp.Networks, "no route to the database or Redis")
	assert.Empty(t, cp.DependsOn)
	assert.Empty(t, cp.Ports)
	for n, s := range c.Services {
		if n != "backup" && n != "postgres-db" {
			assert.NotContains(t, s.Networks, "backup_db", n)
		}
		if n != "backup-copy" {
			assert.NotContains(t, s.Networks, "backup_out", n)
			assert.NotContains(t, s.EnvFile, "./../env/backup.env", n)
		}
	}
	assert.Contains(t, c.Networks, "backup_out")
	assert.Contains(t, c.Networks, "backup_db")
}

// TestServerCompose_BackupStatusMount: the api (the process that runs the backup checker) gets the status folder
// read-only, at the app's built-in BACKUP_STATUS_DIR, and nothing else of the backups (never the dumps); no other
// app part mounts anything of the backups.
func TestServerCompose_BackupStatusMount(t *testing.T) {
	t.Parallel()
	c := readServerCompose(t, "docker-compose.yml")
	statusMount := "./.volumes/backups/status:" + config.DefaultBackupStatusDir + ":ro"
	assert.Equal(t, []string{"uploads:/app/uploads", "./../secrets:/app/secrets:ro", statusMount},
		c.Services["api"].Volumes, "the api's whole volume list: the status folder read-only, nothing more")
	for n, s := range c.Services {
		for _, v := range s.Volumes {
			if strings.HasPrefix(v, "./.volumes/backups/status") {
				assert.Equal(t, "api", n, "%s mounts the status folder", n)
			}
			if n != "api" && n != "backup" && n != "backup-copy" {
				assert.NotContains(t, v, "backups", "%s never mounts the backups", n)
				assert.False(t, strings.HasPrefix(v, "./.volumes:") || strings.HasPrefix(v, ".:") || strings.HasPrefix(v, "./:"),
					"%s mounts a parent folder of the backups: %s", n, v)
			}
		}
	}
	// The mount point is the built-in BACKUP_STATUS_DIR, so the compose file sets no variable for it.
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "docker-compose.yml"))
	require.NoError(t, err)
	assert.NotContains(t, string(b), "BACKUP_STATUS_DIR")
}
