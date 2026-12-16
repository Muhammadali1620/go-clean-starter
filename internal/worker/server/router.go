// Package server wires the task handlers into the worker's mux.
package server

import (
	"fmt"
	"log"
	"reflect"

	"github.com/hibiken/asynq"

	"new_project/internal/core/container"
	"new_project/internal/worker/handlers"
)

// RegisterAllHandlers registers every field of the generated WorkerHandlers struct. A field that
// is not a handlers.WorkerTask is a programming error (the mode refuses to start).
func RegisterAllHandlers(mux *asynq.ServeMux, workerHandlers container.WorkerHandlers) error {
	v := reflect.ValueOf(workerHandlers)
	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		if field.Kind() == reflect.Pointer && field.IsNil() {
			continue
		}
		task, ok := field.Interface().(handlers.WorkerTask)
		if !ok {
			return fmt.Errorf("worker handler %s does not implement WorkerTask", v.Type().Field(i).Name)
		}
		mux.Handle(task.TaskType(), task)
		log.Printf("registered worker handler for task %s", task.TaskType())
	}
	return nil
}
