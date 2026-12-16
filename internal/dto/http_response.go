package dto

// BaseResponse is the standard generic response wrapper for all API responses.
type BaseResponse[T any] struct {
	Success bool   `json:"success" example:"true"`
	Code    string `json:"code,omitempty" example:""`
	Message string `json:"message,omitempty" example:""`
	Data    T      `json:"data,omitempty"`
}

// ErrorResponse is the body of every error answer (the swagger schema of a failure): success is
// false, code is the machine-readable error code, message is for humans.
type ErrorResponse struct {
	Success bool   `json:"success" example:"false"`
	Code    string `json:"code" example:"VALIDATION_FAILED"`
	Message string `json:"message" example:"field 'name' is required"`
}

// PaginatedData holds the list of items and pagination metadata.
type PaginatedData[T any] struct {
	TotalCount int `json:"total_count" example:"42"`
	Page       int `json:"page" example:"1"`
	PageSize   int `json:"page_size" example:"10"`
	Items      []T `json:"items"`
}

// NewResponse creates a standard success response with generic data.
func NewResponse[T any](data T, success bool) BaseResponse[T] {
	return BaseResponse[T]{
		Success: success,
		Data:    data,
	}
}

// NewErrorResponse creates an error response with an explicit client error code.
func NewErrorResponse(code, message string) ErrorResponse {
	return ErrorResponse{
		Success: false,
		Code:    code,
		Message: message,
	}
}

// NewPaginatedResponse creates a standard paginated response.
// Crucial: Guarantee that Items is NEVER serialized as null in JSON (always [] if empty/nil).
func NewPaginatedResponse[T any](items []T, total, limit, offset int) BaseResponse[PaginatedData[T]] {
	if items == nil {
		items = make([]T, 0)
	}

	currentPage := 1
	if limit > 0 {
		currentPage = (offset / limit) + 1
	}

	return BaseResponse[PaginatedData[T]]{
		Success: true,
		Data: PaginatedData[T]{
			TotalCount: total,
			Page:       currentPage,
			PageSize:   limit,
			Items:      items,
		},
	}
}
