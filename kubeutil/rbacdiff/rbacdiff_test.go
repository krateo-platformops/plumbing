package rbacdiff

import (
	"reflect"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func rule(verbs, groups, resources, names []string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{Verbs: verbs, APIGroups: groups, Resources: resources, ResourceNames: names}
}

type l = []string

func TestOf(t *testing.T) {
	get := rule(l{"get"}, l{""}, l{"secrets"}, nil)
	named := func(n ...string) rbacv1.PolicyRule { return rule(l{"get"}, l{""}, l{"secrets"}, n) }
	for name, c := range map[string]struct {
		before, after  []rbacv1.PolicyRule
		added, removed l
		namesChanged   bool
	}{
		"nothing":            {nil, nil, l{}, l{}, false},
		"new":                {nil, []rbacv1.PolicyRule{rule(l{"get", "*"}, l{"", "apps"}, l{"deployments/scale"}, nil)}, l{"* /deployments/scale", "* apps/deployments/scale", "get /deployments/scale", "get apps/deployments/scale"}, l{}, false},
		"gone":               {[]rbacv1.PolicyRule{get}, nil, l{}, l{"get /secrets"}, false},
		"a path":             {nil, []rbacv1.PolicyRule{{Verbs: l{"get"}, NonResourceURLs: l{"/metrics"}}}, l{"get url:/metrics"}, l{}, false},
		"written otherwise":  {[]rbacv1.PolicyRule{rule(l{"get", "list"}, l{""}, l{"secrets"}, nil)}, []rbacv1.PolicyRule{rule(l{"list"}, l{""}, l{"secrets"}, nil), get, get}, l{}, l{}, false},
		"covered by *":       {[]rbacv1.PolicyRule{get}, []rbacv1.PolicyRule{get, rule(l{"*"}, l{"*"}, l{"*"}, nil)}, l{"* */*"}, l{}, false},
		"limit removed":      {[]rbacv1.PolicyRule{named("a", "b")}, []rbacv1.PolicyRule{get}, l{"get /secrets"}, l{"get /secrets (2 named)"}, true},
		"limit added":        {[]rbacv1.PolicyRule{get}, []rbacv1.PolicyRule{named("a")}, l{"get /secrets (1 named)"}, l{"get /secrets"}, true},
		"one name more":      {[]rbacv1.PolicyRule{named("a")}, []rbacv1.PolicyRule{named("a"), named("b")}, l{"get /secrets (2 named)"}, l{"get /secrets (1 named)"}, true},
		"another name":       {[]rbacv1.PolicyRule{named("a")}, []rbacv1.PolicyRule{named("b")}, l{}, l{}, true},
		"names reordered":    {[]rbacv1.PolicyRule{named("a", "b")}, []rbacv1.PolicyRule{named("b", "a", "a")}, l{}, l{}, false},
		"named beside all":   {[]rbacv1.PolicyRule{get}, []rbacv1.PolicyRule{get, named("a")}, l{}, l{}, false},
		"all beside named":   {[]rbacv1.PolicyRule{get}, []rbacv1.PolicyRule{named("a"), get}, l{}, l{}, false},
		"no verbs, no right": {nil, []rbacv1.PolicyRule{rule(nil, l{""}, l{"secrets"}, nil)}, l{}, l{}, false},
	} {
		got := Of(c.before, c.after)
		if want := (&Difference{c.added, c.removed, c.namesChanged}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
}

func TestOf_TooMany(t *testing.T) {
	many := func(n int) []rbacv1.PolicyRule {
		r := rule(l{"get"}, l{""}, nil, nil)
		for i := range n {
			r.Resources = append(r.Resources, "r"+strconv.Itoa(i))
		}
		return []rbacv1.PolicyRule{r}
	}
	if d := Of(nil, many(MaxPermissions)); d == nil || len(d.Added) != MaxPermissions {
		t.Error("at the limit: not compared")
	}
	if Of(nil, many(MaxPermissions+1)) != nil || Of(many(MaxPermissions+1), nil) != nil {
		t.Error("above the limit: compared")
	}
}

// The names are counted over all rules, once for each permission they limit.
func TestOf_TooManyNames(t *testing.T) {
	list := func(p string, n int) (out []string) {
		for i := range n {
			out = append(out, p+strconv.Itoa(i))
		}
		return out
	}
	atLimit := rule(l{"get", "list"}, l{"", "apps"}, list("r", 25), list("n", MaxNames/100))
	if d := Of([]rbacv1.PolicyRule{atLimit}, []rbacv1.PolicyRule{atLimit}); d == nil {
		t.Error("at the limit: not compared")
	}
	above := []rbacv1.PolicyRule{atLimit, rule(l{"get"}, l{""}, l{"pods"}, l{"one"})}
	if Of(nil, above) != nil || Of(above, nil) != nil {
		t.Error("above the limit: compared")
	}
	big := []rbacv1.PolicyRule{rule(list("v", 100), l{""}, list("r", 100), list("n", 1000))}
	if n := testing.AllocsPerRun(1, func() { _ = Of(big, big) }); n > 10 {
		t.Errorf("a role far above the limit costs %.0f allocations before it is refused", n)
	}
}

func TestOfObjects(t *testing.T) {
	rules := []rbacv1.PolicyRule{rule(l{"get"}, l{""}, l{"pods"}, nil)}
	un := func(kind, group string, rules any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": group + "/v1", "kind": kind, "rules": rules}}
	}
	raw := []any{map[string]any{"verbs": []any{"get"}, "apiGroups": []any{""}, "resources": []any{"pods"}}}
	for name, o := range map[string]runtime.Object{
		"Role": &rbacv1.Role{Rules: rules}, "ClusterRole": &rbacv1.ClusterRole{Rules: rules},
		"unstructured Role": un("Role", rbacv1.GroupName, raw), "unstructured ClusterRole": un("ClusterRole", rbacv1.GroupName, raw),
	} {
		var gone *unstructured.Unstructured
		for _, none := range []runtime.Object{nil, gone, (*rbacv1.Role)(nil), (*rbacv1.ClusterRole)(nil)} {
			if d := OfObjects(none, o); d == nil || !reflect.DeepEqual(d.Added, l{"get /pods"}) || len(d.Removed) != 0 {
				t.Errorf("%s made: %+v", name, d)
			}
			if d := OfObjects(o, none); d == nil || !reflect.DeepEqual(d.Removed, l{"get /pods"}) || len(d.Added) != 0 {
				t.Errorf("%s deleted: %+v", name, d)
			}
		}
	}
	for name, o := range map[string]runtime.Object{
		"another kind": &corev1.Pod{}, "a binding": un("RoleBinding", rbacv1.GroupName, nil), "another group": un("Role", "example.com", raw),
		"unreadable rules": un("Role", rbacv1.GroupName, "x"),
	} {
		if OfObjects(nil, o) != nil || OfObjects(o, nil) != nil {
			t.Errorf("%s: compared", name)
		}
	}
	if d := OfObjects(nil, un("Role", rbacv1.GroupName, nil)); d == nil || len(d.Added) != 0 {
		t.Errorf("no rules: %+v", d)
	}
}
