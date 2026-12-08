// Port of mj-daemon/src/pollers/quota.rs.

package daemonfeed

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// What the daemon wants to tell the user about a background image download.
//
// The refresher logs every detail; these are the few moments worth a notice
// in the dashboard, because the person's first session waits on them.
//
//sumtype:decl
type ImageRefreshReport interface{ isImageRefreshReport() }

// A download has just begun.
type ImageRefreshReportStarted struct {
	Host  string
	Image string
}

// A download finished and left the host with the image.
type ImageRefreshReportPulled struct {
	Host  string
	Image string
}

// A download failed. Reported once per distinct error, not once an hour.
type ImageRefreshReportFailed struct {
	Host  string
	Image string
	Error string
}

func (ImageRefreshReportStarted) isImageRefreshReport() {}

func (ImageRefreshReportPulled) isImageRefreshReport() {}

func (ImageRefreshReportFailed) isImageRefreshReport() {}

// What one host's refresh of one image did.
//
//sumtype:decl
type ImageRefreshOutcome interface{ isImageRefreshOutcome() }

// The host already had the image and this target only wants it present,
// so nothing was downloaded.
type ImageRefreshOutcomePresent struct{}

// A pull ran and the host's copy did not change.
type ImageRefreshOutcomeUnchanged struct{}

// A pull ran and left the host with a different image.
type ImageRefreshOutcomePulled struct {
	ID string
}

func (ImageRefreshOutcomePresent) isImageRefreshOutcome() {}

func (ImageRefreshOutcomeUnchanged) isImageRefreshOutcome() {}

func (ImageRefreshOutcomePulled) isImageRefreshOutcome() {}

func RefreshPreparedHostImage(refresh *core.ImageRefresh, executor core.CommandExecutor, report func(ImageRefreshReport)) (ImageRefreshOutcome, error) {
	lock := targets.ImagePullMutex(&refresh.Host, refresh.Image)
	guard, err := targets.HoldImagePull(lock, executor.CancellationRequested, func() {})
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	host := refresh.Host.Label()
	cached, hasCached := imageID(&refresh.ImageID, executor)
	if refresh.When == core.RefreshWhenWhenAbsent && hasCached {
		slog.Debug("the host already has this container image", "host", host, "image", refresh.Image)
		return ImageRefreshOutcomePresent{}, nil
	}
	// Only a host with no copy is about to download for real. An hourly
	// refresh of a moving tag usually finds nothing newer, and announcing it
	// every hour would be noise.
	if !hasCached {
		report(ImageRefreshReportStarted{Host: host, Image: refresh.Image})
	}
	if err := RunRefreshCommand(&refresh.Pull, executor); err != nil {
		return nil, err
	}
	pulled, hasPulled := imageID(&refresh.ImageID, executor)
	var outcome ImageRefreshOutcome
	if hasPulled && (!hasCached || pulled != cached) {
		slog.Info("pulled a newer container image", "host", host, "image", refresh.Image, "id", pulled)
		report(ImageRefreshReportPulled{Host: host, Image: refresh.Image})
		outcome = ImageRefreshOutcomePulled{ID: pulled}
	} else {
		slog.Debug("container image is already current", "host", host, "image", refresh.Image)
		outcome = ImageRefreshOutcomeUnchanged{}
	}
	if hasCached && refresh.Host.Kind != core.ImageHostSshNitro {
		if err := RunRefreshCommand(&refresh.Prune, executor); err != nil {
			return nil, err
		}
	}
	return outcome, nil
}

// The host's id for an image, or `None` when it has no copy of it yet. A
// missing image is the ordinary first-pull case, not a fault.
func imageID(command *core.CommandSpec, executor core.CommandExecutor) (string, bool) {
	output, err := executor.Execute(command)
	if err != nil || output.Status != 0 {
		return "", false
	}
	id := strings.TrimSpace(core.LossyUTF8(output.Stdout))
	return id, id != ""
}

func RunRefreshCommand(command *core.CommandSpec, executor core.CommandExecutor) error {
	output, err := executor.Execute(command)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return nil
}

// Whether a refresh the person asked for is over. `pending_cycles` is the
// daemon's finished-cycle count at the moment of the request, and
// `finished_cycles` is its count now. A cycle that began before the request
// can end first and complete the notice early; the report itself is what the
// row shows, so that is harmless.
//
// pendingCycles is Rust's `&mut Option<u64>`: nil is None, and a completed
// refresh sets it to None.
func CompleteManualQuotaRefresh(pendingCycles **uint64, finishedCycles uint64) bool {
	if *pendingCycles == nil || finishedCycles <= **pendingCycles {
		return false
	}
	*pendingCycles = nil
	return true
}
