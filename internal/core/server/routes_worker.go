package server

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/container"
	"new_project/internal/core/middleware"
	"new_project/internal/dto"
	"new_project/internal/models"
	"new_project/internal/worker/client"
)

// DevWorkerPingPath is the worker smoke check route (dev routes only).
const DevWorkerPingPath = "/dev/worker-ping"

// The worker module's dev route: POST /dev/worker-ping enqueues one dev:ping task, which the worker logs.
// Mounted only when the dev routes are, behind the dev basic auth (per route). Remove this file with the
// worker module.
func init() {
	registerRoutes(func(e *echo.Echo, _ *echo.Group, c *container.Container) {
		if !c.Config.DevEndpointsEnabled() {
			return
		}
		h := devWorkerPing{distributor: c.Deps.Distributor}
		e.POST(DevWorkerPingPath, h.Ping, middleware.BasicAuth(c.Config.Dev.BasicAuthUser, c.Config.Dev.BasicAuthPassword))
	})
}

// DevWorkerPingResponse is the answer of the dev worker ping.
type DevWorkerPingResponse struct {
	// TaskID is the id of the enqueued dev:ping task; the worker logs "dev ping task processed: <id>".
	TaskID string `json:"task_id" example:"3f8a7c1e-2b9d-4c55-9a7e-1d2c3b4a5f60"`
}

type devWorkerPing struct {
	distributor client.TaskDistributor
}

// Ping enqueues one dev:ping task.
//
//	@Summary		Enqueue a worker smoke check (dev only)
//	@Description	Enqueues one dev:ping task; a running task-worker logs "dev ping task processed: <task_id>". Mounted only in a development-like environment (or with ENABLE_DEV_ENDPOINTS), behind the dev basic auth.
//	@Tags			Dev
//	@Produce		json
//	@Success		202	{object}	dto.BaseResponse[DevWorkerPingResponse]
//	@Failure		401	{object}	dto.ErrorResponse	"missing or wrong basic auth"
//	@Failure		500	{object}	dto.ErrorResponse	"INTERNAL_ERROR"
//	@Failure		503	{object}	dto.ErrorResponse	"SERVICE_UNAVAILABLE: the task queue is not reachable (or not configured)"
//	@Router			/dev/worker-ping [post]
//	@Security		BasicAuth
func (h devWorkerPing) Ping(c echo.Context) error {
	id, err := client.EnqueueDevPing(c.Request().Context(), h.distributor)
	if err != nil {
		return models.NewAppErrorWrap(models.ErrorTypeServiceUnavailable, models.ErrCodeServiceUnavailable,
			"the task queue is unavailable", err)
	}
	return c.JSON(http.StatusAccepted, dto.NewResponse(DevWorkerPingResponse{TaskID: id}, true))
}
