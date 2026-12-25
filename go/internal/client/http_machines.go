// Port of mj-client/src/http/machines.rs.

package client

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// ArchiveSizes is each checkpoint archive's size by target, or why it could
// not be read.
type ArchiveSizes = map[string]DaemonResult[*uint64]

type ProfileLoginStatuses = map[string]core.LoginStatus

// BuildCacheAvailability is the build cache preview and whether mbx can be
// installed.
type BuildCacheAvailability = wiretypes.DaemonPair[*core.BuildCachePreview, bool]

// MountValidation is the resolved mount source and the reason a mount is
// forced read-only, if it is.
type MountValidation = wiretypes.DaemonPair[string, *string]

// SessionMountValidation is the first mount source that failed and why, or
// nil when every mount is valid.
type SessionMountValidation = *wiretypes.DaemonPair[string, string]

type PreviewBuildCacheRequest struct {
	Machine core.Machine `json:"machine"`
}

func (v PreviewBuildCacheRequest) MarshalJSON() ([]byte, error) {
	type plain PreviewBuildCacheRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *PreviewBuildCacheRequest) UnmarshalJSON(data []byte) error {
	type plain PreviewBuildCacheRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type InstallMbxRequest struct {
	Machine core.Machine `json:"machine"`
}

func (v InstallMbxRequest) MarshalJSON() ([]byte, error) {
	type plain InstallMbxRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *InstallMbxRequest) UnmarshalJSON(data []byte) error {
	type plain InstallMbxRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ValidateProjectDirectoryRequest struct {
	TargetID  string `json:"target_id"`
	Directory string `json:"directory"`
}

func (v ValidateProjectDirectoryRequest) MarshalJSON() ([]byte, error) {
	type plain ValidateProjectDirectoryRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ValidateProjectDirectoryRequest) UnmarshalJSON(data []byte) error {
	type plain ValidateProjectDirectoryRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type CheckpointArchiveSizesRequest struct {
	Paths map[string]string `json:"paths"`
}

func (v CheckpointArchiveSizesRequest) MarshalJSON() ([]byte, error) {
	type plain CheckpointArchiveSizesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *CheckpointArchiveSizesRequest) UnmarshalJSON(data []byte) error {
	type plain CheckpointArchiveSizesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type TargetTestResult struct {
	Warnings []string `json:"warnings,omitempty"`
}

type TestTargetRequest struct {
	TargetID string `json:"target_id"`
}

func (v TestTargetRequest) MarshalJSON() ([]byte, error) {
	type plain TestTargetRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *TestTargetRequest) UnmarshalJSON(data []byte) error {
	type plain TestTargetRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type DiscoverSetupRequest struct {
	Scope    DetectScope                                          `json:"scope"`
	Machines []wiretypes.DaemonPair[core.MachineID, core.Machine] `json:"machines"`
}

func (v DiscoverSetupRequest) MarshalJSON() ([]byte, error) {
	type plain DiscoverSetupRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DiscoverSetupRequest) UnmarshalJSON(data []byte) error {
	type plain DiscoverSetupRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type CheckProjectDirectoriesRequest struct {
	Paths []string `json:"paths"`
}

func (v CheckProjectDirectoriesRequest) MarshalJSON() ([]byte, error) {
	type plain CheckProjectDirectoriesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *CheckProjectDirectoriesRequest) UnmarshalJSON(data []byte) error {
	type plain CheckProjectDirectoriesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ResolveContainerPathRequest struct {
	TargetID string `json:"target_id"`
	Source   string `json:"source"`
}

func (v ResolveContainerPathRequest) MarshalJSON() ([]byte, error) {
	type plain ResolveContainerPathRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ResolveContainerPathRequest) UnmarshalJSON(data []byte) error {
	type plain ResolveContainerPathRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ResolveSetupPathRequest struct {
	Machine core.Machine `json:"machine"`
	Source  string       `json:"source"`
}

func (v ResolveSetupPathRequest) MarshalJSON() ([]byte, error) {
	type plain ResolveSetupPathRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ResolveSetupPathRequest) UnmarshalJSON(data []byte) error {
	type plain ResolveSetupPathRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ValidateMountSourceRequest struct {
	TargetID string `json:"target_id"`
	Source   string `json:"source"`
}

func (v ValidateMountSourceRequest) MarshalJSON() ([]byte, error) {
	type plain ValidateMountSourceRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ValidateMountSourceRequest) UnmarshalJSON(data []byte) error {
	type plain ValidateMountSourceRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ValidateSessionMountsRequest struct {
	TargetID string                 `json:"target_id"`
	Mounts   []core.AdditionalMount `json:"mounts"`
}

func (v ValidateSessionMountsRequest) MarshalJSON() ([]byte, error) {
	type plain ValidateSessionMountsRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ValidateSessionMountsRequest) UnmarshalJSON(data []byte) error {
	type plain ValidateSessionMountsRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func (c *HttpDaemonClient) PreviewBuildCache(ctx context.Context, machine core.Machine) (BuildCacheAvailability, error) {
	body, err := HttpPostJSON[daemonBody[BuildCacheAvailability]](ctx, c, "/api/v1/machines/build-cache/preview",
		PreviewBuildCacheRequest{Machine: machine})
	return body.value, err
}

// InstallMbx sends once: an explicit handoff refusal is the caller's to
// report, not a reason to install again.
func (c *HttpDaemonClient) InstallMbx(ctx context.Context, machine core.Machine) (string, error) {
	spec, err := jsonBody(http.MethodPost, "/api/v1/machines/build-cache/install", InstallMbxRequest{Machine: machine})
	if err != nil {
		return "", err
	}
	return httpJSON[string](ctx, c, spec, false)
}

func (c *HttpDaemonClient) ValidateProjectDirectory(ctx context.Context, targetID, directory string) (PreflightNew, error) {
	body, err := HttpPostJSON[daemonBody[PreflightNew]](ctx, c, "/api/v1/projects/directory/validate",
		ValidateProjectDirectoryRequest{TargetID: targetID, Directory: directory})
	return body.value, err
}

func (c *HttpDaemonClient) CheckpointArchiveSizes(ctx context.Context, paths map[string]string) (ArchiveSizes, error) {
	body, err := HttpPostJSON[daemonBody[ArchiveSizes]](ctx, c, "/api/v1/archives/sizes", CheckpointArchiveSizesRequest{Paths: paths})
	return body.value, err
}

func (c *HttpDaemonClient) TestTarget(ctx context.Context, targetID string) (TargetTestResult, error) {
	// Older daemons reply with null, which decodes to the zero result.
	return HttpPostJSON[TargetTestResult](ctx, c, "/api/v1/machines/targets/test", TestTargetRequest{TargetID: targetID})
}

func (c *HttpDaemonClient) ProfileLoginStatuses(ctx context.Context) (ProfileLoginStatuses, error) {
	body, err := HttpPostEmpty[daemonBody[ProfileLoginStatuses]](ctx, c, "/api/v1/profiles/login-statuses")
	return body.value, err
}

func (c *HttpDaemonClient) DiscoverSetup(
	ctx context.Context,
	scope DetectScope,
	machines []wiretypes.DaemonPair[core.MachineID, core.Machine],
) (SetupDetection, error) {
	body, err := HttpPostJSON[daemonBody[SetupDetection]](ctx, c, "/api/v1/setup/discover",
		DiscoverSetupRequest{Scope: scope, Machines: machines})
	return body.value, err
}

func (c *HttpDaemonClient) CheckProjectDirectories(ctx context.Context, paths []string) ([]wiretypes.DaemonPair[string, bool], error) {
	body, err := HttpPostJSON[daemonBody[[]wiretypes.DaemonPair[string, bool]]](ctx, c, "/api/v1/projects/directories/check",
		CheckProjectDirectoriesRequest{Paths: paths})
	return body.value, err
}

func (c *HttpDaemonClient) ResolveContainerPath(ctx context.Context, targetID, source string) (string, error) {
	return HttpPostJSON[string](ctx, c, "/api/v1/machines/container-path/resolve",
		ResolveContainerPathRequest{TargetID: targetID, Source: source})
}

func (c *HttpDaemonClient) ResolveSetupPath(ctx context.Context, machine core.Machine, source string) (string, error) {
	return HttpPostJSON[string](ctx, c, "/api/v1/setup/path/resolve",
		ResolveSetupPathRequest{Machine: machine, Source: source})
}

func (c *HttpDaemonClient) ValidateMountSource(ctx context.Context, targetID, source string) (MountValidation, error) {
	body, err := HttpPostJSON[daemonBody[MountValidation]](ctx, c, "/api/v1/mounts/source/validate",
		ValidateMountSourceRequest{TargetID: targetID, Source: source})
	return body.value, err
}

func (c *HttpDaemonClient) ValidateSessionMounts(
	ctx context.Context,
	targetID string,
	mounts []core.AdditionalMount,
) (SessionMountValidation, error) {
	body, err := HttpPostJSON[daemonBody[SessionMountValidation]](ctx, c, "/api/v1/mounts/session/validate",
		ValidateSessionMountsRequest{TargetID: targetID, Mounts: mounts})
	return body.value, err
}
