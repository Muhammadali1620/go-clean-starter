// Package tasks holds the background task types and their payloads: one file per task.
package tasks

// TypeDevPing is the worker smoke check: POST /dev/worker-ping (dev routes only) enqueues it and the
// worker logs it. It proves that a process enqueues and a worker processes, end to end.
const TypeDevPing = "dev:ping"

// DevPingPayload is the payload of TypeDevPing.
type DevPingPayload struct {
	// ID is the task id the dev route answered with.
	ID string `json:"id"`
}
