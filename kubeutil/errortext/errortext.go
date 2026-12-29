package errortext

import (
	"strings"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MaxLength is the longest public text, in bytes. A text is cut on a rune boundary, without a count.
const MaxLength = 1024

// Object names what the operation was about. It is given by the caller: an API error may name no kind.
// An empty Group is the core group.
//
// Give the object the REQUEST was about (the one the call named), never the one that is being
// reconciled. A refusal by a webhook carries no details, so the package cannot see from the error what
// kind the request was for; it relies on the kind given here to treat a Secret with the least detail,
// and to choose the short paths of a custom resource. See the example in the package documentation.
//
// An Object with an empty Kind says that the caller does not know what the request was about. The kind
// then comes from the details of each status, when they name one; when they do not, the status is read
// as one about a Secret (the least detail, no rule text, no policy text, no FullText), and the text of a
// webhook is never shown, whatever the details say (a webhook writes its own details). The text names
// the kind of the details ("409 Conflict, configmaps"); the name of the details is never shown.
type Object struct {
	Group     string
	Kind      string
	Namespace string
	Name      string
}

// isSecretKind reports the kind of a Secret in any form an API error or a caller writes it (any case,
// singular or plural, the list kind), whatever the group says: a kind that looks like a Secret is one.
func isSecretKind(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "secret", "secrets", "secretlist":
		return true
	}
	return false
}

// isSecret reports a Secret, the one kind that is shown with the least detail.
func (o Object) isSecret() bool { return isSecretKind(o.Kind) }

// unknown reports that the caller did not say what the request was about.
func (o Object) unknown() bool { return strings.TrimSpace(o.Kind) == "" }

// aboutSecret reports a status whose own details name a Secret: a controller that works on its own
// object gets the error of a Secret it wrote.
func aboutSecret(s metav1.Status) bool { return s.Details != nil && isSecretKind(s.Details.Kind) }

// aboutASecret is the value an [Error] keeps for the Secret rule: the original error speaks of a
// Secret (by the object, by a status, by one of ours or by its words), or nobody looked at it (a tree
// over the budget).
func aboutASecret(err error, obj Object) bool {
	if err == nil {
		return false
	}
	items, over := collect(err)
	if over {
		return true
	}
	if obj.unknown() {
		// an unknown object: a status that names no kind counts as one about a Secret
		for _, it := range items {
			if it.kind == itemStatus && trustedKind(it.status) == "" {
				return true
			}
		}
	}
	return secretIn(err, obj, false) || mentionsSecret(err.Error())
}

// isCustom reports a kind of a custom API group (a dotted name that is not one of Kubernetes' own), whose
// field names below the first level may be map keys somebody typed.
func (o Object) isCustom() bool { return isCustomGroup(o.Group) }

func isCustomGroup(g string) bool {
	return strings.Contains(g, ".") && !strings.HasSuffix(g, ".k8s.io")
}

// Kinds of policy an [Option] can list.
const (
	// PolicyKindValidatingAdmissionPolicy is a ValidatingAdmissionPolicy of the API server.
	PolicyKindValidatingAdmissionPolicy = "ValidatingAdmissionPolicy"
	// PolicyKindAdmissionWebhook is a validating admission webhook (by the name of the webhook), which is
	// also how an admission engine such as a policy controller shows up.
	PolicyKindAdmissionWebhook = "admission webhook"
)

// Policy names one policy whose own text may be shown: a kind and the exact name. A
// ValidatingAdmissionPolicy and a policy of an admission engine can share a name, so both are needed.
//
// A webhook sends the texts of every rule behind it under its one name, so a policy of kind
// [PolicyKindAdmissionWebhook] opens ALL of them. List one only when a single checked rule is behind
// that webhook, and log at the start which policies are open. [ParsePolicies] reads a list from text.
type Policy struct {
	Kind string
	Name string
}

type options struct {
	policies map[Policy]struct{}
	hint     string
}

// Option changes how a text is built.
type Option func(*options)

// WithPolicyTexts lets the text of a refusal by the listed policies through, marked as the policy's own
// text. The names are exact (no wildcards). An empty list, and the default, show no policy text. A text
// is never shown for a Secret.
//
// The object passed with the call must be the one the request was about (see [Object]): a webhook's
// refusal has no details, so the object is the only thing that says what the request was for.
func WithPolicyTexts(policies ...Policy) Option {
	return func(o *options) {
		if o.policies == nil {
			o.policies = map[Policy]struct{}{}
		}
		for _, p := range policies {
			o.policies[p] = struct{}{}
		}
	}
}

// WithPolicyHint appends a fixed sentence of the caller to the text of a refusal whose policy text is
// not shown, for instance where an operator can read the policy's message. It must be fixed text; it is
// cut at 200 bytes and printable ASCII only.
func WithPolicyHint(hint string) Option {
	return func(o *options) { o.hint = clean(hint, 200) }
}

func applyOptions(opts []Option) *options {
	o := &options{}
	for _, f := range opts {
		if f != nil {
			f(o)
		}
	}
	return o
}

// class says how an error was recognised.
type class int

const (
	classStatus class = iota // an API error
	classKnown               // a class of error with a fixed sentence
	classShort               // not recognised: the short form
	classOurs                // already one of ours
)

// PublicText returns the public text of err for the object and the step: nil gives "". If err already
// is an [*Error] (also wrapped), its public text is kept. The text is built from allowed parts only.
//
// The object is the one the request was about, not the one being reconciled (see [Object]).
//
// Everything that can appear in the text, and nothing else:
//   - the step, the kind, the namespace and the name that the caller passes;
//   - the HTTP code of an API status, and its reason when metav1 defines it;
//   - for a missing right (403 Forbidden): the refused verb, when it is one a role can hold;
//   - for each cause: its type when the API server defines it, and the field path up to the first part
//     that is not a plain field name, a map field (data, labels, ...) or, for a custom resource, the
//     second name; the words "value not shown";
//   - a rule text of one of the fixed shapes: "should match '<pattern>'", "must be of type <type>:
//     "<type>"", "should be at most|at least N chars long", "supported values: ..." (an enum),
//     "Too long: may not be more than N bytes", and a short list of constant sentences ("field is
//     immutable", ...);
//   - the name of an admission policy or webhook, and the text of a policy the caller lists with
//     [WithPolicyTexts] (marked as the policy's own text), plus the hint from [WithPolicyHint];
//   - the class sentence of an error that is not an API error (deadline, canceled, connection refused,
//     DNS, TLS, network timeout, merge conflict, an API validation error whose type was lost);
//   - the template name and line of a Helm template failure, the kind of a Helm patch refusal;
//   - the Go type name of the innermost error of an unrecognised error;
//   - the fixed sentences "its text is not shown here" and "further errors are not shown here".
func PublicText(err error, obj Object, step string, opts ...Option) string {
	if err == nil {
		return ""
	}
	t, _ := render(err, obj, step, applyOptions(opts))
	return t
}

// Wrap returns an [*Error] for err: its Error() is [PublicText]; the original stays reachable through
// Unwrap (private). nil gives nil. If err already is one of ours, its public text is kept. The object is
// the one the request was about, not the one being reconciled (see [Object]); an [*Error] remembers
// whether its original concerned a Secret, so that [FullText] of anything that holds it stays empty, and
// whether its text was made from something nobody recognised, so that [Diagnosis] and [FullText] of
// anything that holds it go on into the original (neither is shown anywhere).
func Wrap(err error, obj Object, step string, opts ...Option) error {
	if err == nil {
		return nil
	}
	t, cl := render(err, obj, step, applyOptions(opts))
	return &Error{public: t, private: err, secret: aboutASecret(err, obj), unrec: unrecognisedOf(err, cl)}
}

// PublicStatus returns the public version of an API status for the object and the step: code, reason
// (only one metav1 defines) and status; details.kind, group and name from the caller's object; the
// retry delay kept; the message rebuilt from public parts; the causes with their type and public field
// path and no value; no uid. For a Secret the causes keep only the first path part, from a fixed list.
//
// A webhook's refusal keeps the server's own words as its message, with no lead in front: `admission
// webhook "<name>" denied the request` (a name that is not clean is left out: `admission webhook denied
// the request`), and nothing after it, also when the webhook's text is listed for PublicText (the text
// is not in the public status). A consumer that recognises such
// a refusal by its message still does, and PublicText of the public status gives the sentence of an
// unlisted policy.
//
// PublicStatus followed by PublicText loses the name of a ValidatingAdmissionPolicy and the rule texts of
// the patterns, on purpose: the rebuilt status holds neither, so the text made from it has only the type
// and the field of each cause. Build the text from the original status or error, once.
//
// A caller that replaces the body of a refused request with it keeps what apierrors.IsConflict,
// IsInvalid, IsNotFound, IsAlreadyExists, IsForbidden, IsServerTimeout, SuggestsClientDelay and the
// other predicates answer: reason and code are kept, a reason metav1 does not define becomes "" (which
// the predicates treat by the code, as before), and a status without details and with the reason
// ServerTimeout keeps no details.
func PublicStatus(s metav1.Status, obj Object, step string, opts ...Option) metav1.Status {
	return publicStatus(s, obj, step, applyOptions(opts))
}

func publicStatus(s metav1.Status, obj Object, step string, o *options) metav1.Status {
	v := analyse(s, obj, o)
	message := v.message(obj, step)
	if k, ok := refusalOf(s); ok && k == PolicyKindAdmissionWebhook {
		message = webhookMessage(v)
	}
	out := metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   v.status,
		Message:  message,
		Reason:   v.reason,
		Code:     v.code,
	}
	if s.Details == nil && s.Reason == metav1.StatusReasonServerTimeout {
		return out // SuggestsClientDelay answers false without details
	}
	kind := cleanName(obj.Kind)
	if kind == "" {
		kind = v.kind // what the server said, when the caller gave none
	}
	d := &metav1.StatusDetails{
		Group:             cleanName(obj.Group),
		Kind:              kind,
		Name:              cleanName(obj.Name),
		RetryAfterSeconds: v.retry,
	}
	for _, c := range v.causes {
		d.Causes = append(d.Causes, metav1.StatusCause{Type: metav1.CauseType(c.typ), Field: c.field, Message: c.publicMessage()})
	}
	out.Details = d
	return out
}

const tooManyParts = "an error with too many parts (its text is not shown here)"

const furtherErrors = "further errors are not shown here"

// render builds the public text and says how the error was recognised. The text is made of every one
// of ours and every status in the tree, in tree order, each once, joined by "; ". Whatever is not shown
// for any reason (a member that holds no status, the limit of the length) is announced by one final
// sentence, which the cut to MaxLength never takes away.
func render(err error, obj Object, step string, o *options) (string, class) {
	items, over := collect(err)
	if over {
		return cut(lead(obj, step)+tooManyParts, MaxLength), classShort
	}
	var parts []string
	seen := map[string]bool{}
	cl := classOurs
	further, unrec, shown := false, false, false
	for _, it := range items {
		var m string
		switch it.kind {
		case itemOurs:
			m = it.ours.public
			if strings.HasSuffix(m, "; "+furtherErrors) {
				m = strings.TrimSuffix(m, "; "+furtherErrors)
				further = true
			} else if m == furtherErrors {
				m, further = "", true
			}
		case itemStatus:
			v := analyse(it.status, obj, o)
			m = v.message(obj, step)
			if v.reason == "" && v.policy == "" {
				m, unrec = v.shortStatus(obj, step), true // an error without a reason is unrecognised
			}
			if cl == classOurs {
				cl = classStatus
			}
		default:
			further = true
			if _, ok := classify(it.err); !ok {
				unrec = true
			}
			continue
		}
		shown = true
		if m != "" && !seen[m] {
			seen[m] = true
			parts = append(parts, m)
		}
	}
	if !shown && len(items) > 1 {
		return renderLeaves(items, obj, step)
	}
	if !shown {
		if phrase, ok := classify(err); ok {
			return cut(lead(obj, step)+phrase, MaxLength), classKnown
		}
		return cut(lead(obj, step)+shortForm(err), MaxLength), classShort
	}
	if unrec {
		cl = classShort
	}
	return compose(parts, further), cl
}

// renderLeaves is the text of a tree with no status and none of ours but several leaves: every leaf is
// judged by itself. The phrases of the classified leaves come in tree order, each once, after one
// prefix; a leaf that is not classified makes the class short and is announced by the final sentence.
// With no classified leaf the short form of the first one stands.
func renderLeaves(items []item, obj Object, step string) (string, class) {
	var phrases []string
	seen := map[string]bool{}
	unknown := false
	for _, it := range items {
		if p, ok := classify(it.err); ok {
			if !seen[p] {
				seen[p] = true
				phrases = append(phrases, p)
			}
		} else {
			unknown = true
		}
	}
	head := lead(obj, step)
	if len(phrases) == 0 {
		return compose([]string{head + shortForm(items[0].err)}, true), classShort
	}
	cl := classKnown
	if unknown {
		cl = classShort
	}
	return compose([]string{head + strings.Join(phrases, "; ")}, unknown), cl
}

// compose joins the parts and, when something is not shown, ends with the sentence that says so. The
// parts are cut to make room for the sentence, never the sentence.
func compose(parts []string, further bool) string {
	text := strings.Join(parts, "; ")
	if !further && len(text) <= MaxLength {
		return text
	}
	const tail = "; " + furtherErrors
	room := MaxLength - len(tail)
	var sb strings.Builder
	for i, p := range parts {
		sep := ""
		if i > 0 {
			sep = "; "
		}
		if sb.Len()+len(sep)+len(p) > room {
			if i == 0 {
				sb.WriteString(cut(p, room))
			}
			break
		}
		sb.WriteString(sep + p)
	}
	if sb.Len() == 0 {
		return furtherErrors
	}
	return sb.String() + tail
}

// prefix is "<step> <Kind> <namespace>/<name> failed".
func prefix(obj Object, step string) string {
	var parts []string
	if s := cleanName(step); s != "" {
		parts = append(parts, s)
	}
	if k := cleanName(obj.Kind); k != "" {
		parts = append(parts, k)
	}
	name := cleanName(obj.Name)
	ns := cleanName(obj.Namespace)
	switch {
	case ns != "" && name != "":
		parts = append(parts, ns+"/"+name)
	case name != "":
		parts = append(parts, name)
	case ns != "":
		parts = append(parts, ns+"/")
	}
	if len(parts) == 0 {
		return "" // nothing is known: no lone "failed"
	}
	parts = append(parts, "failed")
	return strings.Join(parts, " ")
}

// lead is the prefix with its separator, or "" when nothing is known.
func lead(obj Object, step string) string {
	if p := prefix(obj, step); p != "" {
		return p + ": "
	}
	return ""
}

// cut shortens s to at most max bytes, on a rune boundary, without a mark.
func cut(s string, max int) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= max {
		return s
	}
	n := max
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// clean keeps printable ASCII only (anything else becomes a space) and cuts to max bytes.
func clean(s string, max int) string {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b = append(b, byte(r))
		} else {
			b = append(b, ' ')
		}
	}
	return cut(strings.TrimSpace(string(b)), max)
}

// cleanName keeps the characters a Kubernetes name, kind, group, step or namespace can hold; any other
// character becomes '?'. At most 253 bytes.
func cleanName(s string) string {
	s = strings.TrimSpace(s) // only spaces is no name
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s) && len(b) < 253; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == ':' || c == '/' {
			b = append(b, c)
		} else {
			b = append(b, '?')
		}
	}
	return string(b)
}
