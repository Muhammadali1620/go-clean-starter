package redistls_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"new_project/internal/app"
	"new_project/internal/core/config"
	"new_project/internal/core/server"
	"new_project/internal/worker/client"
	"new_project/tests/internal/testutil"
)

// readyBound bounds every wait for a fact (generous: a loaded machine).
const readyBound = 60 * time.Second

func asynqOpt(cfg config.RedisConfig) asynq.RedisClientOpt {
	return asynq.RedisClientOpt{Addr: cfg.Addr(), TLSConfig: cfg.TLSConfig()}
}

// asynq over the same TLS configuration accepts and refuses the same servers as go-redis.
func TestRedisTLS_Asynq(t *testing.T) {
	t.Parallel()
	for _, tc := range tlsCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			d := client.NewRedisTaskDistributor(asynqOpt(tc.redis))
			_, err := client.EnqueueDevPing(context.Background(), d)
			tc.check(t, err)
			require.NoError(t, d.Close())
		})
	}
}

// The app's own wiring (go-redis, the asynq client, worker and scheduler) over TLS: a task enqueued over
// HTTP is processed by the app's worker, then the process stops cleanly.
func TestRedisTLS_AppProcessesATask(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	cfg := *tdb.Config
	cfg.Redis = config.RedisConfig{Host: certHost, Port: startRedis(t, trusted).Port(), TLS: true}
	sel, err := app.ParseModes("http,task-worker,scheduler")
	require.NoError(t, err)
	ready := make(chan string, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, err := app.New(ctx, &cfg, sel, app.Options{HTTPAddr: "127.0.0.1:0", OnReady: func(_ app.Mode, addr string) { ready <- addr }})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	addr := ""
	for range 3 {
		select {
		case a := <-ready:
			addr += a // only http has one
		case err := <-done:
			t.Fatalf("the app stopped before every mode was ready: %v", err)
		case <-time.After(readyBound):
			t.Fatalf("not every mode was ready within %s", readyBound)
		}
	}

	req, err := http.NewRequest(http.MethodPost, "http://"+addr+server.DevWorkerPingPath, nil)
	require.NoError(t, err)
	user, password := testutil.TestDevBasicAuth()
	req.SetBasicAuth(user, password)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	var body struct {
		Data struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusAccepted, resp.StatusCode, "the app's own asynq client enqueues over TLS")
	inspector := asynq.NewInspector(asynqOpt(cfg.Redis))
	t.Cleanup(func() { require.NoError(t, inspector.Close()) })
	require.Eventually(t, func() bool {
		info, err := inspector.GetTaskInfo("default", body.Data.TaskID)
		return err == nil && info.State == asynq.TaskStateCompleted
	}, readyBound, 20*time.Millisecond, "the worker processes the task over TLS")

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(readyBound):
		t.Fatalf("the app did not stop within %s", readyBound)
	}
	require.NoError(t, a.Close())
}
