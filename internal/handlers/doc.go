// Package handlers is the HTTP layer of the core application: echo handlers that bind and
// validate a request DTO, call one service and write the response. No business logic, no SQL,
// no models in requests. Each handler has an @inject constructor and complete swagger godoc.
// Feature code that can be removed as a whole lives in internal/modules/<name> instead.
package handlers
