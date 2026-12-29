package errortext

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// cause is one public cause of a refusal: a type, a field path and, rarely, a fixed rule text.
type cause struct {
	typ   string
	field string
	rule  string
}

func (c cause) publicMessage() string {
	if c.rule == "" {
		return "value not shown"
	}
	return "value not shown; rule: " + c.rule
}

func (c cause) String() string {
	s := c.typ
	if c.field != "" && c.typ != "" {
		s = c.field + " " + c.typ
	} else if c.field != "" {
		s = c.field
	}
	if s == "" {
		s = "cause"
	}
	if c.rule == "" {
		return s + " (value not shown)"
	}
	return s + " (value not shown; rule: " + c.rule + ")"
}

// policyInfo is what a recognised refusal by a policy or webhook says about itself.
type policyInfo struct {
	kind string
	name string // a name that passed validPolicyName, or ""
}

// view is everything a status shows in public.
type view struct {
	status string
	reason metav1.StatusReason
	code   int32
	retry  int32
	causes []cause
	policy string // the sentence of a refusal by an admission policy, when there is one
	kind   string // the kind of the details, when the caller gave none
	pinfo  policyInfo
	verb   string // the verb a missing right refused, one of refusedVerbs, or ""
}

// refusedVerbs are the verbs a role can hold for a resource. Only these words are ever shown.
var refusedVerbs = map[string]bool{
	"get": true, "list": true, "watch": true, "create": true, "update": true, "patch": true, "delete": true,
	"deletecollection": true, "bind": true, "escalate": true, "impersonate": true,
}

// missingRight is what the API server's authorizer writes after "is forbidden: ". The user is quoted by the server
// and is passed over, never shown.
var missingRight = regexp.MustCompile(`^User "(?:[^"\\]|\\.){0,512}" cannot ([a-z]{1,20}) resource "`)

// refusedVerb is the verb a missing right refused. It is read only where the authorizer writes it, and only a word
// of refusedVerbs is returned.
func refusedVerb(s metav1.Status) string {
	if s.Reason != metav1.StatusReasonForbidden {
		return ""
	}
	var m []string
	if loc := refusedHead.FindStringIndex(s.Message); loc != nil {
		m = missingRight.FindStringSubmatch(s.Message[loc[1]:])
	} else {
		m = refusedPublic.FindStringSubmatch(s.Message)
	}
	if m == nil || !refusedVerbs[m[1]] {
		return ""
	}
	return m[1]
}

// refusedPublic is the whole text PublicStatus writes for a missing right, with what prefix can put in front, so
// that a status made public twice keeps the verb. Anything before it, such as the words of a webhook whose own
// call was refused, is not ours.
var refusedPublic = regexp.MustCompile(`^(?:[A-Za-z0-9.:_/?-]+(?: [A-Za-z0-9.:_/?-]+){0,2} failed: )?403 Forbidden(?:, [A-Za-z0-9.:_/?-]{1,63})?; no right to ([a-z]{1,20})$`)

// refusedHead is forbiddenPrefix, or the same without a name, as for a list or a create.
var refusedHead = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}(?: "[A-Za-z0-9.:_-]{0,253}")? is forbidden: `)

func analyse(s metav1.Status, obj Object, o *options) view {
	v := view{status: statusWord(s.Status), reason: knownReason(s.Reason), code: knownCode(s.Code)}
	if s.Details != nil {
		v.retry = s.Details.RetryAfterSeconds // a number, kept as it is: SuggestsClientDelay reads it
	}
	objUnknown := obj.unknown()
	named := trustedKind(s) != ""
	unknown := objUnknown && !named
	realSecret := obj.isSecret() || aboutSecret(s)
	secret := realSecret || unknown // an unknown kind counts as a Secret
	if objUnknown && named {
		v.kind = cut(cleanName(trustedKind(s)), 63)
	}
	custom := obj.isCustom() || (s.Details != nil && isCustomGroup(s.Details.Group))
	if !realSecret && !unknown {
		// the text of a webhook is shown only for a known object (its details are its own); the text
		// of a policy of the API server only when the details name a kind that is no Secret
		textOK := func(policyKind string) bool {
			if policyKind == PolicyKindAdmissionWebhook {
				return !objUnknown
			}
			return !unknown
		}
		if sentence, info, ok := policyIn(s, o, textOK); ok {
			v.policy = sentence
			v.pinfo = info
			return v
		}
	}
	if secret {
		// a Secret or an unknown object: the name of the refusing policy, if the server wrote it at the
		// place it writes it, and nothing else
		if kind, name, ok := strictPolicy(s.Message); ok {
			v.policy = withHint(refusedUnnamed, o)
			if name != "" {
				v.policy = withHint("Refused by policy "+name+"; its text is not shown here.", o)
			}
			v.pinfo = policyInfo{kind: kind, name: name}
			return v // as for any other refusal: no causes
		}
	}
	v.verb = refusedVerb(s) // only here: when a policy or webhook refused, no right of the caller is missing
	if s.Details != nil {
		for _, c := range s.Details.Causes {
			if pc, ok := publicCause(c, secret, custom); ok {
				v.causes = append(v.causes, pc)
			}
		}
	}
	sortCauses(v.causes)
	dedup := v.causes[:0]
	for _, c := range v.causes {
		if len(dedup) == 0 || c != dedup[len(dedup)-1] {
			dedup = append(dedup, c)
		}
	}
	v.causes = dedup
	if len(v.causes) > 20 {
		// the types predicates ask for are kept first, the rest fill up in the sorted order
		var keep []cause
		for _, c := range v.causes {
			if askedFor[c.typ] {
				keep = append(keep, c)
			}
		}
		if len(keep) > 20 {
			keep = keep[:20]
		}
		for _, c := range v.causes {
			if len(keep) >= 20 {
				break
			}
			if !askedFor[c.typ] {
				keep = append(keep, c)
			}
		}
		sortCauses(keep)
		v.causes = keep
	}
	return v
}

// askedFor are the cause types that predicates (apierrors.IsUnexpectedServerError, HasStatusCause,
// IsNamespaceTerminating) ask for: they are never cut away.
var askedFor = map[string]bool{
	string(metav1.CauseTypeUnexpectedServerResponse): true,
	string(metav1.CauseTypeResourceVersionTooLarge):  true,
	"NamespaceTerminating":                           true,
}

func sortCauses(cs []cause) {
	sort.Slice(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if a.field != b.field {
			return a.field < b.field
		}
		if a.typ != b.typ {
			return a.typ < b.typ
		}
		return a.rule < b.rule
	})
}

func (v view) message(obj Object, step string) string {
	var sb strings.Builder
	if p := prefix(obj, step); p != "" {
		sb.WriteString(p + ":")
	}
	word := func(w string) {
		if sb.Len() > 0 {
			sb.WriteString(" ")
		}
		sb.WriteString(w)
	}
	if v.code > 0 {
		word(strconv.Itoa(int(v.code)))
	}
	if v.reason != "" {
		word(string(v.reason))
	}
	if v.code == 0 && v.reason == "" {
		word("error status")
	}
	if v.kind != "" {
		sb.WriteString(", " + v.kind)
	}
	if v.verb != "" {
		sb.WriteString("; no right to " + v.verb)
	}
	if v.policy != "" {
		sb.WriteString("; " + v.policy)
		return cut(sb.String(), MaxLength)
	}
	for _, c := range v.causes {
		sb.WriteString("; ")
		sb.WriteString(c.String())
	}
	return cut(sb.String(), MaxLength)
}

// shortStatus is the text of a status without a reason (a server-side apply refusal is HTTP 500 and no
// reason): the code only, never the message.
func (v view) shortStatus(obj Object, step string) string {
	s := lead(obj, step)
	if v.code > 0 {
		s += strconv.Itoa(int(v.code))
	} else {
		s += "error status"
	}
	return s + " (its text is not shown here)"
}

func statusWord(s string) string {
	if s == metav1.StatusSuccess {
		return metav1.StatusSuccess
	}
	return metav1.StatusFailure
}

// knownReason keeps a reason metav1 defines and turns any other into "", which apierrors treats by the
// code, as it does for a reason it does not know.
func knownReason(r metav1.StatusReason) metav1.StatusReason {
	switch r {
	case metav1.StatusReasonUnauthorized, metav1.StatusReasonForbidden, metav1.StatusReasonNotFound,
		metav1.StatusReasonAlreadyExists, metav1.StatusReasonConflict, metav1.StatusReasonGone,
		metav1.StatusReasonInvalid, metav1.StatusReasonServerTimeout, metav1.StatusReasonStoreReadError,
		metav1.StatusReasonTimeout, metav1.StatusReasonTooManyRequests, metav1.StatusReasonBadRequest,
		metav1.StatusReasonMethodNotAllowed, metav1.StatusReasonNotAcceptable,
		metav1.StatusReasonRequestEntityTooLarge, metav1.StatusReasonUnsupportedMediaType,
		metav1.StatusReasonInternalError, metav1.StatusReasonExpired, metav1.StatusReasonServiceUnavailable:
		return r
	}
	return metav1.StatusReasonUnknown
}

func knownCode(c int32) int32 {
	if c >= 100 && c <= 599 {
		return c
	}
	return 0
}

// knownCauseType keeps a cause type the API server defines (every metav1.CauseType, every
// field.ErrorType the server uses, NamespaceTerminating of k8s.io/api/core/v1); any other becomes "",
// like an unknown reason: a webhook can set both freely.
func knownCauseType(t metav1.CauseType) string {
	switch t {
	case metav1.CauseTypeFieldValueNotFound, metav1.CauseTypeFieldValueRequired, metav1.CauseTypeFieldValueDuplicate,
		metav1.CauseTypeFieldValueInvalid, metav1.CauseTypeFieldValueNotSupported, metav1.CauseTypeForbidden,
		metav1.CauseTypeTooLong, metav1.CauseTypeTooMany, metav1.CauseTypeInternal, metav1.CauseTypeTypeInvalid,
		metav1.CauseTypeUnexpectedServerResponse, metav1.CauseTypeFieldManagerConflict,
		metav1.CauseTypeResourceVersionTooLarge, "NamespaceTerminating":
		return string(t)
	}
	return ""
}

var secretSegments = map[string]bool{"data": true, "stringData": true, "type": true, "immutable": true, "metadata": true, "patch": true}

// notChecked is the second cause the API server adds to a refused custom resource: it says nothing
// about the object, only that the CEL rules did not run.
const notChecked = "some validation rules were not checked because the object was invalid; correct the existing errors to complete validation"

func publicCause(c metav1.StatusCause, secret, custom bool) (cause, bool) {
	if strings.HasSuffix(c.Message, ": "+notChecked) {
		return cause{}, false
	}
	typ := knownCauseType(c.Type)
	if secret {
		seg := firstSegment(c.Field)
		if !secretSegments[seg] {
			seg = "" // the type stays: a predicate (IsUnexpectedServerError, HasStatusCause) asks for it
		}
		if seg == "" && typ == "" {
			return cause{}, false
		}
		return cause{typ: typ, field: seg}, true
	}
	pc := cause{typ: typ, field: publicPath(c.Field)}
	if custom {
		pc.field = capSegments(pc.field, 2)
	}
	if strings.TrimPrefix(c.Field, ".") != "patch" && firstSegment(c.Field) != "patch" {
		pc.rule = publicRule(c.Message, c.Field, typ)
	}
	return pc, true
}

func isNameStart(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isNameChar(c byte) bool {
	return isNameStart(c) || c >= '0' && c <= '9' || c == '_'
}

// firstSegment is the first plain field name of a path, or "".
func firstSegment(field string) string {
	f := strings.TrimPrefix(field, ".")
	i := 0
	for i < len(f) && isNameChar(f[i]) {
		i++
	}
	if i == 0 || i > 63 || !isNameStart(f[0]) {
		return ""
	}
	if i < len(f) && f[i] != '.' && f[i] != '[' {
		return ""
	}
	return f[:i]
}

func allDigits(s string) bool {
	if s == "" || len(s) > 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// publicPath keeps the path up to the first part that is not a plain field name or a list index. A map
// key in brackets, and everything after it, is cut off.
func publicPath(field string) string {
	f := strings.TrimPrefix(field, ".")
	var out []byte
	i := 0
	for i < len(f) {
		if f[i] == '[' {
			j := strings.IndexByte(f[i:], ']')
			if j < 0 || !allDigits(f[i+1:i+j]) {
				break
			}
			out = append(out, f[i:i+j+1]...)
			i += j + 1
			continue
		}
		segStart := i
		if f[i] == '.' {
			i++
		} else if len(out) > 0 {
			break // a name right after "]": not a shape of a path
		}
		nameStart := i
		for i < len(f) && isNameChar(f[i]) {
			i++
		}
		if i == nameStart || !isNameStart(f[nameStart]) || i-nameStart > 63 {
			break
		}
		if i < len(f) && f[i] != '.' && f[i] != '[' {
			break
		}
		if len(out)+(i-segStart) > 160 {
			break
		}
		out = append(out, f[segStart:i]...)
		if mapFields[f[nameStart:i]] {
			break // the keys of a map are not shown, however the server writes them
		}
	}
	return string(out)
}

// mapFields are the fields that hold a map whose keys a person types. The server writes a key in
// brackets (data[key]) or, in a server-side apply conflict, as a dotted part (.data.key); the path stops
// at the map either way.
var mapFields = map[string]bool{
	"data": true, "stringData": true, "binaryData": true, "annotations": true, "labels": true,
	"matchLabels": true, "nodeSelector": true,
}

// A rule text is shown in one of four ways, each only for the shape the API server writes and never
// for text an author of a rule can write freely (a CEL message, a webhook, a policy):
//   - a constant sentence (fixedRules, and wholeRules with a number only);
//   - after `Invalid value: "<quoted>": <path> in body `: one of rulePatterns, when <path> is a plain
//     path that begins with the cause's own field and the cause has the type the schema validation
//     writes for the shape;
//   - after `Unsupported value: "<quoted>": `: the list of an enum, for a cause of type NotSupported.
//
// What cannot be told apart: the content of "should match '<pattern>'" is the pattern of the schema, and
// an author of a CEL messageExpression can write the same words, with any text in the quotes, when the
// field begins the path. The shape is the only check there is.
type rulePattern struct {
	re  *regexp.Regexp
	typ string // the cause type the shape comes with
}

var rulePatterns = []rulePattern{
	{regexp.MustCompile(`^should match '[^']{0,200}'$`), string(metav1.CauseTypeFieldValueInvalid)},
	{regexp.MustCompile(`^must be of type (string|integer|number|boolean|array|object|null): "(string|integer|number|boolean|array|object|null)"$`), string(metav1.CauseTypeTypeInvalid)},
}

// wholeRules are messages that carry no value at all.
var wholeRules = []rulePattern{
	{regexp.MustCompile(`^Too long: may not be more than [0-9]{1,9} bytes$`), string(metav1.CauseTypeTooLong)},
}

// fixedRules are constants: when the message ends in one of them (after ": ") or is one of them, the
// constant is shown, not the message. They hold no free part.
var fixedRules = []string{
	"field is immutable",
	"field is immutable when `immutable` is set",
	"`selector` does not match template `labels`",
	"must be greater than or equal to 0",
	"a valid config key must consist of alphanumeric characters, '-', '_' or '.' (e.g. 'key.name',  or 'KEY_NAME',  or 'key-name', regex used for validation is '[-._a-zA-Z0-9]+')",
	"a lowercase RFC 1123 label must consist of lower case alphanumeric characters or '-', and must start and end with an alphanumeric character (e.g. 'my-name',  or '123-abc', regex used for validation is '[a-z0-9]([-a-z0-9]*[a-z0-9])?')",
}

// supportedValues reports the rule "supported values: "a", "b"": the list of an enum, which the schema
// holds, checked value by value (1 to 20 values of 1 to 60 plain characters).
func supportedValues(s string) bool {
	const head = "supported values: "
	if !strings.HasPrefix(s, head) {
		return false
	}
	vals := strings.Split(s[len(head):], ", ")
	if len(vals) < 1 || len(vals) > 20 {
		return false
	}
	for _, v := range vals {
		if len(v) < 3 || len(v) > 62 || v[0] != '"' || v[len(v)-1] != '"' {
			return false
		}
		for i := 1; i < len(v)-1; i++ {
			c := v[i]
			if !isNameChar(c) && c != '.' && c != '/' && c != '-' {
				return false
			}
		}
	}
	return true
}

// plainPath reports a path as the schema validation writes it ("spec.a[0].b") that begins with the
// cause's own field (a leading dot is ignored on both sides).
func plainPath(path, field string) bool {
	p, f := strings.TrimPrefix(path, "."), strings.TrimPrefix(field, ".")
	if p == "" || f == "" || !strings.HasPrefix(p, f) {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !isNameChar(c) && c != '.' && c != '[' && c != ']' && c != '-' {
			return false
		}
	}
	return true
}

// publicRule returns the rule text to show for a cause of this field and type, or "".
func publicRule(msg, field, typ string) string {
	for _, w := range wholeRules {
		if typ == w.typ && w.re.MatchString(msg) {
			return msg
		}
	}
	if rest, kind, ok := afterQuotedValue(msg); ok {
		switch kind {
		case "Unsupported value: ":
			if typ == string(metav1.CauseTypeFieldValueNotSupported) && supportedValues(rest) {
				return rest
			}
		default:
			if i := strings.Index(rest, " in body "); i >= 0 && plainPath(rest[:i], field) {
				tail := rest[i+len(" in body "):]
				for _, p := range rulePatterns {
					if typ == p.typ && p.re.MatchString(tail) {
						return tail
					}
				}
			}
		}
	}
	for _, r := range fixedRules {
		if msg == r || strings.HasSuffix(msg, ": "+r) {
			return r
		}
	}
	return ""
}

// afterQuotedValue returns what follows `Invalid value: "<quoted value>": ` (or `Unsupported value:`)
// when the value is a quoted string, so that it can be cut off for certain.
func afterQuotedValue(msg string) (string, string, bool) {
	var rest, kind string
	switch {
	case strings.HasPrefix(msg, "Invalid value: "):
		rest, kind = msg[len("Invalid value: "):], "Invalid value: "
	case strings.HasPrefix(msg, "Unsupported value: "):
		rest, kind = msg[len("Unsupported value: "):], "Unsupported value: "
	default:
		return "", "", false
	}
	q, err := strconv.QuotedPrefix(rest)
	if err != nil || len(q) < 2 || q[0] != '"' {
		return "", "", false
	}
	rest = rest[len(q):]
	if !strings.HasPrefix(rest, ": ") {
		return "", "", false
	}
	return rest[2:], kind, true
}

const (
	refusedUnnamed = "Refused by an admission policy; its text is not shown here."
)

// validPolicyName: lower-case letters, digits, "-" and ".", 1 to 253 characters.
func validPolicyName(n string) bool {
	if n == "" || len(n) > 253 {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// strictPolicy recognises a refusal for the objects that show nothing of it but the name of the policy: a
// Secret and an object that is not known. Only the message counts, never a cause, and only where the
// server writes the name: a webhook at the very start, a ValidatingAdmissionPolicy at the start or right
// after the server's own "is forbidden: ". The name is "" when it is not clean or not followed by the
// server's next words.
func strictPolicy(msg string) (kind, name string, ok bool) {
	const hook, hookUnnamed, vap = `admission webhook "`, "admission webhook denied the request", "ValidatingAdmissionPolicy '"
	if strings.HasPrefix(msg, hookUnnamed) { // the form PublicStatus writes when the name is not shown
		return PolicyKindAdmissionWebhook, "", true
	}
	if after, found := strings.CutPrefix(msg, hook); found {
		n, rest, _ := strings.Cut(after, `"`)
		if validPolicyName(n) && strings.HasPrefix(rest, " denied the request") {
			name = n
		}
		return PolicyKindAdmissionWebhook, name, true
	}
	if loc := forbiddenPrefix.FindStringIndex(msg); loc != nil {
		msg = msg[loc[1]:]
	}
	if after, found := strings.CutPrefix(msg, vap); found {
		n, rest, _ := strings.Cut(after, "'")
		if validPolicyName(n) && (strings.HasPrefix(rest, " with binding '") || strings.HasPrefix(rest, " denied request: ")) {
			name = n
		}
		return PolicyKindValidatingAdmissionPolicy, name, true
	}
	return "", "", false
}

// forbiddenPrefix is how the API server starts the message of an admission refusal: `<resource> "<name>"
// is forbidden: `.
var forbiddenPrefix = regexp.MustCompile(`^[A-Za-z0-9.]{1,100} "[A-Za-z0-9._-]{0,253}" is forbidden: `)

// policyIn looks for a refusal by an admission policy in the places the API server writes it: the start
// of the message, the message after `<resource> "<name>" is forbidden: `, and the message of a cause
// that has neither a type nor a field.
func policyIn(s metav1.Status, o *options, textOK func(policyKind string) bool) (string, policyInfo, bool) {
	cands := []string{s.Message}
	if loc := forbiddenPrefix.FindStringIndex(s.Message); loc != nil {
		cands = append(cands, s.Message[loc[1]:])
	}
	if s.Details != nil {
		for _, c := range s.Details.Causes {
			if c.Type == "" && c.Field == "" {
				cands = append(cands, c.Message)
			}
		}
	}
	for _, c := range cands {
		if sentence, info, ok := policyRefusal(c, o, textOK); ok {
			return sentence, info, true
		}
	}
	return "", policyInfo{}, false
}

// policyRefusal recognises the two forms the API server writes for a refusal by an admission policy
// (anchored at the start of the status message, which the server writes) and returns the public
// sentence.
func policyRefusal(msg string, o *options, textOK func(policyKind string) bool) (string, policyInfo, bool) {
	var kind, name, text string
	switch {
	case strings.HasPrefix(msg, "ValidatingAdmissionPolicy '"):
		kind = PolicyKindValidatingAdmissionPolicy
		after := msg[len("ValidatingAdmissionPolicy '"):]
		j := strings.IndexByte(after, '\'')
		if j < 0 {
			return withHint(refusedUnnamed, o), policyInfo{kind: kind}, true
		}
		name, after = after[:j], after[j+1:]
		const denied = " denied request: "
		k := strings.Index(after, denied)
		if k < 0 || (!strings.HasPrefix(after, " with binding '") && k != 0) {
			return withHint(refusedUnnamed, o), policyInfo{kind: kind}, true
		}
		text = after[k+len(denied):]
	case strings.HasPrefix(msg, `admission webhook "`):
		kind = PolicyKindAdmissionWebhook
		after := msg[len(`admission webhook "`):]
		j := strings.IndexByte(after, '"')
		if j < 0 {
			return withHint(refusedUnnamed, o), policyInfo{kind: kind}, true
		}
		name, after = after[:j], after[j+1:]
		const denied = " denied the request"
		if !strings.HasPrefix(after, denied) {
			return withHint(refusedUnnamed, o), policyInfo{kind: kind}, true
		}
		after = after[len(denied):]
		text = strings.TrimPrefix(after, ": ")
	case strings.HasPrefix(msg, "admission webhook denied the request"):
		// the form PublicStatus writes when the name is not shown
		return withHint(refusedUnnamed, o), policyInfo{kind: PolicyKindAdmissionWebhook}, true
	default:
		return "", policyInfo{}, false
	}
	if !validPolicyName(name) {
		return withHint(refusedUnnamed, o), policyInfo{kind: kind}, true
	}
	if _, listed := o.policies[Policy{Kind: kind, Name: name}]; listed && textOK(kind) {
		return "Refused by policy " + name + "; the policy's own text: " + strconv.Quote(clean(text, 400)),
			policyInfo{kind: kind, name: name}, true
	}
	return withHint("Refused by policy "+name+"; its text is not shown here.", o), policyInfo{kind: kind, name: name}, true
}

func withHint(s string, o *options) string {
	if o.hint != "" {
		return s + " " + o.hint
	}
	return s
}

// capSegments keeps the first n dotted names of a path. Below the first level of a custom resource a
// name may be a map key somebody typed, which the server writes as a dotted part like any field.
func capSegments(path string, n int) string {
	dots := 0
	for i := 0; i < len(path); i++ {
		if path[i] == '.' {
			dots++
			if dots == n {
				return path[:i]
			}
		}
	}
	return path
}

// refusalOf reports a status in which a refusal by an admission policy or webhook is recognised, and
// the kind of that policy.
func refusalOf(s metav1.Status) (string, bool) {
	_, info, ok := policyIn(s, &options{}, func(string) bool { return false })
	return info.kind, ok
}

// trustedKind is the kind the details of a status name, or "": a webhook writes its own details, so
// for its refusal the kind counts for nothing (see aboutSecret for the one way it still counts).
func trustedKind(s metav1.Status) string {
	if s.Details == nil {
		return ""
	}
	if k, ok := refusalOf(s); ok && k == PolicyKindAdmissionWebhook {
		return ""
	}
	return strings.TrimSpace(s.Details.Kind)
}

// webhookMessage is the message PublicStatus gives a webhook's refusal: the server's own words, with no
// lead in front, so that a consumer that recognises such a refusal by its message still does. The name
// is there where the name of a policy is shown; the text of the refusal never is.
func webhookMessage(v view) string {
	s := "admission webhook"
	if v.pinfo.kind == PolicyKindAdmissionWebhook && v.pinfo.name != "" {
		s += ` "` + v.pinfo.name + `"`
	}
	return s + " denied the request"
}
