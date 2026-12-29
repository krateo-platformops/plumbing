// Package rbacdiff says which permissions a write to a Role or a ClusterRole gave and took, in the form an audit
// record holds them (github.com/krateo-platformops/audit, format access_permission). The size of the comparison is
// limited by MaxPermissions and MaxNames.
package rbacdiff

import (
	"fmt"
	"sort"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// MaxPermissions is the most single permissions a role may grant, before or after, to be compared.
const MaxPermissions = 10000

// MaxNames is the most object names that are compared on a side, counted once for each permission limited to them.
// Without it a role of a few kB that names 1,000 objects needs a gigabyte.
const MaxNames = 100000

// Difference is what changed between two states of a role. Nil means not known, which is not "nothing changed".
type Difference struct {
	// Added and Removed are permissions, sorted and each once, never nil: `<verb> <group>/<resource>[/<subresource>]`
	// (the core group is an empty group before the slash) or `<verb> url:<path>`, with ` (N named)` when the
	// permission is limited to N named objects. A `*` stays a `*`: what it covers is not worked out.
	Added, Removed []string
	// NamesChanged: the set of names some permission is limited to changed. The names are never in the result.
	NamesChanged bool
}

// permission is the names one permission is limited to; all is without a limit.
type permission struct {
	all   bool
	names map[string]bool
}

// Of compares the rules of a role before and after a write; nil rules are no rules. It returns nil when a side
// is above MaxPermissions or MaxNames.
func Of(before, after []rbacv1.PolicyRule) *Difference {
	b, ok := permissions(before)
	if !ok {
		return nil
	}
	a, ok := permissions(after)
	if !ok {
		return nil
	}
	d := &Difference{Added: []string{}, Removed: []string{}}
	for k, p := range a {
		old, had := b[k]
		if !had || text(k, old) != text(k, p) {
			d.Added = append(d.Added, text(k, p))
		}
		if had && !old.all && !p.all && !sameNames(old.names, p.names) {
			d.NamesChanged = true
		}
		if had && old.all != p.all {
			d.NamesChanged = true
		}
	}
	for k, p := range b {
		if now, has := a[k]; !has || text(k, now) != text(k, p) {
			d.Removed = append(d.Removed, text(k, p))
		}
	}
	sort.Strings(d.Added)
	sort.Strings(d.Removed)
	return d
}

// OfObjects is Of for a Role or a ClusterRole as read from the API server; a nil object is one that does not exist.
// It returns nil when an object is something else, or its rules cannot be read.
func OfObjects(before, after runtime.Object) *Difference {
	b, ok := rulesOf(before)
	if !ok {
		return nil
	}
	a, ok := rulesOf(after)
	if !ok {
		return nil
	}
	return Of(b, a)
}

func rulesOf(o runtime.Object) (rules []rbacv1.PolicyRule, ok bool) {
	switch r := o.(type) {
	case nil:
		return nil, true
	case *rbacv1.Role:
		if r == nil {
			return nil, true
		}
		return r.Rules, true
	case *rbacv1.ClusterRole:
		if r == nil {
			return nil, true
		}
		return r.Rules, true
	case *unstructured.Unstructured:
		if r == nil {
			return nil, true
		}
		gvk := r.GroupVersionKind()
		if gvk.Group != rbacv1.GroupName || gvk.Kind != "Role" && gvk.Kind != "ClusterRole" {
			return nil, false
		}
		var role rbacv1.ClusterRole // a Role's rules are at the same place
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(map[string]any{"rules": r.Object["rules"]}, &role); err != nil {
			return nil, false
		}
		return role.Rules, true
	}
	return nil, false
}

func permissions(rules []rbacv1.PolicyRule) (map[string]permission, bool) {
	n, names := 0, 0
	for _, r := range rules {
		n += len(r.Verbs) * (len(r.APIGroups)*len(r.Resources) + len(r.NonResourceURLs))
		names += len(r.Verbs) * len(r.APIGroups) * len(r.Resources) * len(r.ResourceNames)
		if n > MaxPermissions || names > MaxNames {
			return nil, false
		}
	}
	out := map[string]permission{}
	for _, r := range rules {
		for _, v := range r.Verbs {
			for _, u := range r.NonResourceURLs {
				out[v+" url:"+u] = permission{all: true}
			}
			for _, g := range r.APIGroups {
				for _, res := range r.Resources {
					k := v + " " + g + "/" + res
					p := out[k]
					if len(r.ResourceNames) == 0 {
						p.all = true
					}
					if p.names == nil {
						p.names = map[string]bool{}
					}
					for _, name := range r.ResourceNames {
						p.names[name] = true
					}
					out[k] = p
				}
			}
		}
	}
	return out, true
}

func text(k string, p permission) string {
	if p.all {
		return k
	}
	return fmt.Sprintf("%s (%d named)", k, len(p.names))
}

func sameNames(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for n := range a {
		if !b[n] {
			return false
		}
	}
	return true
}
