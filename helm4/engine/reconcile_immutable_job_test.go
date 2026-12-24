//go:build integration
// +build integration

package engine

// core-provider#403 on a real apiserver. Before the fix (plumbing v1.35.0, measured on kind):
//   A. only a plain Job's pod template changes  -> err=nil changed=false, no revision, Job never updated
//   B. Job template + a Deployment change       -> one immutable error, then err=nil on a FAILED rev 2
//   C. control: Deployment replicas -1          -> the error on every reconcile
// Decided (Diego, 2026-11-10): a chart-changed template on a live Job is reported (Synced=False), and
// a failed latest revision is not converged (the upgrade is retried and its error returned).

import (
	"context"
	"fmt"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

const immutableJobChartDir = "../../helm/v3/testdata/charts/immutable-job"

type jobProbe struct {
	t       *testing.T
	cs      *kubernetes.Clientset
	cli     *client
	ns      string
	release string
	chart   string
}

func newJobProbe(ctx context.Context, t *testing.T, c *envconf.Config, suffix string) *jobProbe {
	cs, err := kubernetes.NewForConfig(c.Client().RESTConfig())
	require.NoError(t, err)
	ns := fmt.Sprintf("%s-%s", namespace, suffix)
	_, err = cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
	require.NoError(t, err)
	cli, err := NewClient(c.Client().RESTConfig(), asCDC(), WithNamespace(ns),
		withDebugLog(func(format string, v ...interface{}) { t.Logf("[helm] "+format, v...) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	p := &jobProbe{t: t, cs: cs, cli: cli, ns: ns, release: "probe", chart: chartArchiveURL(t, immutableJobChartDir)}
	_, err = cli.Install(ctx, p.release, p.chart, &helmconfig.InstallConfig{ActionConfig: &helmconfig.ActionConfig{TakeOwnership: true}})
	require.NoError(t, err)
	return p
}

func (p *jobProbe) liveJobCmd() string {
	j, err := p.cs.BatchV1().Jobs(p.ns).Get(context.Background(), "probe-plain-job", metav1.GetOptions{})
	if err != nil {
		return "<absent>"
	}
	return strings.Join(j.Spec.Template.Spec.Containers[0].Command, " ")
}

func (p *jobProbe) deployEnv() string {
	d, err := p.cs.AppsV1().Deployments(p.ns).Get(context.Background(), "probe-deploy", metav1.GetOptions{})
	require.NoError(p.t, err)
	if e := d.Spec.Template.Spec.Containers[0].Env; len(e) > 0 {
		return e[0].Value
	}
	return ""
}

func (p *jobProbe) latest() (int, helmconfig.Status) {
	rel, err := p.cli.GetRelease(context.Background(), p.release, &helmconfig.GetConfig{})
	require.NoError(p.t, err)
	require.NotNil(p.t, rel)
	return rel.Revision, rel.Status
}

func (p *jobProbe) log(step string, res *helmconfig.ReconcileResult, err error) {
	rev, st := p.latest()
	detail := "-"
	if res != nil {
		detail = fmt.Sprintf("changed=%v jobs=%v retriedFailed=%v", res.Changed, res.ChangedJobTemplates, res.RetriedFailedRelease)
	}
	p.t.Logf("PROBE403 %s step=%s err=%v %s revisions=%d latest=rev %d %s liveJob=%q env=%q",
		p.ns, step, err, detail, helmRevisionCount(p.t, p.cs, p.ns, p.release), rev, st, p.liveJobCmd(), p.deployEnv())
}
