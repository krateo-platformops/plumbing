//go:build envtest

package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// retryEnv is one apiserver shared by the cases; each uses its own release name, and every object name
// starts with it.
type retryEnv struct {
	hc   *client
	kube kubernetes.Interface
	dyn  dynamic.Interface
}

func newRetryEnv(t *testing.T) *retryEnv {
	t.Helper()
	hc := envtestClient(t)
	kube, err := kubernetes.NewForConfig(hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	return &retryEnv{hc, kube, dyn}
}

func (e *retryEnv) cm(t *testing.T, name string) *corev1.ConfigMap {
	t.Helper()
	cm, err := e.kube.CoreV1().ConfigMaps("default").Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

// first is the plain install the retry is for; it must fail.
func (e *retryEnv) first(t *testing.T, rel, url string, vals map[string]any) {
	t.Helper()
	if _, err := e.hc.Install(context.Background(), rel, url, &helmconfig.InstallConfig{Namespace: "default",
		ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err == nil {
		t.Fatal("control: the first install must fail")
	}
}

func (e *retryEnv) last(t *testing.T, rel string) *helmconfig.Release {
	t.Helper()
	r, err := e.hc.GetRelease(context.Background(), rel, &helmconfig.GetConfig{})
	if err != nil || r == nil {
		t.Fatalf("release %s: %v %v", rel, r, err)
	}
	return r
}

func cmDoc(suffix, data string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-" + suffix + "\n  namespace: default\ndata:\n" + data
}

// hookDoc is a hook that fails while .Values.<flag> is "bad" (its namespace does not exist).
func hookDoc(suffix, events, flag string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-" + suffix +
		"\n  namespace: {{ if eq (.Values." + flag + " | default \"ok\") \"bad\" }}no-such-namespace{{ else }}default{{ end }}\n" +
		"  annotations:\n    helm.sh/hook: " + events + "\n    helm.sh/hook-delete-policy: before-hook-creation\ndata:\n  k: v\n"
}

const unlessEdited = "{{- if not .Values.edited }}\n"

// leftoverChart: while not edited, the ConfigMap has a key more and there is one object more.
func leftoverChart() map[string]string {
	return map[string]string{
		"Chart.yaml":          chartYAML,
		"templates/ok.yaml":   cmDoc("ok", "  k: {{ .Values.k | default \"v1\" | quote }}\n"+unlessEdited+"  gone: x\n{{- end }}\n"),
		"templates/orph.yaml": unlessEdited + cmDoc("orphan", "  a: b\n") + "{{- end }}\n",
		"templates/inst.yaml": "{{- if .Release.IsInstall }}\n" + cmDoc("installonly", "  a: b\n") + "{{- end }}\n",
		"templates/pre.yaml":  hookDoc("pre", "pre-install", "pre"),
		"templates/post.yaml": hookDoc("post", "post-install", "post"),
		"templates/up.yaml":   hookDoc("up", "pre-upgrade,post-upgrade", "never"),
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// killer is cfg for a process that dies: from the cut on, none of its requests reach the apiserver.
// cut says whether it dies before or after the given request.
func killer(cfg *rest.Config, cut func(*http.Request) (before, after bool)) (*rest.Config, *atomic.Bool) {
	rc, dead := rest.CopyConfig(cfg), &atomic.Bool{}
	rc.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			before, after := cut(r)
			if before || dead.Load() {
				dead.Store(true)
				return nil, errors.New("killed")
			}
			resp, err := next.RoundTrip(r)
			if after {
				dead.Store(true)
			}
			return resp, err
		})
	})
	return rc, dead
}

// bodyHas reports whether a request's body contains text, leaving the body readable.
func bodyHas(r *http.Request, text string) bool {
	if r.Body == nil {
		return false
	}
	b, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(b))
	return bytes.Contains(b, []byte(text))
}

// beforeRender is a post-renderer that runs f and changes nothing.
type beforeRender func()

func (f beforeRender) Run(b *bytes.Buffer) (*bytes.Buffer, error) { f(); return b, nil }
