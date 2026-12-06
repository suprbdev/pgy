package db

import (
	"reflect"
	"testing"
)

func TestExpressionNamesSkipsLiteralsFunctionsAndTypes(t *testing.T) {
	for expr, want := range map[string][]string{
		"z_plain * 2":                         {"z_plain"},
		`"Z Plain" + "a""b" + Lower_Case`:     {"Z Plain", `a"b`, "lower_case"},
		`upper('z_plain' || x) || y::text`:    {"x", "y"},
		`coalesce(a, E'it\'s b') -- c`:        {"a"},
		`pg_catalog.lower (n) || $$ d $$`:     {"pg_catalog", "n"},
		`cast(q as integer) /* r */ + s::"t"`: {"q", "as", "integer", "s"},
		`case when a then b end`:              {"case", "when", "a", "then", "b", "end"},
	} {
		if got := ExpressionNames(expr); !reflect.DeepEqual(got, want) {
			t.Errorf("ExpressionNames(%q) = %q, want %q", expr, got, want)
		}
	}
}
