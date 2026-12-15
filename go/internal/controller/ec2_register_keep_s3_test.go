package controller

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestEc2RegisterKeepS3(t *testing.T) {
	for _, runtime := range []Ec2Runtime{Ec2Runtime("podman"), Ec2Runtime("nitro")} {
		t.Run(string(runtime), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			enabled := true
			bucket := "s3://my-bucket/prefix"
			machine := core.MachineSsh{SSH: core.SshConnection{Host: "example.test"}, WorkspacePrefix: core.DefaultWorkspacePrefix}
			if err := Ec2RegisterHostLocked(context.Background(), path, "host", machine, runtime, 2, 4, "linux/amd64", &enabled, &bucket); err != nil {
				t.Fatal(err)
			}
			c, err := core.ConfigLoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			container := c.Targets["host"].Container()
			if container.KeepS3 == nil || !*container.KeepS3 || container.KeepBucket == nil || *container.KeepBucket != bucket {
				t.Fatalf("lost settings: %+v", container)
			}
		})
	}
}
