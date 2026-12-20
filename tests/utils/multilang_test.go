package utils_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/server"
	"new_project/internal/models"
)

type multiLangReq struct {
	Name models.MultiLang      `json:"name"`
	Body *models.MultiLangText `json:"body"`
}

// The required languages come from models.RequiredLanguages (one list): a missing one is a 400 naming
// it, for a nested and a pointer field; an optional one may be missing; the length tags still apply.
func TestMultiLang_RequiredLanguagesFromOneList(t *testing.T) {
	t.Parallel()
	require.Equal(t, []models.Language{models.LangUz}, models.RequiredLanguages, "the template's default")
	v := server.NewCustomValidator()

	assert.NoError(t, v.Validate(&multiLangReq{Name: models.MultiLang{Uz: "Salom"}}), "only the required language")
	assert.NoError(t, v.Validate(&multiLangReq{Name: models.MultiLang{Uz: "Salom"}, Body: &models.MultiLangText{Uz: "Tavsif", En: "Text"}}))

	err := v.Validate(&multiLangReq{Name: models.MultiLang{Ru: "Privet", En: "Hello"}})
	require.Error(t, err)
	assert.True(t, models.IsErrorType(err, models.ErrorTypeValidation))
	assert.Contains(t, err.Error(), "field 'uz' is required")

	err = v.Validate(&multiLangReq{Name: models.MultiLang{Uz: "Salom"}, Body: &models.MultiLangText{En: "Text"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "field 'uz' is required", "a pointer field is checked too")

	err = v.Validate(&multiLangReq{Name: models.MultiLang{Uz: strings.Repeat("a", 256)}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot exceed 255")

	assert.Equal(t, []models.Language{models.LangUz}, models.MultiLang{En: "x"}.MissingRequired())
	assert.Empty(t, models.MultiLangText{Uz: "x"}.MissingRequired())
}
