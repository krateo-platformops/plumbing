package errortext

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/mergepatch"
)

func TestClassesOfErrorsWithoutStatus(t *testing.T) {
	host := newMarker("host")
	addr := &net.TCPAddr{IP: net.ParseIP("203.0.113.9"), Port: 6443}
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	timeout := &net.OpError{Op: "read", Net: "tcp", Addr: addr, Err: os.ErrDeadlineExceeded}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"deadline", fmt.Errorf("Get %q: %w", host, context.DeadlineExceeded), "deadline exceeded"},
		{"canceled", fmt.Errorf("Get %q: %w", host, context.Canceled), "canceled"},
		{"connection refused", fmt.Errorf("Get https://%s: %w", host, refused), "connection refused"},
		{"dns", fmt.Errorf("dial: %w", &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}), "DNS lookup failed"},
		{"net timeout", fmt.Errorf("x: %w", timeout), "network timeout"},
		{"unknown authority", fmt.Errorf("x509 for %s: %w", host, x509.UnknownAuthorityError{}), "TLS certificate signed by an unknown authority"},
		{"hostname", fmt.Errorf("x: %w", x509.HostnameError{Certificate: &x509.Certificate{}, Host: host}), "TLS certificate does not match the host name"},
		{"invalid certificate", fmt.Errorf("x: %w", x509.CertificateInvalidError{Reason: x509.Expired}), "TLS certificate is not valid"},
		{"verification", fmt.Errorf("x: %w", &tls.CertificateVerificationError{Err: errors.New(host)}), "TLS certificate verification failed"},
		{"not tls", fmt.Errorf("x: %w", tls.RecordHeaderError{Msg: host}), "the peer does not speak TLS"},
		{"merge conflict", mergepatch.NewErrConflict("patch "+host, "current "+host), "conflicts with concurrent changes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			text, cl := render(c.err, widget, "observe", &options{})
			if cl != classKnown || !strings.Contains(text, c.want) {
				t.Errorf("class %s text %q, want known with %q", className(cl), text, c.want)
			}
			for n, out := range publicOutputs(t, c.err, widget, "observe") {
				if l := seenIn(out, host); len(l) > 0 {
					t.Errorf("%s shows the host: %s", n, out)
				}
				if strings.Contains(out, "203.0.113.9") {
					t.Errorf("%s shows the address: %s", n, out)
				}
			}
			if full := FullText(c.err, widget, "observe"); full != "" {
				t.Errorf("FullText of a recognised class = %q", full)
			}
		})
	}
}

func TestShortFormNamesTheInnermostType(t *testing.T) {
	m := newMarker("short")
	inner := errors.New("secret " + m)
	err := fmt.Errorf("a %s: %w", m, fmt.Errorf("b: %w", inner))
	got := PublicText(err, widget, "create")
	want := "create Widget n/w failed: *errors.errorString (its text is not shown here)"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
	joined := errors.Join(fmt.Errorf("first %s", m), errors.New("second "+m))
	if got, want := PublicText(joined, widget, "create"), want+"; "+furtherErrors; got != want {
		t.Errorf("joined: got %q want %q", got, want)
	}
	// the controls: the raw text does hold it, and FullText (the one place) does
	if len(seenIn(err.Error(), m)) == 0 {
		t.Fatal("control: the raw text has no marker")
	}
	full := FullText(err, widget, "create")
	if !strings.Contains(full, m) {
		t.Errorf("FullText = %q, want the raw text", full)
	}
	if FullText(err, secret, "create") != "" {
		t.Error("FullText for a Secret must be empty")
	}
	if FullText(nil, widget, "create") != "" || Diagnosis(nil, widget, "create") != "" {
		t.Error("nil must give an empty text")
	}
	long := errors.New(strings.Repeat("é", 3000))
	if f := FullText(long, widget, "create"); len(f) > 2000 || len(f) < 1990 || strings.ContainsRune(f, '\uFFFD') {
		t.Errorf("FullText of a long text is %d bytes", len(f))
	}
	nl := FullText(errors.New("a\nb\x00c\rd"), widget, "create")
	if strings.ContainsAny(nl, "\n\x00\r") {
		t.Errorf("control characters kept: %q", nl)
	}
}

func TestDiagnosisHasTypesOnly(t *testing.T) {
	m := newMarker("diag")
	err := fmt.Errorf("a %s: %w", m, errors.Join(errors.New("x "+m), fmt.Errorf("y: %w", os.ErrNotExist)))
	d := Diagnosis(err, widget, "create")
	want := "types=*fmt.wrapError>*errors.joinError[*errors.errorString,*fmt.wrapError>*errors.errorString] step=create text_length="
	if !strings.HasPrefix(d, want) {
		t.Errorf("Diagnosis = %q, want prefix %q", d, want)
	}
	if len(seenIn(d, m)) > 0 {
		t.Errorf("Diagnosis shows the marker: %q", d)
	}
	// a recognised error has none
	if d := Diagnosis(statusErr(invalid()), widget, "create"); d != "" {
		t.Errorf("Diagnosis of a status = %q", d)
	}
	if d := Diagnosis(context.DeadlineExceeded, widget, "create"); d != "" {
		t.Errorf("Diagnosis of a class = %q", d)
	}
}

func TestStatusInsideJoinAndWraps(t *testing.T) {
	m := newMarker("join")
	a := statusErr(invalid())
	b := apierrors.NewNotFound(schema.GroupResource{Group: "et.example.test", Resource: "widgets"}, m)
	err := fmt.Errorf("outer %s: %w", m, errors.Join(errors.New("x "+m), fmt.Errorf("mid: %w", a), b))
	got := PublicText(err, widget, "observe")
	if !strings.Contains(got, "422 Invalid") || !strings.Contains(got, "404 NotFound") || len(seenIn(got, m)) > 0 {
		t.Errorf("got %q", got)
	}
	if !strings.Contains(got, "; ") {
		t.Errorf("two statuses should both show: %q", got)
	}
}
