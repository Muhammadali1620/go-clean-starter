// Package services is the business layer of the core application: no echo, no HTTP status codes,
// no SQL (repositories only). Each service has an @inject constructor. Feature code that can be
// removed as a whole lives in internal/modules/<name> instead.
package services
