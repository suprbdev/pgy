package diff

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/suprbdev/pgy/internal/schema"
)

// StoredRoutineBody returns the text PostgreSQL stores (pg_proc.prosrc) for
// a routine declared with the string body body:
//
//   - a body on one line is stored as written;
//   - a body of several lines starts on the line after the opening dollar
//     quote and ends on the line before the closing one: a newline is put in
//     front of it, and one after it unless it already ends with one;
//   - a body ending in three or more newlines is stored as written, without
//     those three.
//
// The last form reaches the texts the first two cannot, such as a body of
// several lines that starts right after the opening quote.
// DeclaredRoutineBody is the inverse.
func StoredRoutineBody(body string) string {
	trailing := len(body) - len(strings.TrimRight(body, "\n"))
	switch {
	case trailing >= 3:
		return body[:len(body)-3]
	case !strings.Contains(body, "\n"):
		return body
	case trailing == 0:
		return "\n" + body + "\n"
	}
	return "\n" + body
}

// DeclaredRoutineBody returns a body that StoredRoutineBody maps back to
// src, a routine's stored text, byte for byte. A text on lines of its own
// between the dollar quotes becomes those lines; other texts of several
// lines get three newlines appended.
func DeclaredRoutineBody(src string) string {
	if !strings.Contains(src, "\n") {
		return src
	}
	trailing := len(src) - len(strings.TrimRight(src, "\n"))
	if strings.HasPrefix(src, "\n") && len(src) > 1 && trailing >= 1 && trailing <= 2 {
		return src[1:]
	}
	return src + "\n\n\n"
}

// routineSourceExtractors maps each procedural language whose validator
// replaces pg_proc.prosrc with something other than the source to a
// function that recovers the source from it. Only the extension that
// provides the language knows its format.
var routineSourceExtractors = map[string]func(prosrc string) string{
	"plrust": plrustSource,
}

// routineSource returns the source of a routine written in language, given
// prosrc, the text PostgreSQL stores for it.
func routineSource(language, prosrc string) string {
	if extract := routineSourceExtractors[language]; extract != nil {
		return extract(prosrc)
	}
	return prosrc
}

// plrustSource returns the src member of the JSON document plrust stores
// for a compiled function, alongside the compiled library, or prosrc itself
// when it holds no such document.
func plrustSource(prosrc string) string {
	if !strings.HasPrefix(prosrc, "{") {
		return prosrc
	}
	var doc struct {
		Src *string `json:"src"`
	}
	if json.Unmarshal([]byte(prosrc), &doc) != nil || doc.Src == nil {
		return prosrc
	}
	return *doc.Src
}

// CompiledLanguage reports whether language is one whose functions pgy
// cannot express: their body names an object file or a built-in symbol.
func CompiledLanguage(language string) bool {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "c", "internal":
		return true
	}
	return false
}

// routineLanguageChanged reports whether a routine declared in language is
// written in another one in the database. An undeclared or unknown language
// is not compared. PostgreSQL accepts the name as an identifier or, for
// backward compatibility, as a string literal.
func routineLanguageChanged(language, live string) bool {
	name, _ := schema.SplitLanguage(language)
	name = strings.Trim(name, `"'`)
	return name != "" && live != "" && !strings.EqualFold(name, live)
}

// transformChanged reports whether the declared transform types differ from
// the live ones, in any order. nil declared types are unmanaged.
func transformChanged(declared, live []string) bool {
	if declared == nil {
		return false
	}
	return !slices.Equal(normalizedTypeSet(declared), normalizedTypeSet(live))
}

func normalizedTypeSet(types []string) []string {
	out := make([]string, 0, len(types))
	for _, t := range types {
		out = append(out, normalizeColumnType(t))
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// routineLanguageSQL renders the LANGUAGE clause of a routine, with its
// TRANSFORM FOR TYPE list. A routine that declares no transforms, neither
// as a list nor in its language, keeps the live ones, which CREATE OR
// REPLACE would otherwise remove.
func routineLanguageSQL(language string, transform, live []string) string {
	name, inLanguage := schema.SplitLanguage(language)
	switch {
	case transform != nil:
	case inLanguage != nil:
		return language
	default:
		transform = live
	}
	if len(transform) == 0 {
		return name
	}
	parts := make([]string, len(transform))
	for i, t := range transform {
		parts[i] = "for type " + t
	}
	return name + " transform " + strings.Join(parts, ", ")
}

// keepLiveFunctionAttributes returns f with each attribute it leaves
// unmanaged taken from lf, the live function a CREATE OR REPLACE of f
// replaces: PostgreSQL resets every attribute the statement does not give.
// Live attributes at PostgreSQL's defaults are left out. f itself is not
// modified.
func keepLiveFunctionAttributes(f *schema.Function, lf *LiveFunction) *schema.Function {
	if lf == nil {
		return f
	}
	out := *f
	if out.Security == "" && lf.Security == "definer" {
		out.Security = lf.Security
	}
	if out.Volatility == "" && lf.Volatility != "" && lf.Volatility != "volatile" {
		out.Volatility = lf.Volatility
	}
	if out.Strict == nil && lf.Strict {
		out.Strict = ptr(true)
	}
	if out.Leakproof == nil && lf.Leakproof {
		out.Leakproof = ptr(true)
	}
	if out.Parallel == "" && lf.Parallel != "" && lf.Parallel != "unsafe" {
		out.Parallel = lf.Parallel
	}
	if out.Cost == nil && lf.Cost > 0 && !float4Equal(defaultFunctionCost(f.Language), lf.Cost) {
		out.Cost = ptr(lf.Cost)
	}
	if rows := defaultFunctionRows(f.Returns); out.Rows == nil && rows > 0 && lf.Rows > 0 && !float4Equal(rows, lf.Rows) {
		out.Rows = ptr(lf.Rows)
	}
	if out.Set == nil {
		out.Set, out.SetOrder = liveSettings(lf.Config), lf.ConfigOrder
	}
	return &out
}

// keepLiveProcedureAttributes returns p with its security and settings,
// when it leaves them unmanaged, taken from lp, the live procedure a CREATE
// OR REPLACE of p replaces, as keepLiveFunctionAttributes does.
func keepLiveProcedureAttributes(p *schema.Procedure, lp *LiveProcedure) *schema.Procedure {
	if lp == nil {
		return p
	}
	out := *p
	if out.Security == "" && lp.Security == "definer" {
		out.Security = lp.Security
	}
	if out.Set == nil {
		out.Set, out.SetOrder = liveSettings(lp.Config), lp.ConfigOrder
	}
	return &out
}

// recreatedRoutine is a live routine that the plan drops and creates again
// from its declaration, because CREATE OR REPLACE cannot make the change:
// the DROP statement and what the live routine had that DROP discards.
type recreatedRoutine struct {
	drop string
	// dropped reports that drop runs before every create, since another
	// routine that is recreated needs it gone (see
	// recreateRoutineDependents).
	dropped bool
	// liveKey is the live routine's normalized signature.
	liveKey    string
	function   *LiveFunction
	procedure  *LiveProcedure
	comment    string
	grants     map[string]map[string]bool
	publicExec bool
	owner      string
}

// newRecreatedRoutine records the live routine with normalized signature
// key, which the plan drops with drop.
func newRecreatedRoutine(live *Live, key, drop string) recreatedRoutine {
	return recreatedRoutine{
		drop:       drop,
		liveKey:    key,
		function:   live.FunctionDefs[key],
		procedure:  live.ProcedureDefs[key],
		comment:    live.FunctionComments[key],
		grants:     live.FunctionGrants[key],
		publicExec: live.FunctionPublicExec[key],
		owner:      live.Owners["proc:"+key],
	}
}

// restore returns the statements that give the routine created again as
// kind (function or procedure) name with arguments args back what r had
// and its declaration leaves unmanaged: the grants when it has no grants
// block, PUBLIC's EXECUTE when neither the block (under mode) nor
// revokePublic manages it, the comment and the owner. The grants are
// compared with what the new routine gets from the default privileges of
// the connecting role, those desired declares included, so that grants the
// old routine did not have are revoked.
func (r recreatedRoutine) restore(live *Live, desired *schema.Database, mode PublicGrants, kind, name, args string, grants map[string][]string, revokePublic bool, comment, owner string) []string {
	target := kind + " " + pqIdent(name) + grantFuncArgs(args)
	out := []string{}
	keepPublic := !revokePublic && (grants == nil || !coversPublic(mode, false, resolveGrantRoles(grants, live.CurrentUser)))
	if grants == nil || keepPublic {
		acls, rows := cloneGrantMap(live.DefaultACLs), cloneMap(live.DefaultACLRows, nil)
		if acls == nil {
			acls = map[string]map[string]map[string]bool{}
		}
		applyDefaultPrivileges(acls, rows, live.CurrentUser, desired.DefaultPrivileges)
		have := withPublicDefault(CreatedGrants(acls, live.CurrentUser, name, "functions"), "execute", !rows[live.CurrentUser+"||functions"])
		want := map[string][]string{}
		for role, privs := range r.grants {
			want[role] = sortedKeys(privs)
		}
		if r.publicExec && !slices.Contains(want["public"], "execute") {
			want["public"] = append(want["public"], "execute")
		}
		restored := func(role string) bool {
			switch role {
			case "public":
				return keepPublic
			case live.CurrentUser:
				return false
			}
			return grants == nil
		}
		for role := range have {
			if !restored(role) {
				delete(have, role)
			}
		}
		for role := range want {
			if !restored(role) {
				delete(want, role)
			}
		}
		revokes, grantStmts := roleGrantStmtsCovering(want, have, func(privs []string) string { return strings.Join(privs, ", ") + " on " + target }, true)
		out = append(append(out, revokes...), grantStmts...)
	}
	if comment == "" && r.comment != "" {
		out = append(out, "comment on "+target+" is "+quoteString(r.comment)+";")
	}
	if owner == "" && r.owner != "" && r.owner != live.CurrentUser {
		out = append(out, "alter "+target+" owner to "+grantRole(r.owner)+";")
	}
	return out
}

// ptr returns a pointer to a copy of v.
func ptr[T any](v T) *T { return &v }

// liveSettings returns a routine's live settings, config, as the set block
// that declares them, or nil when it has none.
func liveSettings(config map[string]string) map[string]string {
	if len(config) == 0 {
		return nil
	}
	out := make(map[string]string, len(config))
	for k, v := range config {
		out[k] = ConfigValueYAML(k, v)
	}
	return out
}

// routineTransforms maps the normalized signature of each live function and
// procedure that has transforms to their types.
func routineTransforms(live *Live) map[string][]string {
	out := map[string][]string{}
	if live == nil {
		return out
	}
	for norm, lf := range live.FunctionDefs {
		if lf != nil && len(lf.Transform) > 0 {
			out[norm] = lf.Transform
		}
	}
	for norm, lp := range live.ProcedureDefs {
		if lp != nil && len(lp.Transform) > 0 {
			out[norm] = lp.Transform
		}
	}
	return out
}
