package errortext

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

var (
	polVAP = func(n string) Policy { return Policy{Kind: PolicyKindValidatingAdmissionPolicy, Name: n} }
	polWeb = func(n string) Policy { return Policy{Kind: PolicyKindAdmissionWebhook, Name: n} }
)

func TestParsePoliciesGoodLists(t *testing.T) {
	long := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61) // 253
	for name, c := range map[string]struct {
		in   string
		want []Policy
	}{
		"empty":                 {"", nil},
		"only blanks":           {" \n , \r\n ,, ", nil},
		"one":                   {"AdmissionWebhook/w.example.org", []Policy{polWeb("w.example.org")}},
		"both kinds":            {"ValidatingAdmissionPolicy/p\nAdmissionWebhook/p", []Policy{polVAP("p"), polWeb("p")}},
		"commas and newlines":   {"ValidatingAdmissionPolicy/a, AdmissionWebhook/b\nValidatingAdmissionPolicy/c,AdmissionWebhook/d", []Policy{polVAP("a"), polWeb("b"), polVAP("c"), polWeb("d")}},
		"carriage returns":      {"ValidatingAdmissionPolicy/a\r\nAdmissionWebhook/b\r\n", []Policy{polVAP("a"), polWeb("b")}},
		"blanks around":         {"  \t AdmissionWebhook/b \t ,\n\t ValidatingAdmissionPolicy/a  ", []Policy{polWeb("b"), polVAP("a")}},
		"duplicates once":       {"AdmissionWebhook/b,ValidatingAdmissionPolicy/a,AdmissionWebhook/b,ValidatingAdmissionPolicy/a", []Policy{polWeb("b"), polVAP("a")}},
		"the longest name":      {"AdmissionWebhook/" + long, []Policy{polWeb(long)}},
		"a name with dots":      {"AdmissionWebhook/a-b.c-d.example.org", []Policy{polWeb("a-b.c-d.example.org")}},
		"empty entries ignored": {",,AdmissionWebhook/b,,\n\n", []Policy{polWeb("b")}},
	} {
		got, err := ParsePolicies(c.in)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, %v; want %v", name, got, err, c.want)
		}
	}
	if len(long) != 253 {
		t.Fatalf("the control name has %d bytes", len(long))
	}
}

func TestParsePoliciesBadEntries(t *testing.T) {
	m := newMarker("policy")
	for name, c := range map[string]struct {
		entry  string
		reason string
	}{
		"no slash":                 {m, "is not <kind>/<name>"},
		"unknown kind":             {"Other/" + m, "a kind that is not ValidatingAdmissionPolicy or AdmissionWebhook"},
		"kind in lower case":       {"admissionwebhook/x" + m, "a kind that is not"},
		"the kind as the value":    {"admission webhook/x" + m, "a kind that is not"},
		"no name":                  {"AdmissionWebhook/", "has no name"},
		"a name over 253":          {"AdmissionWebhook/" + strings.Repeat("a", 254), "longer than 253 bytes"},
		"a wildcard":               {"AdmissionWebhook/*." + m, "characters a name cannot have"},
		"a blank inside":           {"AdmissionWebhook/a b" + m, "characters a name cannot have"},
		"a second slash":           {"AdmissionWebhook/a/b" + m, "characters a name cannot have"},
		"upper case":               {"ValidatingAdmissionPolicy/" + m, "characters a name cannot have"},
		"a blank before the slash": {"AdmissionWebhook /x" + m, "a kind that is not"},
	} {
		got, err := ParsePolicies("ValidatingAdmissionPolicy/good\n" + c.entry)
		if err == nil || !slices.Equal(got, []Policy{polVAP("good")}) {
			t.Errorf("%s: %v, %v; want the good entry and an error", name, got, err)
			continue
		}
		text := PublicText(err, Object{}, "")
		if !strings.Contains(text, "entry 2") || !strings.Contains(text, c.reason) {
			t.Errorf("%s: %q lacks the number or the reason", name, text)
		}
		for _, s := range []string{err.Error(), text, FullText(err, Object{}, ""), Diagnosis(err, Object{}, ""), fmt.Sprintf("%v %+v %#v", err, err, err)} {
			if strings.Contains(s, "MARK-") || strings.Contains(s, "good") {
				t.Errorf("%s: shows an entry's text: %q", name, s)
			}
		}
		wrapped := fmt.Errorf("reading the settings: %w", err)
		if got := PublicText(wrapped, Object{}, ""); !strings.Contains(got, "entry 2") {
			t.Errorf("%s: wrapped, %q", name, got)
		}
	}
}

// The number is the position among the non-empty entries, from 1.
func TestParsePoliciesNumbersCountNonEmptyEntries(t *testing.T) {
	_, err := ParsePolicies(",\n,AdmissionWebhook/ok\n\n  ,bad,\r\nAdmissionWebhook/ok2,worse")
	text := PublicText(err, Object{}, "")
	if !strings.Contains(text, "2 bad entries") || !strings.Contains(text, "entry 2 is not") || !strings.Contains(text, "entry 4 is not") || strings.Contains(text, "entry 3") {
		t.Errorf("%q", text)
	}
}

func TestParsePoliciesTellsTenBadEntriesAndHowManyMore(t *testing.T) {
	var in []string
	for i := 0; i < 25; i++ {
		in = append(in, "Bad"+newMarker("x"))
	}
	in = append(in, "AdmissionWebhook/ok")
	got, err := ParsePolicies(strings.Join(in, ","))
	text := PublicText(err, Object{}, "")
	if !slices.Equal(got, []Policy{polWeb("ok")}) || strings.Count(text, "entry ") != 10 || !strings.Contains(text, "entry 10 ") ||
		strings.Contains(text, "entry 11 ") || !strings.Contains(text, "25 bad entries") || !strings.HasSuffix(text, "; and 15 more") || strings.Contains(text, "MARK-") {
		t.Errorf("%v, %q", got, text)
	}
	if _, err := ParsePolicies("x"); !strings.Contains(PublicText(err, Object{}, ""), "has a bad entry: entry 1 ") {
		t.Errorf("one bad entry: %q", PublicText(err, Object{}, ""))
	}
}

func TestParsePoliciesBounds(t *testing.T) {
	entries := func(n int) string {
		var s []string
		for i := 0; i < n; i++ {
			s = append(s, fmt.Sprintf("AdmissionWebhook/w%d", i))
		}
		return strings.Join(s, "\n")
	}
	if got, err := ParsePolicies(entries(200)); err != nil || len(got) != 200 {
		t.Errorf("200 entries: %d, %v", len(got), err)
	}
	got, err := ParsePolicies(entries(201))
	if err == nil || got != nil || !strings.Contains(PublicText(err, Object{}, ""), "more than 200 entries") {
		t.Errorf("201 entries: %v, %v", got, err)
	}
	// duplicates and bad entries count toward the 200, and empty ones do not
	dup := strings.Repeat("AdmissionWebhook/a,", 201)
	if got, err := ParsePolicies(dup); err == nil || got != nil {
		t.Errorf("201 duplicates: %v, %v", got, err)
	}
	if got, err := ParsePolicies(entries(200) + strings.Repeat(",", 500)); err != nil || len(got) != 200 {
		t.Errorf("200 and empty ones: %d, %v", len(got), err)
	}
	// 64 KiB: the text itself is what is bounded
	atLimit := "AdmissionWebhook/a" + strings.Repeat(" ", maxPoliciesText-len("AdmissionWebhook/a"))
	if got, err := ParsePolicies(atLimit); err != nil || len(got) != 1 {
		t.Errorf("64 KiB: %v, %v", got, err)
	}
	got, err = ParsePolicies(atLimit + " ")
	if err == nil || got != nil || !strings.Contains(PublicText(err, Object{}, ""), "longer than 65536 bytes") {
		t.Errorf("over 64 KiB: %v, %v", got, err)
	}
}

// A list read from text opens a refusal by the webhook it names, and by no other.
func TestParsePoliciesOpensTheListedWebhookOnly(t *testing.T) {
	policies, err := ParsePolicies("AdmissionWebhook/x.example.org")
	if err != nil {
		t.Fatal(err)
	}
	m := newMarker("round")
	cm := Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}
	refusal := func(hook string) error {
		s := hookStatus("says "+m, "")
		s.Message = `admission webhook "` + hook + `" denied the request: says ` + m
		return statusErr(s)
	}
	opt := WithPolicyTexts(policies...)
	if got := PublicText(refusal("x.example.org"), cm, "update", opt); !strings.Contains(got, "says "+m) {
		t.Errorf("the listed webhook: %q", got)
	}
	if got := PublicText(refusal("y.example.org"), cm, "update", opt); strings.Contains(got, m) {
		t.Errorf("another webhook: %q", got)
	}
}

func FuzzParsePolicies(f *testing.F) {
	m := newMarker("fuzz")
	for _, s := range []string{"", "AdmissionWebhook/x", "ValidatingAdmissionPolicy/" + m, m + "/" + m, "a,b\r\nc", "AdmissionWebhook/", ",,\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		got, err := ParsePolicies(in)
		if err != nil {
			if s := PublicText(err, Object{}, ""); strings.Contains(s, "MARK-") {
				t.Fatalf("an entry's text is shown: %q", s)
			}
		}
		if len(in) > maxPoliciesText && got != nil {
			t.Fatalf("a list from %d bytes", len(in))
		}
		seen := map[Policy]bool{}
		for _, p := range got {
			if p.Kind != PolicyKindValidatingAdmissionPolicy && p.Kind != PolicyKindAdmissionWebhook {
				t.Fatalf("kind %q", p.Kind)
			}
			if p.Name == "" || len(p.Name) > maxPolicyName || strings.ContainsAny(p.Name, "/, \n\r\t*") || seen[p] {
				t.Fatalf("entry %+v", p)
			}
			seen[p] = true
		}
		if len(got) > maxPolicyEntries {
			t.Fatalf("%d entries", len(got))
		}
	})
}
