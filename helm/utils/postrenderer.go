package utils

import (
	"bytes"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// isKrateoAPIGroup reports whether an apiVersion belongs to a Krateo API group
// (krateo.io or any *.krateo.io subgroup, e.g. composition.krateo.io). Only Krateo
// controllers reconciling nested Krateo CRs read krateo.io/traceparent to continue the
// distributed trace, so the annotation is meaningful ONLY on Krateo resources.
//
// Stamping the per-reconcile traceparent on leaf Kubernetes resources (Service,
// Deployment, ConfigMap, ...) is not just inert, it is HARMFUL: the cdc re-applies every
// composition each reconcile, so the changing annotation patches every child object every
// cycle. For a type=LoadBalancer Service that update makes the cloud service-controller
// re-run EnsureLoadBalancer every reconcile — observed on GKE as a constant LB IP
// reserve/release thrash (EnsuringLoadBalancer firing ~1/min for days on every LB Service).
// Restricting the stamp to Krateo groups preserves cross-composition trace propagation while
// stopping the leaf-resource churn.
func isKrateoAPIGroup(apiVersion string) bool {
	group := apiVersion
	if i := strings.IndexByte(apiVersion, '/'); i >= 0 {
		group = apiVersion[:i]
	}
	return group == "krateo.io" || strings.HasSuffix(group, ".krateo.io")
}

type LabelsPostRender struct {
	UID                  types.UID
	CompositionGVR       schema.GroupVersionResource
	CompositionName      string
	CompositionNamespace string
	CompositionGVK       schema.GroupVersionKind
	KrateoNamespace      string
	// Traceparent/Tracestate, when set, are stamped as krateo.io/traceparent (+ tracestate)
	// annotations on every rendered child manifest, so the controller that reconciles the
	// child continues the distributed trace across the compose-of-compositions tree.
	Traceparent string
	Tracestate  string
}

func LabelPostRenderFromSpec(mg *unstructured.Unstructured, pluralizer pluralizer, krateoNamespace string) (*LabelsPostRender, error) {
	gvk := mg.GroupVersionKind()
	gvr, err := pluralizer.GVKtoGVR(gvk)
	if err != nil {
		return nil, fmt.Errorf("failed to get GVR from GVK: %w", err)
	}

	return &LabelsPostRender{
		UID:                  mg.GetUID(),
		CompositionGVR:       gvr,
		CompositionName:      mg.GetName(),
		CompositionNamespace: mg.GetNamespace(),
		CompositionGVK:       gvk,
		KrateoNamespace:      krateoNamespace,
	}, nil
}

// WithTraceparent sets the W3C traceparent (+ optional tracestate) to stamp as the
// krateo.io/traceparent annotation on every rendered child manifest. Returns r for chaining.
// Additive: callers that don't set it keep the existing label-only behavior.
func (r *LabelsPostRender) WithTraceparent(traceparent, tracestate string) *LabelsPostRender {
	r.Traceparent = traceparent
	r.Tracestate = tracestate
	return r
}

// Run adds the krateo composition labels (and, on Krateo resources, the traceparent
// annotations) to every document of the rendered manifest buffer.
//
// It edits the metadata of each document IN PLACE in the original bytes (see splice.go) and
// never re-serialises a document: every byte outside the label and annotation lines Run
// writes is the byte the chart rendered. An earlier version round-tripped every document
// through kyaml (kio.FromBytes / kio.StringAll), which is not idempotent for folded and
// block scalars and inserted blank lines into them, so the cdc applied objects whose jq
// filters, CEL rules and embedded templates differed from what the chart author wrote.
//
// Documents that hold no content (empty, or comments only) and the "---" separators are
// copied through unchanged. On any document it cannot edit exactly, Run returns the input
// buffer and an error rather than a manifest it is not certain of.
func (r *LabelsPostRender) Run(renderedManifests *bytes.Buffer) (modifiedManifests *bytes.Buffer, err error) {
	src := renderedManifests.Bytes()
	var out bytes.Buffer
	out.Grow(len(src) + len(src)/8)

	chunkStart, doc := 0, 0
	flush := func(end int) error {
		chunk := src[chunkStart:end]
		doc++
		res, err := r.postRenderDocument(chunk)
		if err != nil {
			return fmt.Errorf("document %d: %w", doc, err)
		}
		out.Write(res)
		return nil
	}

	for pos := 0; pos < len(src); {
		lineEnd := bytes.IndexByte(src[pos:], '\n')
		if lineEnd < 0 {
			lineEnd = len(src) - pos
		} else {
			lineEnd++
		}
		line := src[pos : pos+lineEnd]
		sep, err := isDocumentSeparator(line)
		if err != nil {
			return renderedManifests, fmt.Errorf("failed to parse rendered manifests: %w", err)
		}
		if sep {
			if err := flush(pos); err != nil {
				return renderedManifests, fmt.Errorf("failed to parse rendered manifests: %w", err)
			}
			out.Write(line)
			chunkStart = pos + lineEnd
		}
		pos += lineEnd
	}
	if err := flush(len(src)); err != nil {
		return renderedManifests, fmt.Errorf("failed to parse rendered manifests: %w", err)
	}

	return &out, nil
}

// postRenderDocument returns the document with the krateo metadata added, or the document
// unchanged when it holds no content.
func (r *LabelsPostRender) postRenderDocument(chunk []byte) ([]byte, error) {
	labels := r.labelPairs()
	return spliceMetadata(chunk, labels, r.annotationPairs)
}

// labelPairs lists the labels Run sets, in the order they are written.
func (r *LabelsPostRender) labelPairs() []keyValue {
	return []keyValue{
		{"krateo.io/composition-id", string(r.UID)},
		{"krateo.io/composition-group", r.CompositionGVR.Group},
		{"krateo.io/composition-installed-version", r.CompositionGVR.Version},
		{"krateo.io/composition-resource", r.CompositionGVR.Resource},
		{"krateo.io/composition-name", r.CompositionName},
		{"krateo.io/composition-namespace", r.CompositionNamespace},
		{"krateo.io/composition-kind", r.CompositionGVK.Kind},
		{"krateo.io/krateo-namespace", r.KrateoNamespace},
	}
}

// annotationPairs lists the annotations Run sets on a document of the given apiVersion: the
// trace context, and only on Krateo resources (nested Composition CRs) whose controllers
// actually continue the trace; never on leaf k8s resources, where a per-reconcile annotation
// change churns the object (and re-ensures LoadBalancer Services on every reconcile). See
// isKrateoAPIGroup.
func (r *LabelsPostRender) annotationPairs(apiVersion string) []keyValue {
	if r.Traceparent == "" || !isKrateoAPIGroup(apiVersion) {
		return nil
	}
	pairs := []keyValue{{"krateo.io/traceparent", r.Traceparent}}
	if r.Tracestate != "" {
		pairs = append(pairs, keyValue{"krateo.io/tracestate", r.Tracestate})
	}
	return pairs
}
