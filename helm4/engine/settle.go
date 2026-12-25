package engine

import (
	"context"
	"errors"
	"fmt"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/release/common"
	"helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// SettleInterruptedInstall: see helm.Client.
func (c *client) SettleInterruptedInstall(ctx context.Context, releaseName string, revision int) error {
	store, err := c.conditionalReleases()
	if err != nil {
		return fmt.Errorf("settling an interrupted install: %w", err)
	}
	history, err := releaseHistory(store, releaseName)
	if err != nil && !errors.Is(err, driver.ErrReleaseNotFound) {
		return fmt.Errorf("settling an interrupted install: reading the release history: %w", err)
	}
	if len(history) == 0 {
		return fmt.Errorf("%w: %s has no revisions", helmconfig.ErrNotInterruptedInstall, releaseName)
	}
	for _, rel := range history {
		if rel.Info.Status == common.StatusDeployed {
			return fmt.Errorf("%w: %s revision %d is deployed", helmconfig.ErrNotInterruptedInstall, releaseName, rel.Version)
		}
	}
	if last := history[len(history)-1]; last.Version != revision {
		return fmt.Errorf("%w: the latest revision of %s is %d, not %d", helmconfig.ErrNotInterruptedInstall, releaseName, last.Version, revision)
	}
	// Read again by itself: this read's resourceVersion is the one the write is conditional on, so the
	// status decided on is the status replaced.
	stored, err := store.Get(releaseName, revision)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return fmt.Errorf("%w: %s revision %d is gone", helmconfig.ErrNotInterruptedInstall, releaseName, revision)
	}
	if err != nil {
		return fmt.Errorf("settling an interrupted install: %w", err)
	}
	rel, err := v1Release(stored)
	if err != nil {
		return fmt.Errorf("settling an interrupted install: %w", err)
	}
	if rel.Info.Status != common.StatusPendingInstall {
		return fmt.Errorf("%w: %s revision %d is %s", helmconfig.ErrNotInterruptedInstall, releaseName, revision, rel.Info.Status)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	rel.SetStatus(common.StatusFailed, "Install interrupted: the process running it ended before it finished")
	if err := store.Update(rel); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: %s revision %d was written meanwhile: %w", helmconfig.ErrNotInterruptedInstall, releaseName, revision, err)
		}
		return fmt.Errorf("settling an interrupted install: %w", err)
	}
	return nil
}
