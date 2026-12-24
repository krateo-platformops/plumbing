package engine

import (
	"context"
	"reflect"
	"time"

	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	"k8s.io/client-go/tools/cache"
)

type crdInformer struct {
	resyncTime  time.Duration
	apiExtCli   apiextclient.Interface
	invalidator interface{ Reset() }
	logger      func(format string, v ...interface{})
}

func NewCRDInformer(resyncTime time.Duration, apiExtCli apiextclient.Interface, invalidator interface{ Reset() }, logger func(format string, v ...interface{})) *crdInformer {
	return &crdInformer{
		resyncTime:  resyncTime,
		apiExtCli:   apiExtCli,
		invalidator: invalidator,
		logger:      logger,
	}
}

// invalidatorSet resets each member in order. WithCRDInformer builds one from the client's RESTMapper
// (first) and the caller's own caches, and hands it to NewCRDInformer as its single invalidator.
type invalidatorSet []interface{ Reset() }

func (s invalidatorSet) Reset() {
	for _, inv := range s {
		inv.Reset()
	}
}

// isNilInvalidator reports whether inv is a nil interface or an interface holding a nil pointer, map,
// slice, func, chan or interface. The latter passes `inv == nil` and would panic in Reset on the
// informer's goroutine at the first CRD event.
func isNilInvalidator(inv interface{ Reset() }) bool {
	v := reflect.ValueOf(inv)
	if !v.IsValid() {
		return true
	}
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	}
	return false
}

func (c *crdInformer) reset() bool {
	if c.invalidator == nil {
		return false
	}
	c.invalidator.Reset()
	return true
}

// servedStateChanged reports whether anything discovery's view of a CRD depends on differs, beyond
// the spec. Discovery serves a group-version only once the CRD is Established with its names
// accepted, and a CRD is usually Added before that, so a Reset on Add can precede the group being
// served; a cache that refills in between stays stale until the next event. Condition
// lastTransitionTime/message/reason and other status writes are deliberately not compared.
func servedStateChanged(oldCRD, newCRD *apixv1.CustomResourceDefinition) bool {
	for _, t := range []apixv1.CustomResourceDefinitionConditionType{apixv1.Established, apixv1.NamesAccepted} {
		if crdConditionStatus(oldCRD, t) != crdConditionStatus(newCRD, t) {
			return true
		}
	}
	return !reflect.DeepEqual(oldCRD.Status.AcceptedNames, newCRD.Status.AcceptedNames) ||
		!reflect.DeepEqual(oldCRD.Status.StoredVersions, newCRD.Status.StoredVersions)
}

func crdConditionStatus(crd *apixv1.CustomResourceDefinition, t apixv1.CustomResourceDefinitionConditionType) apixv1.ConditionStatus {
	for _, cond := range crd.Status.Conditions {
		if cond.Type == t {
			return cond.Status
		}
	}
	return ""
}

// handler is the informer's event handler, separate from Start so tests can drive it directly.
func (c *crdInformer) handler() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if c.reset() && c.logger != nil {
				if crd, ok := obj.(*apixv1.CustomResourceDefinition); ok {
					c.logger("discovery cache invalidated: CRD added (name: %s)", crd.Name)
				}
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldCRD, ok1 := oldObj.(*apixv1.CustomResourceDefinition)
			newCRD, ok2 := newObj.(*apixv1.CustomResourceDefinition)
			if !ok1 || !ok2 {
				return
			}

			specChanged := !reflect.DeepEqual(oldCRD.Spec, newCRD.Spec)
			if !specChanged && !servedStateChanged(oldCRD, newCRD) {
				// nothing meaningful changed
				return
			}

			if c.reset() && c.logger != nil {
				if specChanged {
					c.logger("discovery cache invalidated: CRD spec changed (name: %s)", newCRD.Name)
				} else {
					c.logger("discovery cache invalidated: CRD served state changed (name: %s)", newCRD.Name)
				}
			}
		},
		DeleteFunc: func(obj interface{}) {
			if c.reset() && c.logger != nil {
				switch o := obj.(type) {
				case *apixv1.CustomResourceDefinition:
					c.logger("discovery cache invalidated: CRD deleted (name: %s)", o.Name)
				case cache.DeletedFinalStateUnknown:
					// the delete was missed and the informer learned of it on a relist
					c.logger("discovery cache invalidated: CRD deleted (tombstone key: %s)", o.Key)
				}
			}
		},
	}
}

func (c *crdInformer) Start(ctx context.Context) error {
	if c.apiExtCli == nil {
		return nil
	}

	factory := apiextinformers.NewSharedInformerFactory(c.apiExtCli, c.resyncTime)
	crdInformer := factory.Apiextensions().V1().CustomResourceDefinitions().Informer()

	crdInformer.AddEventHandler(c.handler())

	// start informers
	factory.Start(ctx.Done())

	// wait for sync in background
	go func() {
		if ok := cache.WaitForCacheSync(ctx.Done(), crdInformer.HasSynced); !ok {
			if c.logger != nil {
				c.logger("CRD informer failed to sync")
			}
			return
		}
		if c.logger != nil {
			c.logger("CRD informer synced")
		}
	}()

	return nil
}
