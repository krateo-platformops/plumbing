package engine

import (
	"helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
)

func relWithStatus(s common.Status) *release.Release {
	return &release.Release{Info: &release.Info{Status: s}}
}
