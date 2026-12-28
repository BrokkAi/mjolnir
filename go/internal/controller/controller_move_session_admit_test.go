package controller

import (
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// The refusal of a host-only Git origin names the machine the source runs
// on. An SSH host may be named `local`, the name the storage owner gives the
// daemon's own machine; it is still the SSH host, and `hostname` on the
// daemon's machine would name the wrong one.
func TestMoveBundleSourceRefusalNamesAnSSHHostNamedLocal(t *testing.T) {
	destination := "podman"
	controller := Controller{Config: core.DefaultConfig()}
	controller.Config.Targets = map[string]core.TargetTemplate{
		destination: core.TargetTemplateLocalPodman{ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto)},
	}
	manifest := core.ArchiveManifest{Repositories: []core.RepositoryManifest{{Metadata: core.RepositoryMetadata{Origin: "/srv/git/project.git"}}}}
	for _, test := range []struct {
		name   string
		source core.TargetLocator
		host   string
		runs   bool
	}{
		{name: "ssh podman named local", source: core.TargetLocatorSshPodman{Host: "local", ContainerID: "c"}, host: "local"},
		{name: "ssh bare user at local", source: core.TargetLocatorSshBare{Host: "dev@local", Workspace: "w"}, host: "local"},
		{name: "ssh podman", source: core.TargetLocatorSshPodman{Host: "dev@builder", ContainerID: "c"}, host: "builder"},
		{name: "local podman", source: core.TargetLocatorLocalPodman{ContainerID: "c"}, host: "daemon-machine", runs: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ran := false
			executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				ran = true
				return core.CommandOutput{Stdout: []byte("daemon-machine\n")}, nil
			}}
			operation := core.MoveOperation{SourceTarget: test.source}
			operation.Selection.SessionID = "session"
			operation.Selection.TargetTemplateID = &destination
			err := controller.validateMoveBundleSources(&operation, &manifest, executor)
			if err == nil {
				t.Fatal("host-only origin was accepted")
			}
			if want := "reachable only from " + test.host + ","; !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal %q does not contain %q", err.Error(), want)
			}
			if ran != test.runs {
				t.Fatalf("hostname ran = %v, want %v", ran, test.runs)
			}
		})
	}
}

// When the source host has no name to give, the refusal is a whole
// sentence of its own in every language, not the named-host sentence with
// an English phrase put in place of the name.
func TestMoveBundleSourceRefusalForAnUnnamedHostIsOneSentenceInEveryLanguage(t *testing.T) {
	destination := "podman"
	controller := Controller{Config: core.DefaultConfig()}
	controller.Config.Targets = map[string]core.TargetTemplate{
		destination: core.TargetTemplateLocalPodman{ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto)},
	}
	manifest := core.ArchiveManifest{Repositories: []core.RepositoryManifest{{Metadata: core.RepositoryMetadata{Origin: "/srv/git/project.git"}}}}
	sourceHost := map[l10n.Language]string{
		"en":    "Git source /srv/git/project.git is reachable only from the source host, and Move clones from the source. Keep the existing environment on the source host for an in-place Move, or set the checkout's origin to a URL the destination can reach and retry.",
		"es":    "El origen Git /srv/git/project.git solo es accesible desde el host de origen, y Mover clona desde el origen. Conserva el entorno existente en el host de origen para un traslado in situ, o establece el origin de la copia de trabajo en una URL que el destino pueda alcanzar y reintenta.",
		"fr":    "La source Git /srv/git/project.git n'est accessible que depuis l'hôte source, et le déplacement clone depuis la source. Conservez l'environnement existant sur l'hôte source pour un déplacement sur place, ou définissez l'origin de la copie de travail sur une URL que la destination peut atteindre, puis réessayez.",
		"pt-BR": "A origem Git /srv/git/project.git só é acessível a partir do host de origem, e a movimentação clona a partir da origem. Mantenha o ambiente existente no host de origem para uma movimentação no local, ou defina o origin da cópia de trabalho como uma URL que o destino consiga alcançar e tente novamente.",
	}
	localHost := map[l10n.Language]string{
		"en":    "Git source /srv/git/project.git is reachable only from the local container host, and Move clones from the source. Keep the existing environment on the local container host for an in-place Move, or set the checkout's origin to a URL the destination can reach and retry.",
		"es":    "El origen Git /srv/git/project.git solo es accesible desde el host de contenedores local, y Mover clona desde el origen. Conserva el entorno existente en el host de contenedores local para un traslado in situ, o establece el origin de la copia de trabajo en una URL que el destino pueda alcanzar y reintenta.",
		"fr":    "La source Git /srv/git/project.git n'est accessible que depuis l'hôte de conteneurs local, et le déplacement clone depuis la source. Conservez l'environnement existant sur l'hôte de conteneurs local pour un déplacement sur place, ou définissez l'origin de la copie de travail sur une URL que la destination peut atteindre, puis réessayez.",
		"pt-BR": "A origem Git /srv/git/project.git só é acessível a partir do host de contêineres local, e a movimentação clona a partir da origem. Mantenha o ambiente existente no host de contêineres local para uma movimentação no local, ou defina o origin da cópia de trabalho como uma URL que o destino consiga alcançar e tente novamente.",
	}
	for _, test := range []struct {
		name   string
		source core.TargetLocator
		runs   bool
		output core.CommandOutput
		err    error
		want   map[l10n.Language]string
	}{
		{name: "no source target", want: sourceHost},
		{name: "ssh podman without a host", source: core.TargetLocatorSshPodman{ContainerID: "c"}, want: sourceHost},
		{name: "local podman hostname fails", source: core.TargetLocatorLocalPodman{ContainerID: "c"}, runs: true, err: errors.New("no hostname"), want: localHost},
		{name: "local podman hostname exits nonzero", source: core.TargetLocatorLocalPodman{ContainerID: "c"}, runs: true, output: core.CommandOutput{Status: 1, Stdout: []byte("ignored\n")}, want: localHost},
		{name: "local podman hostname is blank", source: core.TargetLocatorLocalPodman{ContainerID: "c"}, runs: true, output: core.CommandOutput{Stdout: []byte(" \n")}, want: localHost},
		{name: "local podman hostname is not UTF-8", source: core.TargetLocatorLocalPodman{ContainerID: "c"}, runs: true, output: core.CommandOutput{Stdout: []byte{0xff, 0xfe, '\n'}}, want: localHost},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if !test.runs {
					t.Fatalf("unexpected command %v", command)
				}
				return test.output, test.err
			}}
			operation := core.MoveOperation{SourceTarget: test.source}
			operation.Selection.SessionID = "session"
			operation.Selection.TargetTemplateID = &destination
			refusal, ok := core.RefusalOf(controller.validateMoveBundleSources(&operation, &manifest, executor))
			if !ok {
				t.Fatal("host-only origin was not refused")
			}
			if got := refusal.Message(); got != test.want["en"] {
				t.Errorf("English refusal\n got: %s\nwant: %s", got, test.want["en"])
			}
			for _, language := range []l10n.Language{"en", "es", "fr", "pt-BR"} {
				if got := refusal.MessageIn(l10n.For(language)); got != test.want[language] {
					t.Errorf("%s refusal\n got: %s\nwant: %s", language, got, test.want[language])
				}
			}
		})
	}
}
