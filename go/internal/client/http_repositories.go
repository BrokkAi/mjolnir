// Port of mj-client/src/http/repositories.rs.

package client

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type NewSessionRemoteRepairsRequest struct {
	ProjectDirectory *string `json:"project_directory,omitempty" serde:"default"`
	BundleID         string  `json:"bundle_id"`
	TargetID         string  `json:"target_id"`
}

func (v NewSessionRemoteRepairsRequest) MarshalJSON() ([]byte, error) {
	type plain NewSessionRemoteRepairsRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *NewSessionRemoteRepairsRequest) UnmarshalJSON(data []byte) error {
	type plain NewSessionRemoteRepairsRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type RepairRepositoryRemotesRequest struct {
	ProjectDirectory *string                  `json:"project_directory,omitempty" serde:"default"`
	BundleID         string                   `json:"bundle_id"`
	Repairs          []core.LocalRemoteRepair `json:"repairs"`
}

func (v RepairRepositoryRemotesRequest) MarshalJSON() ([]byte, error) {
	type plain RepairRepositoryRemotesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RepairRepositoryRemotesRequest) UnmarshalJSON(data []byte) error {
	type plain RepairRepositoryRemotesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type SessionProjectSourceRequest struct {
	SessionID string `json:"session_id"`
}

func (v SessionProjectSourceRequest) MarshalJSON() ([]byte, error) {
	type plain SessionProjectSourceRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SessionProjectSourceRequest) UnmarshalJSON(data []byte) error {
	type plain SessionProjectSourceRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ScanRecoveryRequest struct {
	AllInstances bool `json:"all_instances"`
}

func (v ScanRecoveryRequest) MarshalJSON() ([]byte, error) {
	type plain ScanRecoveryRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ScanRecoveryRequest) UnmarshalJSON(data []byte) error {
	type plain ScanRecoveryRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type DestroyRecoveryRequest struct {
	SessionID string `json:"session_id"`
	TargetID  string `json:"target_id"`
	// Resource is RecoveryAdoptionRequest.Resource.
	Resource     *string `json:"resource,omitempty"`
	Confirmation string  `json:"confirmation"`
	AllInstances bool    `json:"all_instances"`
}

func (v DestroyRecoveryRequest) MarshalJSON() ([]byte, error) {
	type plain DestroyRecoveryRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DestroyRecoveryRequest) UnmarshalJSON(data []byte) error {
	type plain DestroyRecoveryRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ResumeRepositoryPreflightRequest struct {
	ProfileID *string `json:"profile_id,omitempty"`
	SessionID string  `json:"session_id"`
	TargetID  string  `json:"target_id"`
}

func (v ResumeRepositoryPreflightRequest) MarshalJSON() ([]byte, error) {
	type plain ResumeRepositoryPreflightRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ResumeRepositoryPreflightRequest) UnmarshalJSON(data []byte) error {
	type plain ResumeRepositoryPreflightRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ReplaceResumeRepositoryOriginRequest struct {
	SessionID    string `json:"session_id"`
	RepositoryID string `json:"repository_id"`
	Replacement  string `json:"replacement"`
}

func (v ReplaceResumeRepositoryOriginRequest) MarshalJSON() ([]byte, error) {
	type plain ReplaceResumeRepositoryOriginRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ReplaceResumeRepositoryOriginRequest) UnmarshalJSON(data []byte) error {
	type plain ReplaceResumeRepositoryOriginRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ArchiveSpacePreviewRequest struct {
	OlderThanDays *uint32 `json:"older_than_days"`
}

func (v ArchiveSpacePreviewRequest) MarshalJSON() ([]byte, error) {
	type plain ArchiveSpacePreviewRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ArchiveSpacePreviewRequest) UnmarshalJSON(data []byte) error {
	type plain ArchiveSpacePreviewRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func (c *HttpDaemonClient) NewSessionRemoteRepairs(ctx context.Context, bundleID, targetID string, directory *string) ([]core.LocalRemoteRepair, error) {
	body, err := HttpPostJSON[daemonBody[[]core.LocalRemoteRepair]](ctx, c, "/api/v1/projects/remotes/preflight",
		NewSessionRemoteRepairsRequest{BundleID: bundleID, TargetID: targetID, ProjectDirectory: directory})
	return body.value, err
}

func (c *HttpDaemonClient) RepairRepositoryRemotes(ctx context.Context, bundleID string, repairs []core.LocalRemoteRepair, directory *string) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/projects/remotes/repair",
		RepairRepositoryRemotesRequest{BundleID: bundleID, Repairs: repairs, ProjectDirectory: directory})
	return err
}

func (c *HttpDaemonClient) SessionProjectSource(ctx context.Context, sessionID string) (core.ProjectSourceIdentity, error) {
	body, err := HttpPostJSON[daemonBody[core.ProjectSourceIdentity]](ctx, c, "/api/v1/projects/session-source",
		SessionProjectSourceRequest{SessionID: sessionID})
	return body.value, err
}

func (c *HttpDaemonClient) ScanRecovery(ctx context.Context, allInstances bool) (core.RecoveryScan, error) {
	body, err := HttpPostJSON[daemonBody[core.RecoveryScan]](ctx, c, "/api/v1/recovery/scan", ScanRecoveryRequest{AllInstances: allInstances})
	return body.value, err
}

func (c *HttpDaemonClient) DestroyRecovery(ctx context.Context, sessionID, targetID string, resource *string, confirmation string, allInstances bool) (core.RecoveryDestroyOutcome, error) {
	body, err := HttpPostJSON[daemonBody[core.RecoveryDestroyOutcome]](ctx, c, "/api/v1/recovery/destroy", DestroyRecoveryRequest{
		SessionID: sessionID, TargetID: targetID, Resource: resource, Confirmation: confirmation, AllInstances: allInstances,
	})
	return body.value, err
}

func (c *HttpDaemonClient) ResumeRepositoryPreflight(ctx context.Context, request ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error) {
	body, err := HttpPostJSON[daemonBody[core.ResumeRepositorySourcePreflight]](ctx, c, "/api/v1/projects/resume/preflight",
		request)
	return body.value, err
}

func (c *HttpDaemonClient) ReplaceResumeRepositoryOrigin(
	ctx context.Context,
	sessionID, repositoryID, replacement string,
) (core.ResumeRepositorySourcePreflight, error) {
	body, err := HttpPostJSON[daemonBody[core.ResumeRepositorySourcePreflight]](ctx, c, "/api/v1/projects/resume/replace-origin",
		ReplaceResumeRepositoryOriginRequest{SessionID: sessionID, RepositoryID: repositoryID, Replacement: replacement})
	return body.value, err
}

func (c *HttpDaemonClient) ArchiveSpacePreview(ctx context.Context, olderThanDays *uint32) (core.ArchiveSpacePreview, error) {
	body, err := HttpPostJSON[daemonBody[core.ArchiveSpacePreview]](ctx, c, "/api/v1/archives/space-preview",
		ArchiveSpacePreviewRequest{OlderThanDays: olderThanDays})
	return body.value, err
}
