package errortext

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// THESE WORDS ARE AN INTERFACE. Alert rules and log searches outside this repository find faults by them,
// and they go quiet when a word changes: nothing here or there fails. So this test has each text whole.
// Before you change one, tell the owners of the default alerts of the platform (observability), and
// release the rule that knows both wordings first.
func TestTheWordsThatAlertsSearchForAreFixed(t *testing.T) {
	api := func(code int32, reason metav1.StatusReason) error {
		return statusErr(metav1.Status{Status: metav1.StatusFailure, Code: code, Reason: reason, Message: "the server's own words"})
	}
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	for _, c := range []struct {
		err  error
		want string
	}{
		// answers of an API server: the code and the reason
		{api(403, metav1.StatusReasonForbidden), "403 Forbidden"},
		{api(404, metav1.StatusReasonNotFound), "404 NotFound"},
		{api(409, metav1.StatusReasonConflict), "409 Conflict"},
		{api(409, metav1.StatusReasonAlreadyExists), "409 AlreadyExists"},
		{api(429, metav1.StatusReasonTooManyRequests), "429 TooManyRequests"},
		{api(503, metav1.StatusReasonServiceUnavailable), "503 ServiceUnavailable"},
		// no answer
		{context.DeadlineExceeded, "deadline exceeded"},
		{context.Canceled, "canceled"},
		{timeout, "network timeout"},
		{refused, "connection refused"},
		{&net.DNSError{Err: "no such host", Name: "h", IsNotFound: true}, "DNS lookup failed"},
		{x509.UnknownAuthorityError{}, "TLS certificate signed by an unknown authority"},
		{x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h"}, "TLS certificate does not match the host name"},
		{x509.CertificateInvalidError{Reason: x509.Expired}, "TLS certificate is not valid"},
		{&tls.CertificateVerificationError{Err: errors.New("x")}, "TLS certificate verification failed"},
		{tls.RecordHeaderError{Msg: "x"}, "TLS handshake failed: the peer does not speak TLS"},
		{tls.AlertError(40), "TLS handshake failed: alert from the peer"},
		// not recognised
		{errors.New("x"), "*errors.errorString (its text is not shown here)"},
	} {
		want := "get Widget n/w failed: " + c.want
		if got := PublicText(fmt.Errorf("calling: %w", c.err), Object{Kind: "Widget", Namespace: "n", Name: "w"}, "get"); got != want {
			t.Errorf("got %q, want %q: alerts search for these words, see the comment above", got, want)
		}
	}
}
