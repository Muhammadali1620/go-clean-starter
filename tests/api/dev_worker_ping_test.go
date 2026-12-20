package server_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/server"
	"new_project/internal/worker/tasks"
	"new_project/tests/internal/testutil"
)

// POST /dev/worker-ping (the worker module's dev route): mounted with the dev routes only, behind the dev
// basic auth; it enqueues one dev:ping task and answers its id.

func basicAuth(user, password string) map[string]string {
	return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))}
}

func TestDevWorkerPing_NeedsBasicAuth(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	user, password := testutil.TestDevBasicAuth()
	for name, headers := range map[string]map[string]string{
		"none":           nil,
		"wrong password": basicAuth(user, password+"x"),
		"wrong user":     basicAuth(user+"x", password),
	} {
		resp := srv.DoWithHeaders(t, http.MethodPost, server.DevWorkerPingPath, "", headers, nil)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, name)
	}
	assert.Empty(t, app.Distributor().Tasks(), "nothing enqueued without the dev credentials")
}

func TestDevWorkerPing_NotMountedWhenDevEndpointsOff(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t, testutil.WithAppEnv(config.EnvProduction), testutil.WithDevEndpoints(false))
	srv := testutil.NewHTTPServer(t, app)
	user, password := testutil.TestDevBasicAuth()
	resp := srv.DoWithHeaders(t, http.MethodPost, server.DevWorkerPingPath, "", basicAuth(user, password), nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Empty(t, app.Distributor().Tasks())
}

func TestDevWorkerPing_EnqueuesOneTask(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	user, password := testutil.TestDevBasicAuth()
	resp := srv.DoWithHeaders(t, http.MethodPost, server.DevWorkerPingPath, "", basicAuth(user, password), nil)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(resp.Body))
	var body struct {
		Success bool                         `json:"success"`
		Data    server.DevWorkerPingResponse `json:"data"`
	}
	resp.JSON(t, &body)
	require.True(t, body.Success)
	require.NotEmpty(t, body.Data.TaskID)

	got := app.Distributor().TasksOf(tasks.TypeDevPing)
	require.Len(t, got, 1)
	var payload tasks.DevPingPayload
	require.NoError(t, json.Unmarshal(got[0].Payload, &payload))
	assert.Equal(t, body.Data.TaskID, payload.ID, "the payload carries the answered id")
	assert.Equal(t, 2, got[0].Options, "the task id and the retention")

	again := srv.DoWithHeaders(t, http.MethodPost, server.DevWorkerPingPath, "", basicAuth(user, password), nil)
	require.Equal(t, http.StatusAccepted, again.StatusCode)
	var second struct {
		Data server.DevWorkerPingResponse `json:"data"`
	}
	again.JSON(t, &second)
	assert.NotEqual(t, body.Data.TaskID, second.Data.TaskID, "every ping is a new task")
	assert.Len(t, app.Distributor().TasksOf(tasks.TypeDevPing), 2)
}

func TestDevWorkerPing_QueueFailureIs503(t *testing.T) {
	t.Parallel()
	app := testutil.NewApp(t)
	srv := testutil.NewHTTPServer(t, app)
	app.Distributor().FailNext(1, errors.New("redis: connection refused"))
	user, password := testutil.TestDevBasicAuth()
	resp := srv.DoWithHeaders(t, http.MethodPost, server.DevWorkerPingPath, "", basicAuth(user, password), nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(resp.Body))
	assert.Contains(t, string(resp.Body), "SERVICE_UNAVAILABLE")
	assert.NotContains(t, string(resp.Body), "connection refused", "the cause stays in the log")
}
