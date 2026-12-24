//go:build integration
// +build integration

package engine

// plumbing#106 on a real apiserver: helm's update result can't tell a failed write from a done one
// (it appends to Updated "regardless"), so the verdicts read the refreshed object instead. This pins
// that helm behaviour at plumbing's helm version: a helm bump must keep it green (see go.mod).

const partialApplyChartDir = "../../helm/v3/testdata/charts/partial-apply"
