package schema_test

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"

	"new_project/tests/internal/testutil"
)

// The `default:` tag audit. bun writes DEFAULT on INSERT for the zero value of a field tagged
// `default:` (see bun_default_tag_test.go), so a field whose zero value is meaningful (false, 0,
// "") must not carry the tag: only fields whose zero value is never valid may keep it, each listed
// below with its reason.

// defaultTagAllowlist lists the non-nullzero fields that may keep a `default:` tag: their Go zero
// value is never a valid value (an empty status, a zero quantity or TTL), so DEFAULT on insert
// cannot replace a meaningful value.
var defaultTagAllowlist = map[string]string{}

func TestDefaultTags_OnlyWhereZeroIsInvalid(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	seen := map[string]bool{}
	for _, model := range allModels {
		table := tdb.DB.Table(reflect.TypeOf(model).Elem())
		for _, f := range table.Fields {
			if f.SQLDefault == "" || f.NullZero {
				continue // no tag, or nullzero: zero means NULL/DEFAULT by design (timestamps)
			}
			key := modelName(model) + "." + f.Name
			seen[key] = true
			_, ok := defaultTagAllowlist[key]
			assert.Truef(t, ok, "%s is tagged `default:` without nullzero: its zero value would be inserted as DEFAULT; "+
				"remove the tag and write the value explicitly, or justify it in defaultTagAllowlist", key)
		}
	}
	for key, reason := range defaultTagAllowlist {
		assert.True(t, seen[key] && reason != "", "stale or unexplained defaultTagAllowlist entry %s", key)
	}
}
