package app_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/app"
	"new_project/internal/core/config"
	"new_project/internal/core/server"
	"new_project/tests/internal/testutil"
)

// Several real modes in one process: http, task-worker and scheduler on one config, one database pool
// and one Redis. A task enqueued over HTTP (the dev worker ping) is processed by the worker of the same
// process; then the process stops cleanly.
func TestModes_CombinedHTTPWorkerSchedulerProcessesATask(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	cfg := *tdb.Config // APP_ENV=testing: dev-like, so the dev routes are mounted
	mr := miniredis.RunT(t)
	cfg.Redis = config.RedisConfig{Host: mr.Host(), Port: mr.Port()}

	r := startApp(t, &cfg, "http,task-worker,scheduler", app.Options{})
	assert.Equal(t, []app.Mode{app.ModeTaskWorker, app.ModeScheduler, app.ModeHTTP}, r.a.Modes)
	assert.Empty(t, r.a.Skipped)

	req, err := http.NewRequest(http.MethodPost, "http://"+r.addr+server.DevWorkerPingPath, nil)
	require.NoError(t, err)
	user, password := testutil.TestDevBasicAuth()
	req.SetBasicAuth(user, password)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.True(t, body.Success)
	require.NotEmpty(t, body.Data.TaskID)

	// The worker of this process takes it: the task reaches the completed set (kept by its retention).
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: mr.Addr()})
	t.Cleanup(func() { require.NoError(t, inspector.Close()) })
	require.Eventually(t, func() bool {
		info, err := inspector.GetTaskInfo("default", body.Data.TaskID)
		return err == nil && info.State == asynq.TaskStateCompleted
	}, readyBound, 20*time.Millisecond, "the dev ping task is processed by the worker of the same process")

	require.NoError(t, r.stop(), "a clean stop of every mode")
}
