package diff

import (
	"strings"

	"github.com/suprbdev/pgy/internal/schema"
)

// grantSimulator applies grants blocks to live as a plan with the given
// PUBLIC mode and external objects does.
type grantSimulator struct {
	live     *Live
	mode     PublicGrants
	external *schema.External
}

// member returns the ACL that the grants block leaves on the object with
// Live.ExtensionMembers key key, whose ACL was liveG. publicDefault is as
// for Live.InitialGrants, and byKind as for coversPublic.
func (s grantSimulator) member(key, publicDefault string, byKind bool, liveG map[string]map[string]bool, grants map[string][]string) map[string]map[string]bool {
	desired := resolveGrantRoles(grants, s.live.CurrentUser)
	covered := coversPublic(s.mode, byKind, desired)
	if _, ok := publicRevokedByExtension(s.live, s.mode, key, publicDefault, desired); ok {
		covered = true
	}
	return simulateGrants(liveG, managedGrants(s.live, s.external, s.mode, key, publicDefault, liveG, desired), desired, covered)
}

// plain is member for a column or a server, whose privileges have no
// baseline from an extension. inExternal is as for withoutExternalGrantees.
func (s grantSimulator) plain(inExternal bool, liveG map[string]map[string]bool, grants map[string][]string) map[string]map[string]bool {
	desired := resolveGrantRoles(grants, s.live.CurrentUser)
	return simulateGrants(liveG, withoutExternalGrantees(s.external, inExternal, liveG, desired), desired, coversPublic(s.mode, true, desired))
}

// routine applies the grants and revokePublic of a function, procedure or
// aggregate to the ACL of the live routine norm.
func (s grantSimulator) routine(norm string, grants map[string][]string, revokePublic bool) {
	out := s.live
	exec := out.FunctionPublicExec[norm]
	if revokePublic {
		exec = false
		if out.FunctionGrants[norm]["public"] != nil {
			acl := cloneACL(out.FunctionGrants[norm])
			delete(acl, "public")
			out.FunctionGrants[norm] = acl
		}
	}
	if grants != nil {
		acl := s.member("proc:"+norm, "execute", false, withPublicDefault(out.FunctionGrants[norm], "execute", exec), grants)
		out.FunctionGrants[norm] = acl
		exec = holds(acl["public"], "execute")
	}
	out.FunctionPublicExec[norm] = exec
}

// typ applies the grants and revokePublic of a type or domain to the ACL of
// the live type k.
func (s grantSimulator) typ(k string, grants map[string][]string, revokePublic bool) {
	out := s.live
	usage := !out.TypePublicRevoked[k]
	if revokePublic {
		usage = false
		if out.TypeGrants[k]["public"] != nil {
			acl := cloneACL(out.TypeGrants[k])
			delete(acl, "public")
			out.TypeGrants[k] = acl
		}
	}
	if grants != nil {
		acl := s.member("type:"+k, "usage", false, withPublicDefault(out.TypeGrants[k], "usage", usage), grants)
		out.TypeGrants[k] = acl
		usage = holds(acl["public"], "usage")
	}
	if out.TypePublicRevoked == nil {
		out.TypePublicRevoked = map[string]bool{}
	}
	out.TypePublicRevoked[k] = !usage
}

// holds reports whether privs has priv, with or without the grant option.
func holds(privs map[string]bool, priv string) bool { return privs[priv] || privs[priv+"*"] }

// simulateGrants returns the ACL that a grants block leaves behind on an
// object whose ACL was liveG: the privileges desired lists, and those of
// PUBLIC that the block doesn't revoke. These are all of them unless the
// block covers PUBLIC, and otherwise the ones missing from managed, the part
// of liveG the block sees.
func simulateGrants(liveG, managed map[string]map[string]bool, desired map[string][]string, coversPublic bool) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for role, privs := range desired {
		out[role] = map[string]bool{}
		for _, p := range privs {
			out[role][strings.ToLower(p)] = true
		}
	}
	for p := range liveG["public"] {
		if coversPublic && managed["public"][p] {
			continue
		}
		if out["public"] == nil {
			out["public"] = map[string]bool{}
		}
		out["public"][p] = true
	}
	return out
}
