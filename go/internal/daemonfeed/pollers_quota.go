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
	Host     string
	Image    string
	Platform string
	Error    string
}

// A step of the host's refresh other than a pull failed, such as preparing
// the host for its downloads. Reported once for the host, not once for each
// image.
type ImageRefreshReportHostFailed struct {
	Host string
	// What the host could not do, such as "prepare the image refresh".
	Step  string
	Error string
}

func (ImageRefreshReportStarted) isImageRefreshReport() {}

func (ImageRefreshReportPulled) isImageRefreshReport() {}

func (ImageRefreshReportFailed) isImageRefreshReport() {}

func (ImageRefreshReportHostFailed) isImageRefreshReport() {}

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
	if err := RunRefreshCommand(&refresh.Pull, refresh.Image, executor); err != nil {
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
		if err := RunRefreshCommand(&refresh.Prune, refresh.Image, executor); err != nil {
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

// A refresh command that did not run, or that the engine refused.
//
// What failed (the operation, and for a pull its image) stays apart from why
// it failed (the cause), so the refresher can tell that one broken engine is
// failing every image the same way without rewriting the message.
type RefreshCommandError struct {
	// The command's purpose, as the user reads it.
	Operation string
	// The image the command was about; empty for a command about the host.
	Image string
	// The engine's exit status; nil when the command did not run at all.
	Status *int
	// What the engine wrote to stderr, trimmed, or the innermost reason the
	// command did not run.
	Cause string
	// Why the command did not run, when it did not.
	Err error
}

// A command that did not run reads as the operation followed by its
// reason, so the error chain formats each layer of that reason itself.
func (e *RefreshCommandError) Error() string {
	if e.Err != nil {
		return e.Operation + " could not run: " + e.Err.Error()
	}
	return fmt.Sprintf("%s failed with status %d: %s", e.Operation, *e.Status, e.Cause)
}

func (e *RefreshCommandError) Unwrap() error { return e.Err }

// The failure of a refresh command that did not run because of `err`. Its
// cause is the innermost reason, so a command the daemon cannot execute
// shares its cause with every other command that fails the same way.
func RefreshCommandNotRun(operation string, image string, err error) *RefreshCommandError {
	chain := core.ErrorChain(err)
	return &RefreshCommandError{Operation: operation, Image: image, Cause: chain[len(chain)-1], Err: err}
}

// Run one refresh command. `image` is the image it is about, or empty for a
// command about the host itself.
func RunRefreshCommand(command *core.CommandSpec, image string, executor core.CommandExecutor) error {
	output, err := executor.Execute(command)
	if err != nil {
		return RefreshCommandNotRun(command.Purpose, image, err)
	}
	if output.Status != 0 {
		status := output.Status
		return &RefreshCommandError{
			Operation: command.Purpose,
			Image:     image,
			Status:    &status,
			Cause:     strings.TrimSpace(core.LossyUTF8(output.Stderr)),
		}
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
