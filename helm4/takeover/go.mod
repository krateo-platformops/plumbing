module github.com/krateo-platformops/plumbing/helm4/takeover

go 1.26.0

toolchain go1.26.12

require (
	github.com/krateo-platformops/plumbing v1.149.2
	github.com/krateo-platformops/plumbing/helm4 v0.4.7
)

// Never published: it tests the checkout it is in.
replace (
	github.com/krateo-platformops/plumbing => ../..
	github.com/krateo-platformops/plumbing/helm4 => ..
)
