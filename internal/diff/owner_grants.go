package diff

import (
	"slices"
	"strings"

	"github.com/suprbdev/pgy/internal/schema"
)

// grantChunk is what a grants block plans for one object: the statements
// that revoke and those that grant. schema is set for the block of a schema.
type grantChunk struct {
	schema          string
	revokes, grants []string
}

// orderGrants returns the statements of chunks in the order they run around
// owners, the ALTER ... OWNER TO statements of objects in schemas, and
// restores, later statements that also hand objects to roles. PostgreSQL
// requires the new owner of an object to have CREATE on its schema, unless a
// superuser runs the statement, so
//
//   - first holds the grants on the schemas in which owners hands over an
//     object, to run before owners;
//   - then holds the other statements, to run after owners, every REVOKE
//     ahead of every GRANT;
//   - last holds the revokes on the schemas in which restores hands over an
//     object, to run after restores.
//
// A REVOKE ... CASCADE on a schema takes away grants that its GRANT
// statements give back, so those run after it even when they are in first
// already.
func orderGrants(chunks []grantChunk, owners, restores []string) (first, then, last []string) {
	handed, restored := ownerChanges(owners), ownerChanges(restores)
	var revokes, grants []string
	for _, c := range chunks {
		early := c.schema != "" && len(handed[c.schema]) > 0
		late := c.schema != "" && len(restored[c.schema]) > 0
		cascades := slices.ContainsFunc(c.revokes, func(s string) bool { return strings.HasSuffix(s, " cascade;") })
		if early {
			first = append(first, c.grants...)
		}
		if late {
			last = append(last, setRoleRevokesFirst(c.revokes)...)
			if cascades {
				last = append(last, c.grants...)
			}
		} else {
			revokes = append(revokes, c.revokes...)
		}
		if !early || cascades && !late {
			grants = append(grants, c.grants...)
		}
	}
	return first, append(setRoleRevokesFirst(revokes), grants...), last
}

// ownerChanges returns the ALTER ... OWNER TO statements in stmts that act on
// an object in a schema, by the name of the schema.
func ownerChanges(stmts []string) map[string][]string {
	out := map[string][]string{}
	for _, s := range stmts {
		rest, ok := strings.CutPrefix(s, "alter ")
		if !ok || topLevelIndex(rest, " owner to ") < 0 {
			continue
		}
		_, single, rest, ok := matchKind(rest)
		if !ok || single {
			continue
		}
		if parts, _ := readName(rest); len(parts) == 2 {
			out[parts[0]] = append(out[parts[0]], s)
		}
	}
	return out
}

// ShareSchemaGrants gives step, the part of full that one step of a split
// plan covers, what full declares for the schemas in which the step changes
// the owner of an object, as the new owner needs CREATE on the schema: the
// grants, and the schema's owner when it is the new owner. The CREATE
// privileges that a schema's grants block revokes stay in step while a later
// step still changes the owner of an object in the schema. live is the
// database after the plan's renames, nil for an empty one.
func ShareSchemaGrants(live *Live, full, step *schema.Database) {
	if live = live.scoped(); live == nil {
		live = cloneLive(nil)
	}
	all, now := ownerChanges(planOwners(live, full)), ownerChanges(planOwners(live, step))
	for _, s := range sortedKeys(all) {
		if len(now[s]) > 0 {
			if g, ok := full.SchemaGrants[s]; ok {
				if step.SchemaGrants == nil {
					step.SchemaGrants = map[string]map[string][]string{}
				}
				step.SchemaGrants[s] = g
			}
			if g, ok := full.SchemaGrantedBy[s]; ok {
				if step.SchemaGrantedBy == nil {
					step.SchemaGrantedBy = map[string]schema.GrantedBy{}
				}
				step.SchemaGrantedBy[s] = g
			}
			owner := full.SchemaOwners[s]
			if owner != "" && slices.ContainsFunc(now[s], func(stmt string) bool { return strings.HasSuffix(stmt, " owner to "+grantRole(owner)+";") }) {
				if step.SchemaOwners == nil {
					step.SchemaOwners = map[string]string{}
				}
				step.SchemaOwners[s] = owner
			}
		}
		if step.SchemaGrants[s] != nil && len(now[s]) < len(all[s]) {
			step.SchemaGrants[s] = keepCreate(live, s, step.SchemaGrants[s])
		}
	}
}

// keepCreate returns grants, the grants block of schema s, with the CREATE
// privileges on it that roles hold in live and the block doesn't list.
func keepCreate(live *Live, s string, grants map[string][]string) map[string][]string {
	out := cloneMap(grants, nil)
	declared := resolveGrantRoles(grants, live.CurrentUser)
	for _, role := range sortedKeys(live.SchemaGrants[s]) {
		for _, p := range sortedKeys(live.SchemaGrants[s][role]) {
			if strings.TrimSuffix(p, "*") != "create" || slices.ContainsFunc(declared[role], func(d string) bool {
				d = strings.TrimSuffix(strings.ToLower(d), "*")
				return d == "create" || strings.HasPrefix(d, "all")
			}) {
				continue
			}
			key := role
			for r := range grants {
				if grantKey(r, live.CurrentUser) == role {
					key = r
				}
			}
			out[key] = append(slices.Clone(out[key]), p)
		}
	}
	return out
}
