package errortext

import (
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// maxPoliciesText is the longest text ParsePolicies reads.
	maxPoliciesText = 64 << 10
	// maxPolicyEntries is the most entries ParsePolicies accepts.
	maxPolicyEntries = 200
	// maxPolicyName is the longest name of a policy.
	maxPolicyName = 253
	// maxPolicyProblems is how many bad entries the error of ParsePolicies tells apart.
	maxPolicyProblems = 10

	entryKindValidatingAdmissionPolicy = "ValidatingAdmissionPolicy"
	entryKindAdmissionWebhook          = "AdmissionWebhook"
)

// ParsePolicies reads a list of policies for [WithPolicyTexts] from one text value, such as a setting
// or a flag.
//
// Entries are separated by newlines (also "\r\n") or commas. Blanks around an entry are cut, and empty
// entries are ignored. An entry is "<kind>/<name>": the kind is spelled exactly "ValidatingAdmissionPolicy"
// or "AdmissionWebhook" (the policy kinds [PolicyKindValidatingAdmissionPolicy] and
// [PolicyKindAdmissionWebhook]), and the name is exact, with the characters of a Kubernetes object
// name (a DNS subdomain, at most 253 bytes): no wildcard, no blank, no second "/".
//
// A webhook sends the texts of every rule behind it under its one name, so an AdmissionWebhook entry
// opens ALL of them. List one only when a single checked rule is behind that webhook. The caller
// should log at its start which entries are open, since they decide which texts are shown.
//
// The good entries are returned, once each in the order of their first appearance, whether or not
// there is an error. An error tells the number of each bad entry (its position among the non-empty
// entries, from 1) and what is wrong, in fixed words, never the entry's own text: it may be a wrong
// file. At most the first 10 bad entries are told apart, then how many more there are. The error is
// one of this package's, so its text stays visible when it is wrapped or passed to [PublicText].
//
// A text over 64 KiB, or with more than 200 non-empty entries, gives an error and no list. An empty
// text gives nil, nil. ParsePolicies reads no environment variable and no file.
func ParsePolicies(text string) ([]Policy, error) {
	if len(text) > maxPoliciesText {
		return nil, NewError("the list of policies is longer than 65536 bytes; no entry was read", nil)
	}
	var entries []string
	for _, e := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == ',' }) {
		if e = strings.TrimSpace(e); e != "" {
			entries = append(entries, e)
		}
	}
	if len(entries) > maxPolicyEntries {
		return nil, NewError("the list of policies has more than 200 entries; no entry was read", nil)
	}
	var (
		out      []Policy
		seen     = map[Policy]bool{}
		problems []string
		bad      int
	)
	for i, e := range entries {
		p, why := parsePolicy(e)
		if why != "" {
			if bad++; bad <= maxPolicyProblems {
				problems = append(problems, "entry "+strconv.Itoa(i+1)+" "+why)
			}
			continue
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if bad == 0 {
		return out, nil
	}
	msg := "the list of policies has " + strconv.Itoa(bad) + " bad entries: " + strings.Join(problems, "; ")
	if bad == 1 {
		msg = "the list of policies has a bad entry: " + problems[0]
	}
	if bad > maxPolicyProblems {
		msg += "; and " + strconv.Itoa(bad-maxPolicyProblems) + " more"
	}
	return out, NewError(msg, nil)
}

// parsePolicy reads one entry. why is empty when it is good, else fixed words.
func parsePolicy(e string) (p Policy, why string) {
	kind, name, ok := strings.Cut(e, "/")
	if !ok {
		return p, "is not <kind>/<name>"
	}
	switch kind {
	case entryKindValidatingAdmissionPolicy:
		p.Kind = PolicyKindValidatingAdmissionPolicy
	case entryKindAdmissionWebhook:
		p.Kind = PolicyKindAdmissionWebhook
	default:
		return Policy{}, "has a kind that is not ValidatingAdmissionPolicy or AdmissionWebhook"
	}
	switch {
	case name == "":
		return Policy{}, "has no name"
	case len(name) > maxPolicyName:
		return Policy{}, "has a name longer than 253 bytes"
	case len(validation.IsDNS1123Subdomain(name)) > 0:
		return Policy{}, "has a name with characters a name cannot have"
	}
	p.Name = name
	return p, ""
}
