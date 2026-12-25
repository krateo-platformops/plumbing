package errortext

import (
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The budget of a tree of errors: more nodes than this (counted once for every path that reaches
// them, so a join of an error with itself doubles the count) or a deeper tree is not looked into at
// all. Every function of the package that reads an error does it through collect, so that no input,
// however shaped (an error that returns itself from Unwrap included), keeps it busy.
const (
	maxNodes = 256
	maxDepth = 32
)

// children returns the errors directly below err and whether err holds several of them (a join, a
// multi-%w error, an aggregate that has Errors and no Unwrap). One of ours is a leaf: what it wraps was
// dealt with when it was made. This is the only place that decides how a tree is read.
func children(err error) (kids []error, join bool) {
	switch u := err.(type) {
	case *Error:
		return nil, false
	case interface{ Unwrap() []error }:
		return u.Unwrap(), true
	case interface{ Unwrap() error }:
		if c := u.Unwrap(); c != nil {
			return []error{c}, false
		}
		return nil, false
	case interface{ Errors() []error }:
		return u.Errors(), true
	}
	return nil, false
}

type itemKind int

const (
	itemOurs   itemKind = iota // an *Error of this package
	itemStatus                 // an API status
	itemLeaf                   // anything else: the top of a chain of wraps with nothing recognised below
)

// item is one member of a tree: what the text is built from.
type item struct {
	kind   itemKind
	ours   *Error
	status metav1.Status
	err    error
	// original is set on a member reached by going into the original of one of ours (see collectMode): it
	// is judged as an unknown object, whatever object the one of ours was made for.
	original bool
	// level is in which original it was found (0: outside any): a chain has its top only within one level.
	level int
}

// collect reads the tree of err once, in tree order. A wrapper above a status, one of ours or a join
// is dropped (its words repeat what is below); a chain of wraps with nothing recognised below stays one
// leaf, represented by its top, so that a class (a deadline, a TLS error) is found through the chain.
// over reports a tree past the budget; the items are then incomplete.
func collect(err error) (items []item, over bool) {
	items, over, _ = collectMode(err, false)
	return items, over
}

// collectMode is the one reader of a tree. With into false it is collect: one of ours is a leaf. With
// into true it goes on into the original of one of ours that remembers that its text was made from
// something nobody recognised (Error.unrec), under the same budget of nodes and depth as the outer
// error: the members it finds there are marked original. It also says whether it saw a Secret on the way
// in: a member of ours that remembers one, or an original whose own text speaks of one.
func collectMode(err error, into bool) (items []item, over bool, secret bool) {
	n := 0
	// level is how many originals were entered on the way to e.
	var walk func(e error, depth, level int) []item
	walk = func(e error, depth, level int) []item {
		if e == nil {
			return nil
		}
		n++
		if n > maxNodes || depth > maxDepth {
			over = true
			return nil
		}
		if o, ok := e.(*Error); ok {
			if o == nil {
				return nil
			}
			if into && o.unrec && o.private != nil {
				if o.secret || mentionsSecret(o.private.Error()) {
					secret = true
				}
				return walk(o.private, depth+1, level+1)
			}
			return []item{{kind: itemOurs, ours: o, err: e, original: level > 0, level: level}}
		}
		if st, ok := e.(apierrors.APIStatus); ok {
			return []item{{kind: itemStatus, status: st.Status(), err: e, original: level > 0, level: level}}
		}
		kids, join := children(e)
		if len(kids) == 0 {
			return []item{{kind: itemLeaf, err: e, original: level > 0, level: level}}
		}
		var out []item
		for _, k := range kids {
			out = append(out, walk(k, depth+1, level)...)
		}
		// the chain, from its top: not across the boundary of an original, where the wrapper above
		// one of ours is not the chain of the original
		if !join && len(out) == 1 && out[0].kind == itemLeaf && out[0].level == level {
			out[0].err = e
		}
		return out
	}
	items = walk(err, 0, 0)
	return items, over, secret
}

// tooMany reports a tree over the budget, with the originals of what was not recognised counted in it.
func tooMany(err error) bool {
	_, over, _ := collectMode(err, true)
	return over
}

// intoOriginal is the error below one of ours that remembers that it was made from something nobody
// recognised, or nil. It is the step collectMode takes into an original, for a reader that walks by itself.
func intoOriginal(err error) error {
	if o, ok := err.(*Error); ok && o != nil && o.unrec {
		return o.private
	}
	return nil
}

// unrecognisedOf reports that err holds something nobody recognised, for the text that is made from it:
// render gave the short class, or one of ours in it remembers that.
func unrecognisedOf(err error, cl class) bool {
	if cl == classShort {
		return true
	}
	items, _ := collect(err)
	for _, it := range items {
		if it.kind == itemOurs && it.ours.unrec {
			return true
		}
	}
	return false
}

// secretIn reports a Secret in the object, in the details of any status of the tree, or in one of ours
// that remembers it. With into it reads the originals of what was not recognised too, and an original
// whose own text speaks of a Secret counts.
func secretIn(err error, obj Object, into bool) bool {
	if obj.isSecret() {
		return true
	}
	items, _, seen := collectMode(err, into)
	if seen {
		return true
	}
	for _, it := range items {
		switch it.kind {
		case itemStatus:
			if aboutSecret(it.status) {
				return true
			}
		case itemOurs:
			if it.ours.secret {
				return true
			}
		}
	}
	return false
}
