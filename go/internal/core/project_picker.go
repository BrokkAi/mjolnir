// Port of mj-core/src/project_picker.rs.

// Shared request and response types for repository discovery.

package core

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ProjectDiscoveryRequest is a sealed interface over
// ProjectDiscoveryRequestGithub and ProjectDiscoveryRequestDirectory,
// serialized internally tagged by "kind".
//
//sumtype:decl
type ProjectDiscoveryRequest interface {
	isProjectDiscoveryRequest()
}

type ProjectDiscoveryRequestGithub struct {
	Query string `json:"query"`
}

type ProjectDiscoveryRequestDirectory struct {
	Path   string `json:"path"`
	Filter string `json:"filter"`
}

func (ProjectDiscoveryRequestGithub) isProjectDiscoveryRequest()    {}
func (ProjectDiscoveryRequestDirectory) isProjectDiscoveryRequest() {}

func (r ProjectDiscoveryRequestGithub) MarshalJSON() ([]byte, error) {
	type wire ProjectDiscoveryRequestGithub
	return json.Marshal(struct {
		Kind string `json:"kind"`
		wire
	}{"github", wire(r)})
}

func (r ProjectDiscoveryRequestDirectory) MarshalJSON() ([]byte, error) {
	type wire ProjectDiscoveryRequestDirectory
	return json.Marshal(struct {
		Kind string `json:"kind"`
		wire
	}{"directory", wire(r)})
}

// UnmarshalProjectDiscoveryRequestJSON decodes a ProjectDiscoveryRequest for
// other packages (mj-client's DaemonAction::DiscoverProjects carries one).
func UnmarshalProjectDiscoveryRequestJSON(data []byte) (ProjectDiscoveryRequest, error) {
	return unmarshalProjectDiscoveryRequest(data)
}

// unmarshalProjectDiscoveryRequest decodes the "kind"-tagged form.
func unmarshalProjectDiscoveryRequest(data []byte) (ProjectDiscoveryRequest, error) {
	var wire struct {
		Kind   *string `json:"kind"`
		Query  *string `json:"query"`
		Path   *string `json:"path"`
		Filter string  `json:"filter"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	if wire.Kind == nil {
		return nil, fmt.Errorf("missing field `kind`")
	}
	switch *wire.Kind {
	case "github":
		if wire.Query == nil {
			return nil, fmt.Errorf("missing field `query`")
		}
		return ProjectDiscoveryRequestGithub{Query: *wire.Query}, nil
	case "directory":
		if wire.Path == nil {
			return nil, fmt.Errorf("missing field `path`")
		}
		return ProjectDiscoveryRequestDirectory{Path: *wire.Path, Filter: wire.Filter}, nil
	}
	return nil, fmt.Errorf("unknown variant `%s`, expected `github` or `directory`", *wire.Kind)
}

type ProjectDiscovery struct {
	Entries   []ProjectEntry `json:"entries"`
	Directory *string        `json:"directory"`
	Parent    *string        `json:"parent"`
	Truncated bool           `json:"truncated"`
}

// MarshalJSON writes no entries as `[]`, as serde writes an empty Vec.
func (d ProjectDiscovery) MarshalJSON() ([]byte, error) {
	type wire ProjectDiscovery
	if d.Entries == nil {
		d.Entries = []ProjectEntry{}
	}
	return SerdeJSON(wire(d))
}

func (d *ProjectDiscovery) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "entries", "truncated"); err != nil {
		return err
	}
	type wire ProjectDiscovery
	return json.Unmarshal(data, (*wire)(d))
}

type ProjectEntry struct {
	Name        string           `json:"name"`
	Source      string           `json:"source"`
	Description string           `json:"description"`
	Kind        ProjectEntryKind `json:"kind"`
}

type ProjectEntryKind string

const (
	ProjectEntryKindRepository ProjectEntryKind = "repository"
	ProjectEntryKindDirectory  ProjectEntryKind = "directory"
)

func (k *ProjectEntryKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch kind := ProjectEntryKind(text); kind {
	case ProjectEntryKindRepository, ProjectEntryKindDirectory:
		*k = kind
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected `repository` or `directory`", text)
}

// GithubRepositoryExistsCode is the code of a refusal to create a project
// whose repository is already on GitHub: its name was taken, or a step after
// its creation failed. Repeating the request with UseExisting goes on from
// there.
const GithubRepositoryExistsCode = "github_repository_exists"

// CreateProjectRequest asks for a new GitHub repository and the project that
// uses it. TargetID and Directory come together, for a target that runs in a
// folder on a machine: the repository is then cloned into that folder there.
// Without them the repository is saved as a project for isolated sessions.
type CreateProjectRequest struct {
	// Repository is `name`, or `owner/name` for an organization.
	Repository string `json:"repository"`
	Public     bool   `json:"public" serde:"default"`
	// UseExisting takes a repository that is already on GitHub instead of
	// creating it.
	UseExisting bool   `json:"use_existing" serde:"default"`
	TargetID    string `json:"target_id" serde:"default"`
	Directory   string `json:"directory" serde:"default"`
}

// CreatedProject answers a CreateProjectRequest: the repository as
// `owner/name`, with the saved project or the directory it was cloned into.
type CreatedProject struct {
	Repository string        `json:"repository"`
	Project    *SavedProject `json:"project"`
	Directory  *string       `json:"directory"`
}

// ValidateNewRepository refuses a repository name GitHub would not take.
func ValidateNewRepository(repository string) error {
	name := repository
	if owner, rest, found := strings.Cut(repository, "/"); found {
		if !ValidGithubOwnerLogin(owner) {
			return RefusalPreconditionf("%s is not a GitHub account or organization name. Write the repository as name or owner/name.", RustDebugString(owner))
		}
		name = rest
	}
	// gh would read a leading dash as a flag.
	if !ValidGithubRepositoryName(name) || strings.HasPrefix(repository, "-") {
		return RefusalPreconditionf("Enter a repository name of up to 100 letters, digits, dots, dashes and underscores, as name or owner/name.")
	}
	return nil
}
