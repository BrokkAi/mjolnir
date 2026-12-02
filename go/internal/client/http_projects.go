// Port of mj-client/src/http/projects.rs.

package client

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func (c *HttpDaemonClient) PreflightNewSession(ctx context.Context, request *NewSessionPreflightRequest) (PreflightNew, error) {
	return HttpPostJSON[PreflightNew](ctx, c, "/api/v1/preflight/new", request)
}

func (c *HttpDaemonClient) CompletePath(ctx context.Context, host core.CompletionHost, prefix string, kind core.CompletionKind) (core.PathCompletion, error) {
	// serde_json's json! object writes its keys sorted, as Go's map
	// encoding does.
	body := map[string]any{"prefix": prefix, "kind": kind}
	switch host := host.(type) {
	case core.CompletionHostTarget:
		body["target_id"] = host.ID
	case core.CompletionHostMachine:
		body["machine"] = host.Machine
	}
	return HttpPostJSON[core.PathCompletion](ctx, c, "/api/v1/paths/complete", body)
}

func (c *HttpDaemonClient) DiscoverProjects(ctx context.Context, request core.ProjectDiscoveryRequest) (core.ProjectDiscovery, error) {
	return HttpPostJSON[core.ProjectDiscovery](ctx, c, "/api/v1/projects/discover", request)
}

func (c *HttpDaemonClient) ProjectCatalog(ctx context.Context, refresh, retry bool) (core.ProjectCatalogView, error) {
	if refresh {
		request, err := c.request(ctx, http.MethodPost, "/api/v1/projects", nil)
		if err == nil {
			request.URL.RawQuery = core.FormURLEncodePairs([][2]string{{"retry", strconv.FormatBool(retry)}})
		}
		return httpDecodeJSON[core.ProjectCatalogView](c, request, err)
	}
	return HttpGetJSON[core.ProjectCatalogView](ctx, c, "/api/v1/projects")
}

// createdProject is the bundle route's reply when it saved a project.
type createdProject struct {
	Project *core.SavedProject `json:"project"`
}

func (v *createdProject) UnmarshalJSON(data []byte) error {
	type plain createdProject
	return daemonDecodeStruct(data, (*plain)(v), false)
}

func (c *HttpDaemonClient) CreateProject(ctx context.Context, sources []string) (core.SavedProject, error) {
	if sources == nil {
		sources = []string{}
	}
	created, err := HttpPostJSON[createdProject](ctx, c, "/api/v1/bundles",
		map[string]any{"sources": sources, "include_project": true})
	if err != nil {
		return core.SavedProject{}, err
	}
	if created.Project == nil {
		return core.SavedProject{}, errors.New("bundle response omits the created project")
	}
	return *created.Project, nil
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
	return HttpPostJSON[GitIdentity](ctx, c, "/api/v1/git-identity", map[string]any{"name": name, "email": email})
}

func (c *HttpDaemonClient) PrepareMoveSession(ctx context.Context, selection core.MoveSelection) (core.MovePreparation, error) {
	return HttpPostJSON[core.MovePreparation](ctx, c, "/api/v1/moves/prepare", selection)
}
