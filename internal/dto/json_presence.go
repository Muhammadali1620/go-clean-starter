package dto

import (
	"encoding/json"
	"strings"
)

// JSONPresence records which top-level keys a JSON request object carried, so a partial update
// can tell an omitted field (keep the stored value) from an explicit null (clear it), which a
// pointer field alone cannot. The request's field types and validate tags stay as they are, so the
// bind and limit guards see the same fields.
//
// Use it from the request type's UnmarshalJSON:
//
//	type UpdateNoteRequest struct {
//		Text *string `json:"text" validate:"omitempty,max=500" example:"hello"`
//		dto.JSONPresence `json:"-"`
//	}
//
//	func (r *UpdateNoteRequest) UnmarshalJSON(b []byte) error {
//		type plain UpdateNoteRequest
//		if err := json.Unmarshal(b, (*plain)(r)); err != nil {
//			return err
//		}
//		p, err := dto.RecordPresence(b)
//		r.JSONPresence = p
//		return err
//	}
//
// Keys are recorded lower-cased because encoding/json matches object keys to fields
// case-insensitively; with a duplicate key json keeps the last value and the key is present either
// way, so presence and value always agree.
type JSONPresence struct {
	keys map[string]bool
}

// Has reports whether the request object carried the key (whatever its value, null included).
func (p JSONPresence) Has(key string) bool {
	return p.keys[strings.ToLower(key)]
}

// RecordPresence reads the top-level keys of a JSON object. A body that is not an object (null)
// records nothing; a malformed body is an error.
func RecordPresence(b []byte) (JSONPresence, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return JSONPresence{}, err
	}
	keys := make(map[string]bool, len(raw))
	for k := range raw {
		keys[strings.ToLower(k)] = true
	}
	return JSONPresence{keys: keys}, nil
}
