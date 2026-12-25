package errortext

import (
	"strconv"
	"strings"
)

// FullTextField is the name of the log field for [FullText].
const FullTextField = "error_full"

// maxFullText is the longest [FullText], in bytes.
const maxFullText = 2000

// FullText returns the texts of the members of err that were NOT recognised, joined with "; ", cut to
// 2000 bytes on a rune boundary, with control characters replaced by spaces. Each member of a tree of
// wraps and joins is checked on its own: a member with an API status (one with a reason), one of ours,
// a class of error, a Helm shape or a flattened API error contributes nothing, and neither does the
// text of a wrapper above such a member (it repeats what is below). One of ours that was made from
// something nobody recognised (by [Wrap], [With] or [NewError]) is read into its original, and the
// unrecognised members of the original are added; the original is judged as an unknown object, whatever
// object it was wrapped for, so FullText may show less for a wrapped error than for the bare one. That is
// intended. It returns "" when nothing is
// unrecognised, and for everything when the object is a Secret or any status in the tree concerns one,
// also one in an original, or when an original's own text speaks of a Secret.
// A member whose own text speaks of a Secret, or whose wording marks it as one to leave out, is left out,
// and so is everything when the text of the whole error speaks of a Secret. A tree over the budget
// (256 nodes, depth 32, the originals read into counted in it) gives "".
//
// IT IS THE ORIGINAL, UNFILTERED TEXT. Use it only when an installation has switched it on to diagnose a
// problem, and only for the log: write it to the log, in the field [FullTextField] only, once per fault
// and object, never to a condition, an event or a trace. A pod's log can be read by anyone who may `get`
// pods/log, which the built-in role "view" includes. This package has no switch; the caller decides.
// A program that exports its logs directly (OTLP, or any other way that does not pass through the pod's
// log) has to drop [FullTextField] there: a log collector that removes the field never sees that path.
// For the normal case use [Diagnosis].
func FullText(err error, obj Object, step string) string {
	if err == nil || tooMany(err) || secretIn(err, obj, true) {
		return ""
	}
	// the text of the whole error speaks of a Secret: it may be the wrapper that says it, not the status
	if mentionsSecret(err.Error()) {
		return ""
	}
	return cut(controlToSpace(strings.Join(unrecognisedTexts(err, obj), "; ")), maxFullText)
}

// unrecognisedTexts returns the texts of the members of err that nothing here recognised, each checked
// on its own, in the order of the tree and without repeats. A status with a reason, one of ours, a class
// (also a Helm shape or a flattened API error) contributes nothing, and a wrapper above something
// recognised contributes nothing either: its own text repeats what is below it. With an unknown object
// (an empty Kind) a status that names no kind contributes nothing; a member that is no status is judged
// as always (its words about a Secret, the API text marks).
func unrecognisedTexts(err error, obj Object) []string {
	items, over, _ := collectMode(err, true)
	if over {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] && !mentionsSecret(s) {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, it := range items {
		judged := obj
		if it.original {
			judged = Object{} // an original is judged as an unknown object, whatever it was wrapped for
		}
		switch it.kind {
		case itemStatus:
			if knownReason(it.status.Reason) != "" {
				continue
			}
			if _, refusal := refusalOf(it.status); refusal {
				continue // a refusal by a policy or webhook is recognised, whatever its reason
			}
			if judged.unknown() && trustedKind(it.status) == "" {
				continue // an unknown object and a status that names no kind: read as about a Secret
			}
			// A status without a reason is not recognised, unless its wording is
			// one of apiTextMarks (a server-side apply refusal of a wrong type).
			if _, ok := classifyAPIText(it.err.Error()); !ok {
				add(it.err.Error())
			}
		case itemLeaf:
			if _, ok := classify(it.err); !ok {
				add(it.err.Error())
			}
		}
	}
	return out
}

// mentionsSecret reports a text that speaks of a Secret in one of the ways the API server, Helm and a
// manifest write its kind. Such a member is left out as a whole: its status may not say the kind.
func mentionsSecret(s string) bool {
	l := strings.ToLower(s)
	for _, m := range []string{"kind=secret", "kind secret", `kind":"secret"`, `kind\":\"secret\"`, "kind: secret", `secret "`, `secrets "`, "secret in version", "as a secret", "struct field secret."} {
		if strings.Contains(l, m) {
			return true
		}
	}
	return false
}

func controlToSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}

// Diagnosis is the line for the log in the normal case: for an error that was NOT recognised it returns
// the Go type chain (type names from reflect, no texts, nothing from the error's fields), the step and
// the length of the error's text; "" for an error that was recognised. One of ours that was made from
// something nobody recognised has its line too, and the type chain goes on into its original. A tree over
// the budget (the originals counted in it) gives the short line with a length of -1.
func Diagnosis(err error, obj Object, step string) string {
	if err == nil {
		return ""
	}
	if tooMany(err) {
		return "types=" + typeName(err) + " step=" + clean(step, 40) + " text_length=-1"
	}
	if _, c := render(err, obj, step, &options{}); !unrecognisedOf(err, c) {
		return ""
	}
	return "types=" + typeChain(err) + " step=" + clean(step, 40) + " text_length=" + strconv.Itoa(unrecognisedLength(err, obj))
}

// typeChain writes the types of an error tree: "A>B" for a wrap, "A[B,C]" for a join.
func typeChain(err error) string {
	var sb strings.Builder
	var walk func(e error, depth int)
	walk = func(e error, depth int) {
		if e == nil || sb.Len() > 400 {
			return
		}
		sb.WriteString(typeName(e))
		if depth >= 12 {
			return
		}
		kids, join := children(e)
		if o := intoOriginal(e); o != nil {
			kids = []error{o} // one of ours that was made from something nobody recognised: its original
		}
		switch {
		case join:
			sb.WriteString("[")
			for i, c := range kids {
				if i >= 8 {
					sb.WriteString(",...")
					break
				}
				if i > 0 {
					sb.WriteString(",")
				}
				walk(c, depth+1)
			}
			sb.WriteString("]")
		case len(kids) == 1:
			sb.WriteString(">")
			walk(kids[0], depth+1)
		}
	}
	walk(err, 0)
	return cut(sb.String(), 400)
}

// unrecognisedLength is the length of what [FullText] would give before it is cut: 0 for a Secret.
func unrecognisedLength(err error, obj Object) int {
	if secretIn(err, obj, true) {
		return 0
	}
	return len(strings.Join(unrecognisedTexts(err, obj), "; "))
}
