// Port of mj-client/src/http/projects.rs.

package client

import (
	"context"
	"errors"
	"strconv"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func (c *HttpDaemonClient) PreflightNewSession(ctx context.Context, request *NewSessionPreflightRequest) (PreflightNew, error) {
	return HttpPostJSON[PreflightNew](ctx, c, "/api/v1/preflight/new", request)
}

func (c *HttpDaemonClient) CompletePath(ctx context.Context, host core.CompletionHost, prefix string, kind core.CompletionKind) (core.PathCompletion, error) {
	// serde_json is built with preserve_order here, so Rust's json! object
	// keeps its keys in insertion order; a Go map would sort them.
	body := jsonvalue.Object{{Key: "prefix", Value: prefix}, {Key: "kind", Value: kind}}
	switch host := host.(type) {
	case core.CompletionHostTarget:
		body.Set("target_id", host.ID)
	case core.CompletionHostMachine:
		body.Set("machine", host.Machine)
	case core.CompletionHostLocal:
	}
	return HttpPostJSON[core.PathCompletion](ctx, c, "/api/v1/paths/complete", body)
}

func (c *HttpDaemonClient) DiscoverProjects(ctx context.Context, request core.ProjectDiscoveryRequest) (core.ProjectDiscovery, error) {
	return HttpPostJSON[core.ProjectDiscovery](ctx, c, "/api/v1/projects/discover", request)
}

func (c *HttpDaemonClient) ProjectCatalog(ctx context.Context, refresh, retry bool) (core.ProjectCatalogView, error) {
	if refresh {
		return HttpPostEmptyQuery[core.ProjectCatalogView](ctx, c, "/api/v1/projects",
			[][2]string{{"retry", strconv.FormatBool(retry)}})
	}
	return HttpGetJSON[core.ProjectCatalogView](ctx, c, "/api/v1/projects")
}

// createdProject is the bundle route's reply when it saved a project.
type createdProject struct {
	Notice  *string            `json:"notice,omitempty" serde:"default"`
	Project *core.SavedProject `json:"project"`
}

func (v *createdProject) UnmarshalJSON(data []byte) error {
	type plain createdProject
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func (c *HttpDaemonClient) CreateProject(ctx context.Context, sources []string) (core.SavedProject, *string, error) {
	if sources == nil {
		sources = []string{}
	}
	created, err := HttpPostJSON[createdProject](ctx, c, "/api/v1/bundles",
		jsonvalue.Object{{Key: "sources", Value: sources}, {Key: "include_project", Value: true}})
	if err != nil {
		return core.SavedProject{}, nil, err
	}
	if created.Project == nil {
		return core.SavedProject{}, nil, errors.New("bundle response omits the created project")
	}
	return *created.Project, created.Notice, nil
}

// CreateGithubProject creates a GitHub repository and the project that uses it.
func (c *HttpDaemonClient) CreateGithubProject(ctx context.Context, request core.CreateProjectRequest) (core.CreatedProject, error) {
	return HttpPostJSON[core.CreatedProject](ctx, c, "/api/v1/projects/create", request)
}

func (c *HttpDaemonClient) RemoveProject(ctx context.Context, bundleID string) error {
	segment, err := encodeSegment(bundleID)
	if err != nil {
		return err
	}
	return c.DeleteNoContent(ctx, "/api/v1/bundles/"+segment)
}

func (c *HttpDaemonClient) GitIdentity(ctx context.Context) (GitIdentity, error) {
	return HttpGetJSON[GitIdentity](ctx, c, "/api/v1/git-identity")
}

func (c *HttpDaemonClient) SetGitIdentity(ctx context.Context, name, email string) (GitIdentity, error) {
	return HttpPostJSON[GitIdentity](ctx, c, "/api/v1/git-identity",
		jsonvalue.Object{{Key: "name", Value: name}, {Key: "email", Value: email}})
}

func (c *HttpDaemonClient) PrepareMoveSession(ctx context.Context, selection core.MoveSelection) (core.MovePreparation, error) {
	return HttpPostJSON[core.MovePreparation](ctx, c, "/api/v1/moves/prepare", selection)
}
