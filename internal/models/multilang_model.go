package models

// Language is a supported content language.
type Language string

// The supported languages.
const (
	LangUz Language = "uz"
	LangRu Language = "ru"
	LangEn Language = "en"
)

// MultiLang is a short text in the supported languages (a name, a title). The languages it must carry
// are RequiredLanguages (multilang_langs.go), checked by the request validator.
type MultiLang struct {
	Uz string `json:"uz" validate:"omitempty,max=255" example:"Salom"`
	Ru string `json:"ru,omitempty" validate:"omitempty,max=255" example:"Privet"`
	En string `json:"en,omitempty" validate:"omitempty,max=255" example:"Hello"`
}

// MultiLangText is a longer text in the supported languages (a description). The languages it must carry
// are RequiredLanguages, checked by the request validator.
type MultiLangText struct {
	Uz string `json:"uz" validate:"omitempty,max=2048" example:"Tavsif"`
	Ru string `json:"ru,omitempty" validate:"omitempty,max=2048" example:"Opisanie"`
	En string `json:"en,omitempty" validate:"omitempty,max=2048" example:"Description"`
}

// texts are the language values of a multilingual text.
type texts struct{ uz, ru, en string }

// resolve returns the text in lang, falling back to Uzbek, then Russian, then English.
func (t texts) resolve(lang Language) string {
	switch lang {
	case LangRu:
		if t.ru != "" {
			return t.ru
		}
	case LangEn:
		if t.en != "" {
			return t.en
		}
	}
	for _, v := range []string{t.uz, t.ru, t.en} {
		if v != "" {
			return v
		}
	}
	return ""
}

func (t texts) toMap() map[string]string {
	return map[string]string{string(LangUz): t.uz, string(LangRu): t.ru, string(LangEn): t.en}
}

func textsFromMap(m map[string]string) texts {
	return texts{uz: m[string(LangUz)], ru: m[string(LangRu)], en: m[string(LangEn)]}
}

// Resolve returns the text in lang, with the fallback of texts.resolve.
func (m MultiLang) Resolve(lang Language) string { return texts{m.Uz, m.Ru, m.En}.resolve(lang) }

// ToMap returns the texts keyed by language code.
func (m MultiLang) ToMap() map[string]string { return texts{m.Uz, m.Ru, m.En}.toMap() }

// ToMapOrNil is ToMap, or nil for a nil m.
func (m *MultiLang) ToMapOrNil() map[string]string {
	if m == nil {
		return nil
	}
	return m.ToMap()
}

// MultiLangFromMap builds a MultiLang from texts keyed by language code; nil for a nil map.
func MultiLangFromMap(m map[string]string) *MultiLang {
	if m == nil {
		return nil
	}
	t := textsFromMap(m)
	return &MultiLang{Uz: t.uz, Ru: t.ru, En: t.en}
}

// Resolve returns the text in lang, with the fallback of texts.resolve.
func (m MultiLangText) Resolve(lang Language) string { return texts{m.Uz, m.Ru, m.En}.resolve(lang) }

// ToMap returns the texts keyed by language code.
func (m MultiLangText) ToMap() map[string]string { return texts{m.Uz, m.Ru, m.En}.toMap() }

// ToMapOrNil is ToMap, or nil for a nil m.
func (m *MultiLangText) ToMapOrNil() map[string]string {
	if m == nil {
		return nil
	}
	return m.ToMap()
}

// MultiLangTextFromMap builds a MultiLangText from texts keyed by language code; nil for a nil map.
func MultiLangTextFromMap(m map[string]string) *MultiLangText {
	if m == nil {
		return nil
	}
	t := textsFromMap(m)
	return &MultiLangText{Uz: t.uz, Ru: t.ru, En: t.en}
}
