package integration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/schema"
)

// assertAddsColumns creates table SCH.t (id integer primary key) with one
// row, applies the plan that brings it to the YAML y and fails unless the
// plan applies and a second plan is empty.
func assertAddsColumns(t *testing.T, y string) {
	t.Helper()
	pool := connect(t)
	ctx := context.Background()
	sch := freshSchema(t, pool)
	if _, err := pool.Exec(ctx, `create table "`+sch+`".t (id integer primary key); insert into "`+sch+`".t values (1)`); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "s.yml")
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(y, "SCH", sch)), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := schema.LoadAndMerge([]string{p})
	if err != nil {
		t.Fatal(err)
	}
	if s, err := applyAsMigrations(ctx, pool, diff.Plan(introspect(t, pool, d), d, false)); err != nil {
		t.Fatalf("apply %q: %v", s, err)
	}
	if sql := diff.Render(diff.Plan(introspect(t, pool, d), d, true)); sql != "" {
		t.Errorf("second plan not empty:\n%s", sql)
	}
}

func TestIntegrationAddColumnGeneratedAfterItsInput(t *testing.T) {
	assertAddsColumns(t, `
schema SCH:
  table t:
    columns:
      id: {type: integer, primaryKey: true}
      a_generated: {type: integer, generated: "z_plain * 2"}
      b_quoted: {type: integer, generated: "\"z other\" + length('z_plain')"}
      z_plain: {type: integer, default: 0}
      z other: {type: integer, default: 1}
`)
}

func TestIntegrationAddColumnVirtualAfterTwoInputs(t *testing.T) {
	requireServerVersion(t, 180000)
	assertAddsColumns(t, `
schema SCH:
  table t:
    columns:
      id: {type: integer, primaryKey: true}
      a_total: {type: integer, generated: "x_price * y_qty", virtual: true}
      x_price: {type: integer, default: 3}
      y_qty: {type: integer, default: 2}
`)
}
