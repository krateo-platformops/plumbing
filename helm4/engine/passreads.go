package engine

import (
	"bytes"
	"io"
	"maps"
	"sync"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	helmrelease "helm.sh/helm/v4/pkg/release"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/cli-runtime/pkg/resource"
)

// passReads is what one pass of Reconcile reads once and uses several times: the release's records, and the
// objects of a manifest.
//
// Without it every step reads for itself. An unchanged pass listed the release's Secrets three times, decoded
// every stored revision each time, and parsed the stored and the rendered manifest twice each (plumbing#306,
// core-provider#926, core-provider#941).
//
// It serves the part of a pass that only finds out what is to be done. Whatever writes a revision goes through
// the client without it and reads the storage again: another writer may have been there meanwhile.
type passReads struct {
	mu       sync.Mutex
	releases map[string][]*release.Release // by release name, every revision
	objects  map[objectsKey]kube.ResourceList
	// listed and parsed count the real work, for the tests.
	listed, parsed int
}

type objectsKey struct {
	manifest string
	validate bool
}

// withPassReads returns c for the reading part of one pass.
func (c *client) withPassReads() *client {
	rc := *c
	rc.reads = &passReads{releases: map[string][]*release.Release{}, objects: map[objectsKey]kube.ResourceList{}}
	return &rc
}

// attach puts p in front of the storage and the cluster client of ac.
func (p *passReads) attach(ac *action.Configuration, inner fullKube) {
	ac.Releases.Driver = &passDriver{Driver: ac.Releases.Driver, reads: p}
	ac.KubeClient = &passKube{fullKube: inner, reads: p}
}

// forget is for a write to the storage, and for a changed mapping of kinds, which the objects carry.
func (p *passReads) forget() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.releases)
	clear(p.objects)
}

type passDriver struct {
	driver.Driver
	reads *passReads
}

// Query answers from the one read of all revisions of the release. Every caller gets its own copies: helm
// changes the status of a release it works with.
func (d *passDriver) Query(labels map[string]string) ([]helmrelease.Releaser, error) {
	name, status := labels["name"], labels["status"]
	want := map[string]string{"name": name, "owner": "helm"}
	if status != "" {
		want["status"] = status
	}
	if name == "" || !maps.Equal(labels, want) {
		return d.Driver.Query(labels) // a question this does not know
	}
	d.reads.mu.Lock()
	defer d.reads.mu.Unlock()
	all, known := d.reads.releases[name]
	if !known {
		list, err := d.Driver.Query(map[string]string{"name": name, "owner": "helm"})
		if err != nil {
			return nil, err
		}
		d.reads.listed++
		for _, r := range list {
			v, err := v1Release(r)
			if err != nil {
				return nil, err
			}
			all = append(all, v)
		}
		d.reads.releases[name] = all
	}
	var out []helmrelease.Releaser
	for _, r := range all {
		if status == "" || (r.Info != nil && r.Info.Status.String() == status) {
			out = append(out, copyOf(r))
		}
	}
	if len(out) == 0 {
		return nil, driver.ErrReleaseNotFound
	}
	return out, nil
}

func (d *passDriver) Create(key string, r helmrelease.Releaser) error {
	d.reads.forget()
	return d.Driver.Create(key, r)
}

func (d *passDriver) Update(key string, r helmrelease.Releaser) error {
	d.reads.forget()
	return d.Driver.Update(key, r)
}

func (d *passDriver) Delete(key string) (helmrelease.Releaser, error) {
	d.reads.forget()
	return d.Driver.Delete(key)
}

func copyOf(r *release.Release) *release.Release {
	out := *r
	if r.Info != nil {
		info := *r.Info
		out.Info = &info
	}
	out.Labels = maps.Clone(r.Labels)
	return &out
}

type passKube struct {
	fullKube
	reads *passReads
}

// Build parses a manifest once and hands out copies: helm and the steps of a pass write into the objects.
func (k *passKube) Build(reader io.Reader, validate bool) (kube.ResourceList, error) {
	b, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	k.reads.mu.Lock()
	defer k.reads.mu.Unlock()
	key := objectsKey{manifest: string(b), validate: validate}
	l, known := k.reads.objects[key]
	if !known && !validate { // the validated objects are the same ones
		l, known = k.reads.objects[objectsKey{manifest: key.manifest, validate: true}]
	}
	if !known {
		if l, err = k.fullKube.Build(bytes.NewReader(b), validate); err != nil {
			return nil, err
		}
		k.reads.parsed++
		k.reads.objects[key] = l
	}
	out := make(kube.ResourceList, 0, len(l))
	for _, info := range l {
		out = append(out, copyOfInfo(info))
	}
	return out, nil
}

func copyOfInfo(info *resource.Info) *resource.Info {
	out := *info
	if info.Object != nil {
		out.Object = info.Object.DeepCopyObject()
	}
	return &out
}
