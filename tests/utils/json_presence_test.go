package utils_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/dto"
)

type presenceRequest struct {
	Text             *string `json:"text"`
	dto.JSONPresence `json:"-"`
}

func (r *presenceRequest) UnmarshalJSON(b []byte) error {
	type plain presenceRequest
	if err := json.Unmarshal(b, (*plain)(r)); err != nil {
		return err
	}
	p, err := dto.RecordPresence(b)
	r.JSONPresence = p
	return err
}

// An omitted field, an explicit null and a value are three different answers.
func TestJSONPresence_OmittedNullAndValue(t *testing.T) {
	t.Parallel()
	var omitted, null, value presenceRequest
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	require.NoError(t, json.Unmarshal([]byte(`{"text":null}`), &null))
	require.NoError(t, json.Unmarshal([]byte(`{"TEXT":"x"}`), &value))
	assert.False(t, omitted.Has("text"))
	assert.True(t, null.Has("text"))
	assert.Nil(t, null.Text)
	assert.True(t, value.Has("text"), "keys match case-insensitively, like encoding/json")
	require.NotNil(t, value.Text)
	assert.Equal(t, "x", *value.Text)
	_, err := dto.RecordPresence([]byte(`{`))
	assert.Error(t, err)
}
