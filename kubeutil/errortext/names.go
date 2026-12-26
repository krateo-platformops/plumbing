package errortext

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// gap is written for an argument that is missing or empty.
	gap = "?"
	// placeholder is the place of one argument in the words of Newf and Withf.
	placeholder = "{}"
	// maxListNames and maxListBytes limit a list of names; what is left out is counted.
	maxListNames = 10
	maxListBytes = 400
)

// File is the path of a file inside a chart, relative to the chart. It is shown when it has the form the
// package accepts for the name of a template (letters, digits and _ . / -, at most 120 bytes); any other
// path is shown as "?" as a whole.
type File string

var chartFilePath = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,120}$`)

// Nameable is the closed set of types that [Of] accepts. There is no plain string in it, no error and no
// fmt.Stringer: the author says with the type what a part is.
type Nameable interface {
	Object | File |
		types.NamespacedName | []types.NamespacedName |
		schema.GroupKind | schema.GroupVersionKind |
		schema.GroupResource | schema.GroupVersionResource |
		int | int32 | int64 | time.Duration
}

// Arg is one part for a "{}" in the words of [Newf] and [Withf]. [Of] is the only way to make one; the zero
// Arg is shown as "?".
type Arg struct {
	text   string
	secret bool // the part names a Secret
}

// Of makes an argument from a value of one of the types of [Nameable]:
//
//	Object                Role ns/name (what is empty is left out)
//	NamespacedName        ns/name, or name
//	[]NamespacedName      a/x, a/y and 3 more (at most 10 names)
//	GroupKind             Widget.example.org, or the kind alone for the empty group
//	GroupVersionKind      Widget.v1.example.org
//	GroupResource         widgets.example.org
//	GroupVersionResource  widgets.v1.example.org
//	File                  templates/role.yaml
//	an integer, a time.Duration
//
// Every name is cleaned to the characters a Kubernetes name can hold and limited in length.
//
// Name a Secret with an Object: a NamespacedName and a list carry no kind, so the error can't remember that it
// is about a Secret.
//
// THE TYPE DOES NOT PROVE WHERE A NAME COMES FROM. Pass only the names of objects the program itself asked
// for or found, never something that was read from the contents of an object.
func Of[T Nameable](v T) Arg {
	switch x := any(v).(type) {
	case Object:
		return Arg{text: strings.Join(nonEmpty(cleanName(x.Kind), nsName(x.Namespace, x.Name)), " "), secret: x.isSecret()}
	case File:
		if chartFilePath.MatchString(string(x)) {
			return Arg{text: string(x)}
		}
		return Arg{}
	case types.NamespacedName:
		return Arg{text: nsName(x.Namespace, x.Name)}
	case []types.NamespacedName:
		return Arg{text: nameList(x)}
	case schema.GroupKind:
		return Arg{text: dotted(x.Kind, x.Group), secret: isSecretKind(x.Kind)}
	case schema.GroupVersionKind:
		return Arg{text: dotted(x.Kind, x.Version, x.Group), secret: isSecretKind(x.Kind)}
	case schema.GroupResource:
		return Arg{text: dotted(x.Resource, x.Group), secret: isSecretKind(x.Resource)}
	case schema.GroupVersionResource:
		return Arg{text: dotted(x.Resource, x.Version, x.Group), secret: isSecretKind(x.Resource)}
	case int:
		return Arg{text: strconv.Itoa(x)}
	case int32:
		return Arg{text: strconv.FormatInt(int64(x), 10)}
	case int64:
		return Arg{text: strconv.FormatInt(x, 10)}
	case time.Duration:
		return Arg{text: x.String()}
	}
	return Arg{}
}

// Newf returns an error like [New] whose words have a place, "{}", for each argument:
//
//	errortext.Newf("waiting for {} to establish {}", errortext.Of(name), errortext.Of(kind))
//
// The words are a constant, as for New, and an argument comes from [Of]. A place without an argument is
// shown as "?", an argument without a place is dropped. Printf verbs mean nothing here.
func Newf(words fixed, args ...Arg) *Error {
	text, secret := fill(words, args)
	return &Error{public: cut(text, MaxLength), secret: secret}
}

// Withf is [With] with a place, "{}", for each argument (see [Newf]). The text of err always comes last;
// words that belong after it go in front of it. It returns nil for a nil err. When an argument names a
// Secret, the result remembers it as if err concerned one.
func Withf(err error, words fixed, args ...Arg) error {
	if err == nil {
		return nil
	}
	text, secret := fill(words, args)
	return withText(err, text, secret)
}

// Withf returns an error for one case of e, a sentinel made with [New]: the text is the text of e, the
// words with their arguments (see [Newf]) and the public text of cause, joined by ": ". errors.Is finds
// both e and cause; following Unwrap leads to cause.
//
// A nil cause is a case without one: the result is still an error, unlike that of the function [Withf].
//
//	var ErrNotOurs = errortext.New("the object belongs to somebody else")
//	return ErrNotOurs.Withf(err, "reading {}", errortext.Of(obj))
func (e *Error) Withf(cause error, words fixed, args ...Arg) error {
	text, secret := fill(words, args)
	if e == nil {
		if cause == nil {
			return &Error{public: cut(text, MaxLength), secret: secret}
		}
		return withText(cause, text, secret)
	}
	text = strings.Join(nonEmpty(e.public, text), ": ")
	secret = secret || e.secret
	if cause == nil {
		return &Error{public: cut(text, MaxLength), private: e, secret: secret, unrec: e.unrec}
	}
	w := withText(cause, text, secret)
	w.private = &sentinelCase{sentinel: e, cause: cause}
	return w
}

// sentinelCase is the original of an error made by the method [Error.Withf]. To a reader that follows
// Unwrap it is a wrapper of the cause and nothing else, so the chain ends at the cause's own type;
// errors.Is finds the sentinel as well.
type sentinelCase struct {
	sentinel *Error
	cause    error
}

func (c *sentinelCase) Error() string        { return c.cause.Error() }
func (c *sentinelCase) Unwrap() error        { return c.cause }
func (c *sentinelCase) Is(target error) bool { return errors.Is(c.sentinel, target) }

// fill puts the arguments into their places and reports whether one of them names a Secret.
func fill(words fixed, args []Arg) (string, bool) {
	secret := false
	for _, a := range args {
		secret = secret || a.secret
	}
	var sb strings.Builder
	rest := string(words)
	for i := 0; ; i++ {
		before, after, found := strings.Cut(rest, placeholder)
		sb.WriteString(before)
		if !found {
			return sb.String(), secret
		}
		if i < len(args) && args[i].text != "" {
			sb.WriteString(args[i].text)
		} else {
			sb.WriteString(gap)
		}
		rest = after
	}
}

// nsName is "namespace/name", the name alone, or "namespace/" when there is no name.
func nsName(namespace, name string) string {
	ns, n := cleanName(namespace), cleanName(name)
	if ns == "" {
		return n
	}
	return ns + "/" + n
}

// dotted joins the parts that are not empty with dots: the form kubectl accepts for a kind or a resource.
func dotted(parts ...string) string {
	for i := range parts {
		parts[i] = cleanName(parts[i])
	}
	return strings.Join(nonEmpty(parts...), ".")
}

// nameList is the names, separated by commas, and the number of those that are left out.
func nameList(names []types.NamespacedName) string {
	var sb strings.Builder
	for i, n := range names {
		text := nsName(n.Namespace, n.Name)
		if text == "" {
			text = gap
		}
		// the first name is always shown: one name is shorter than a list may be long in all but odd cases
		if i > 0 && (i >= maxListNames || sb.Len()+len(", ")+len(text) > maxListBytes) {
			sb.WriteString(" and " + strconv.Itoa(len(names)-i) + " more")
			break
		}
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(text)
	}
	return sb.String()
}

func nonEmpty(parts ...string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
