// Package errortext turns an error into a text that is fit to show in conditions, events, logs and
// traces: it is built from a list of allowed parts, and it still says what is needed to find the
// fault (what was done, to which object, what the API server answered, and which fields it objected to).
//
// # Who reads the text
//
// The package is for texts that OTHERS read. It is not for the direct answer to a person whose request
// was made with their own credential: there the API server itself decided what they get to see, and a
// program that passes such an answer on leaves it as it is, also because a client may parse it. A
// request a component makes with its own rights is not such an answer, even when a person triggered it:
// that one is cleaned. The component's own log line is cleaned in both cases.
//
// # Design: silence by default
//
// The text is built from a list of ALLOWED parts. Nothing is removed from the original text; the
// original text is never copied at all. A part that is not recognised for certain is left out, and an
// error that is not recognised at all becomes a short form that names only the Go type of its innermost
// error.
//
// # What is shown
//
//   - The step the caller names ("create", "observe", ...), and the object the caller passes (kind,
//     namespace, name). The object always comes from the caller, never from the error: an API error may
//     name no kind at all.
//   - For an API error (anything that errors.As reaches as an apierrors.APIStatus, also inside wrapped
//     and errors.Join-ed errors): the HTTP status code, the reason (only a reason that metav1 defines),
//     and for every cause the cause's type and the field path it names, marked "value not shown".
//   - A rule text ("field is immutable", "should match '^[a-z]+$'"; the "<path> in body" in front of it
//     is cut off, a path is shown only as the field path) only when it is one of a
//     short list of fixed shapes AND the value it follows can be cut off for certain. Anything else is
//     left out.
//   - Field paths are shown up to the first part that is not a plain field name: a map key in brackets
//     (data[key], labels[key], any [key]) and everything after it is cut off; list indexes (items[0]) are
//     kept. A map key that the server writes as a dotted part of the path (a free-form map of a custom
//     resource) cannot be told from a field name. So the path stops at a field known to hold a map (data,
//     stringData, binaryData, labels, annotations, ...) and, for a kind of a custom API group (a dotted
//     group name that does not end in ".k8s.io"), keeps at most two names (spec.field).
//   - The text a CRD author wrote (a CEL rule's message or messageExpression) is never one of the
//     fixed shapes, so it is not shown; the same holds for the text of an admission policy.
//   - A cause type or a reason that the API server does not define becomes empty (a webhook can set both
//     freely). A status without a reason (server-side apply answers HTTP 500 with none) is not
//     recognised: it gets the short form with the step, the object and the code, never its message.
//   - For an object of kind Secret (the kind in any case, singular or plural, in any group; also when
//     only the status's own details name a Secret): the code and reason, and for each cause only the FIRST
//     part of its path when that is one of data, stringData, type, immutable, metadata or patch, and the
//     cause's type. No key, no index, no cause text. The name of a refusing policy is the one thing a refusal adds (next item).
//   - A refusal for a missing right (403 Forbidden, "User ... cannot get resource ..."): also the verb ("no
//     right to get"), read only at the place where the authorizer writes it and only when it is a verb a
//     role can hold. The user, the resource and the namespace of the sentence are not shown.
//   - A refusal by an admission policy or webhook: only that it was refused and, when the server names
//     it in a place that can be separated for certain, the name of the policy. The text of the policy is
//     shown only for a policy the caller lists with [WithPolicyTexts], marked as the policy's own text,
//     and never for a Secret.
//   - An error that is not an API error: a context deadline or cancellation, a network timeout,
//     connection refused, a DNS failure, a TLS or certificate failure and a merge conflict are named by
//     their CLASS only (no addresses, no host names). A Helm template failure is named by the template
//     and line only, a values-schema failure by that fact only.
//
// An API error that lost its type (flattened with %v, or copied into a log line) is still recognised by the
// phrases only an API server writes ("Invalid value: ", "Unsupported value: ", a merge conflict, a
// server-side apply type error) and named by that fact only. When errors are joined, a sibling that holds
// no API status is not shown; the text says so ("further errors are not shown here"), and when the
// sibling is not recognised either the text is the short form, so that Diagnosis names its type.
//
// # Adding words: use With
//
// The words of a wrapper made by fmt.Errorf("reading x: %w", err) are dropped from the public text,
// because they may hold anything. To add words that stay, use With, whose words must be fixed text:
//
//	return fmt.Errorf("reading the settings: %w", err)   // wrong: "reading the settings" is lost
//	return errortext.With(err, "reading the settings")   // right: "reading the settings: <public text>"
//
// With takes only a constant (the type of its argument is not exported), so a variable or a result of
// fmt.Sprintf does not build. Names, addresses and values do not belong in the words, nor does a copy of
// a server message. New makes an error of fixed words for a package variable that works with errors.Is.
// NewError is for the rare text that has a part that was checked.
//
// # Naming objects: use Newf and Withf
//
// Newf and Withf take fixed words with a place, "{}", for each argument. An argument is made with Of, which
// accepts a closed set of types: an Object, a namespaced name or a list of them, a group with its kind or
// resource, a chart file, an integer, a duration. A string does not build.
//
//	return errortext.Withf(err, "reading {} on the target", errortext.Of(obj))
//
// A sentinel made with New has a Withf method of its own: errors.Is finds the sentinel and the cause. Name
// only objects the program itself asked for or found; the type of an argument does not prove that.
//
// # An object that is not known
//
// An Object with an empty Kind says that the caller does not know what the request was about. The kind
// then comes from the details of each status; a status whose details name no kind is read as one about a
// Secret (the least detail, no rule text, no policy text, no FullText for that member; the name of the refusing policy shows when the server wrote it at its usual place, with clean characters), and the text of
// a webhook is never shown, because a webhook writes its own details. For a refusal by a webhook the
// kind of the details counts for nothing (it is the webhook's text), except that a Secret named there
// applies. A refusal by a policy or a webhook is recognised whatever its reason (the API server sets
// none for a webhook): the text names the policy and says that its text is not shown. The text names the kind of the
// details ("observe failed: 409 Conflict, configmaps"); the name of the details is never shown. A member
// that is no status (an unknown error type) is judged as always: FullText keeps working for it, with its
// words about a Secret and the API text marks still applying. With no step and no object the text starts
// with what is known.
//
// # Known limit
//
// The text after "should match" is shown when the message has the exact form of the schema validation,
// path included; a CRD author who writes a messageExpression in that form decides its content.
//
// # The object to pass
//
// Pass the object the REQUEST was about, never the one that is being reconciled. A refusal by a webhook
// has no details, so the error does not say what the request was for; the object given here is what
// decides that a Secret gets the least detail. A controller reconciling a Widget that writes a Secret:
//
//	_, err := client.Create(ctx, secret)
//	if err != nil {
//		return errortext.Wrap(err, errortext.Object{Kind: "Secret", Namespace: ns, Name: name}, "create")
//	}
//
// and not errortext.Object{Kind: "Widget", ...}, which would hide that the request concerned a Secret.
//
// # What is not shown
//
// Anything that is not in the list above: any text of an error that was not recognised; any address or host name; any
// uid, resourceVersion, time, request id, counter, length or hash of a value. The same fault gives the
// same text on every pass.
//
// # The error type
//
// [Error] carries a public text and the original error. Error() returns the PUBLIC text only; the
// original text is available only through the method PrivateText. fmt with %v, %+v, %#v, %s and %q,
// json.Marshal and log/slog show the public text only. Unwrap is kept so that apierrors.IsNotFound,
// apierrors.IsConflict, errors.Is and errors.As keep working. THE UNWRAPPED ERROR IS PRIVATE: whoever
// calls errors.Unwrap, or prints what errors.As returns, takes responsibility for it. Reflection-based
// dumpers (go-spew and the like) can read the private field; do not hand an [Error] to one.
//
// # Where the full text may go
//
// [FullText] returns the full text of an error that was NOT recognised, for the log field
// [FullTextField]. It is for an installation that has switched it on to diagnose a problem; see its
// documentation. [Diagnosis] is the form for normal use.
package errortext
