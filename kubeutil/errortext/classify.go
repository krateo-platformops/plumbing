package errortext

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"reflect"
	"regexp"
	"strings"
	"syscall"

	"k8s.io/apimachinery/pkg/util/mergepatch"
)

// helm template failures: the template's name and line only. Each pattern is searched anywhere in the
// text (Helm puts its own text in front and joins several errors), and the leftmost match wins.
var helmPatterns = []*regexp.Regexp{
	regexp.MustCompile(`execution error at \(([A-Za-z0-9_./-]{1,120}):([0-9]{1,6})(?::[0-9]{1,6})?\)`),
	regexp.MustCompile(`template: ([A-Za-z0-9_./-]{1,120}):([0-9]{1,6})(?::[0-9]{1,6})?: `),
	regexp.MustCompile(`parse error at \(([A-Za-z0-9_./-]{1,120}):([0-9]{1,6})(?::[0-9]{1,6})?\)`),
	regexp.MustCompile(`YAML parse error on ([A-Za-z0-9_./-]{1,120}): ()`),
}

// a Helm upgrade that reports the refusal of a patch as text: `cannot patch "<name>" with kind <Kind>: `.
var helmPatchRefused = regexp.MustCompile(`cannot patch "[^"]{0,253}" with kind ([A-Za-z][A-Za-z0-9]{0,62}): `)

// helmSchemaPhrases mark values that the chart's values.schema.json refuses: helm/v3's sentence and
// Helm's own, which a program sees when it calls Helm without that check or reads the helm command's output.
var helmSchemaPhrases = []string{
	"do not satisfy the chart's values.schema.json",
	"meet the specifications of the schema(s) in the following chart(s)",
}

// classify names an error that is not an API error by its class, or reports that it cannot.
func classify(err error) (string, bool) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded", true
	case errors.Is(err, context.Canceled):
		return "canceled", true
	}
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var verify *tls.CertificateVerificationError
	var recHdr tls.RecordHeaderError
	var alert tls.AlertError
	switch {
	case errors.As(err, &unknownAuth):
		return "TLS certificate signed by an unknown authority", true
	case errors.As(err, &hostErr):
		return "TLS certificate does not match the host name", true
	case errors.As(err, &invalid):
		return "TLS certificate is not valid", true
	case errors.As(err, &verify):
		return "TLS certificate verification failed", true
	case errors.As(err, &recHdr):
		return "TLS handshake failed: the peer does not speak TLS", true
	case errors.As(err, &alert):
		return "TLS handshake failed: alert from the peer", true
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused", true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "DNS lookup failed", true
	}
	var ne net.Error
	if errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "network timeout", true
	}
	var conflict mergepatch.ErrConflict
	if errors.As(err, &conflict) {
		return "the patch conflicts with concurrent changes; details are not shown", true
	}
	text := err.Error()
	if s, ok := classifyHelm(text); ok {
		return s, true
	}
	return classifyAPIText(text)
}

// apiTextMarks are phrases only an API server writes. An API error that lost its type (flattened with
// %v, or sent through a log line) is still recognised by them, so that its text is never taken for an
// unrecognised one: FullText and Diagnosis stay empty for it, whatever stands in front of the phrase.
var apiTextMarks = []string{
	"Invalid value: ",
	"Unsupported value: ",
	"conflicts with changes made from original to current",
	"&value.valueUnstructured",
}

func classifyAPIText(text string) (string, bool) {
	for _, m := range apiTextMarks {
		if strings.Contains(text, m) {
			return "an API validation error; its text is not shown here", true
		}
	}
	return "", false
}

func classifyHelm(text string) (string, bool) {
	best := -1
	var name, line string
	for _, re := range helmPatterns {
		loc := re.FindStringSubmatchIndex(text)
		if loc == nil || (best >= 0 && loc[0] >= best) {
			continue
		}
		best = loc[0]
		name = text[loc[2]:loc[3]]
		line = ""
		if len(loc) >= 6 && loc[4] >= 0 {
			line = text[loc[4]:loc[5]]
		}
	}
	if best >= 0 {
		where := name
		if line != "" {
			where += ":" + line
		}
		return "chart template failed at " + where + "; its text is not shown here", true
	}
	if m := helmPatchRefused.FindStringSubmatch(text); m != nil {
		return "a patch of an object of kind " + m[1] + " was refused; its text is not shown here", true
	}
	for _, p := range helmSchemaPhrases {
		if strings.Contains(text, p) {
			return "the chart's values do not satisfy its values.schema.json; details are not shown here", true
		}
	}
	return "", false
}

// shortForm names the Go type of the innermost error: "<T> (its text is not shown here)".
func shortForm(err error) string {
	return typeName(innermost(err)) + " (its text is not shown here)"
}

// innermost follows the first child of every node down to the last error; one of ours stops it.
func innermost(err error) error {
	for i := 0; i < maxDepth; i++ {
		kids, _ := children(err)
		var next error
		for _, k := range kids {
			if k != nil {
				next = k
				break
			}
		}
		if next == nil {
			return err
		}
		err = next
	}
	return err
}

// typeName is the Go type of an error, from reflect, in printable ASCII.
func typeName(err error) string {
	if err == nil {
		return "nil"
	}
	return clean(reflect.TypeOf(err).String(), 100)
}
