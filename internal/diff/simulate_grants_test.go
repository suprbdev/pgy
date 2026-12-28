package diff

import (
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func TestSimulateKeepsPublicGrantsThePlanLeaves(t *testing.T) {
	live := liveWithTable("ext.t", map[string]*LiveColumn{"a": {Type: "integer"}})
	live.CurrentUser = "owner"
	live.Schemas["ext"] = true
	live.TableGrants = map[string]map[string]map[string]bool{"ext.t": {"public": {"select": true, "insert": true}}}
	table := func(grants map[string][]string) *schema.Database {
		return &schema.Database{Tables: map[string]*schema.Table{"ext.t": {Name: "t", Grants: grants}}}
	}
	d := table(map[string][]string{"app": {"select"}})
	revoked := table(map[string][]string{"app": {"select"}, "public": {}})

	for _, c := range []struct {
		name   string
		opts   Options
		member bool
		first  string
		later  string
	}{
		{"covered", Options{}, false, `revoke insert, select on table "ext"."t" from public;`, ""},
		{"explicit", Options{PublicGrants: PublicExplicit}, false, "", `revoke insert, select on table "ext"."t" from public;`},
		{"external schema", Options{External: &schema.External{Schemas: []string{"ext"}}}, false, "", `revoke insert, select on table "ext"."t" from public;`},
		{"extension member", Options{}, true, `revoke insert on table "ext"."t" from public;`, `revoke select on table "ext"."t" from public;`},
		{"extension member, authoritative", Options{PublicGrants: PublicAuthoritative}, true, `revoke insert, select on table "ext"."t" from public;`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			live.ExtensionMembers, live.InitPrivs = nil, nil
			if c.member {
				live.ExtensionMembers = map[string]bool{"rel:ext.t": true}
				live.InitPrivs = map[string]map[string]map[string]bool{"rel:ext.t": {"public": {"select": true}}}
			}
			revokes := func(live *Live, d *schema.Database) string {
				stmts, _ := planGrantsWarned(live, withExternal(d, c.opts), c.opts.PublicGrants)
				var out []string
				for _, s := range stmts {
					if strings.HasPrefix(s, "revoke ") {
						out = append(out, s)
					}
				}
				return strings.Join(out, "\n")
			}
			if got := revokes(live, d); got != c.first {
				t.Errorf("first plan: want %q, got %q", c.first, got)
			}
			after := SimulateWith(live, d, c.opts)
			if got := revokes(after, d); got != "" {
				t.Errorf("the same plan again: want no revoke, got %q", got)
			}
			if got := revokes(after, revoked); got != c.later {
				t.Errorf("plan that lists public: want %q, got %q", c.later, got)
			}
		})
	}
}
