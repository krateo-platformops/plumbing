package errortext

import "strings"

// fixed is a text written in the source of the program. The type is not exported, so from outside the
// package only a constant converts to it: New and With accept a string literal or an untyped constant,
// and refuse a variable, a result of fmt.Sprintf, a string read from anywhere and a constant that is
// declared with the type string:
//
//	errortext.With(err, "reading the settings")        // builds
//	errortext.With(err, fmt.Sprintf("reading %s", n))  // cannot use ... as fixed value
//
// A package cannot test that a variable does not compile; the check is in the test script, which builds
// a small program outside the package.
type fixed string

// New returns an error whose text is the given words. It is never nil, and as a package variable it
// works with errors.Is, like errors.New:
//
//	var ErrNoSettings = errortext.New("the settings are missing")
//
// The words are fixed: they hold no name, no address, no value and no copy of a server message.
func New(text fixed) *Error {
	return &Error{public: cut(string(text), MaxLength)}
}

// With adds fixed words in front of an error: the public text is the words, ": ", and the public text
// of err (see [PublicText] with no object and no step; one of ours keeps its public text unchanged). It
// returns nil for a nil err, so it can be returned as it is. The result is an error, not an *Error, so
// that a nil does not become a non-nil error value. Unwrap gives err, which stays private; whether err
// concerned a Secret is remembered, so that [FullText] of anything that holds the result is empty, and so
// is whether err was recognised: if it was not, [Diagnosis] and [FullText] of anything that holds the
// result go on into err, however many times it was wrapped with With.
// A tree over the budget is not read: the text says that it has too many parts. When the text is longer
// than [MaxLength] the words and the text are cut, never the sentence "further errors are not shown
// here"; long words leave at least 200 bytes for the text of err. Empty words add nothing.
//
// USE With, NOT fmt.Errorf, TO ADD WORDS. The words of a wrapper made by fmt.Errorf("reading x: %w", err)
// are dropped from the public text, because they may hold anything:
//
//	return fmt.Errorf("reading the settings: %w", err)       // wrong: "reading the settings" is lost
//	return errortext.With(err, "reading the settings")       // right: "reading the settings: <public text>"
//
// Names, addresses and values do not belong in the words, nor does a copy of a server message. To name an
// object, use [Withf]; use [NewError] only for the rare text that has another part that was checked.
func With(err error, text fixed) error {
	if err == nil {
		return nil
	}
	return withText(err, string(text), false)
}

// causeRoom is what stays free for the text of the cause when long words don't fit together with it.
const causeRoom = 200

// withText is With for words that were checked: err is not nil. secret says that the words name a Secret.
func withText(err error, t string, secret bool) *Error {
	inner, cl := render(err, Object{}, "", applyOptions(nil))
	secret = secret || aboutASecret(err, Object{})
	unrec := unrecognisedOf(err, cl)
	if t == "" {
		return &Error{public: cut(inner, MaxLength), private: err, secret: secret, unrec: unrec}
	}
	const tail = "; " + furtherErrors
	core, further := inner, false
	if strings.HasSuffix(inner, tail) {
		core, further = strings.TrimSuffix(inner, tail), true
	}
	room := MaxLength
	if further {
		room -= len(tail)
	}
	const sep = ": "
	joined := cut(t, room-len(sep)-min(len(core), causeRoom)) + sep + core
	joined = cut(joined, room)
	if further {
		joined += tail
	}
	return &Error{public: joined, private: err, secret: secret, unrec: unrec}
}
