package models

// RequiredLanguages are the languages every MultiLang and MultiLangText must carry: the ONE place a
// project changes (the request validator reads it; the struct tags only bound the lengths). Default: the
// first language the template names. An empty list makes every language optional.
var RequiredLanguages = []Language{LangUz}

// value is the text of lang ("" for a language the type does not hold).
func (t texts) value(lang Language) string {
	switch lang {
	case LangUz:
		return t.uz
	case LangRu:
		return t.ru
	case LangEn:
		return t.en
	}
	return ""
}

func missingRequired(t texts) []Language {
	var out []Language
	for _, lang := range RequiredLanguages {
		if t.value(lang) == "" {
			out = append(out, lang)
		}
	}
	return out
}

// MissingRequired lists the RequiredLanguages without a text.
func (m MultiLang) MissingRequired() []Language { return missingRequired(texts{m.Uz, m.Ru, m.En}) }

// MissingRequired lists the RequiredLanguages without a text.
func (m MultiLangText) MissingRequired() []Language {
	return missingRequired(texts{m.Uz, m.Ru, m.En})
}
